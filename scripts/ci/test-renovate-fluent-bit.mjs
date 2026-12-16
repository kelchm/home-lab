// Use the same pinned Renovate internals as the other dependency-update tests.
import assert from 'node:assert/strict';
import { mkdtempSync, readFileSync, rmSync } from 'node:fs';
import { createRequire } from 'node:module';
import { tmpdir } from 'node:os';
import { join, resolve } from 'node:path';
import { after, test } from 'node:test';
import { pathToFileURL } from 'node:url';

process.env.LOG_LEVEL ??= 'warn';
const renovateRoot = resolve(process.argv[2] ?? '/usr/local/renovate');
const require = createRequire(join(renovateRoot, 'package.json'));
const JSON5 = require('json5');
const load = (file) => import(pathToFileURL(join(renovateRoot, 'dist', file)));
const { GlobalConfig } = await load('config/global.js');
const { getConfig } = await load('config/defaults.js');
const { resolveConfigPresets } = await load('config/presets/index.js');
const { mergeChildConfig } = await load('config/utils.js');
const { extractPackageFile } = await load('modules/manager/index.js');
const { getMatchingFiles } = await load('workers/repository/extract/file-match.js');
const { normalizeDepNames } = await load('workers/repository/extract/manager-files.js');
const { branchifyUpgrades } = await load('workers/repository/updates/branchify.js');
const { doAutoReplace } = await load('workers/repository/update/branch/auto-replace.js');
const { init } = await load('logger/index.js');
await init();

const scratch = mkdtempSync(join(tmpdir(), 'renovate-fluent-bit-'));
after(() => rmSync(scratch, { recursive: true, force: true }));
GlobalConfig.set({ localDir: scratch, cacheDir: join(scratch, 'cache'), platform: 'github' });
const { config: resolvedConfig } = await resolveConfigPresets(JSON5.parse(readFileSync('.renovaterc.json5', 'utf8')));
const config = mergeChildConfig(getConfig(), resolvedConfig);
Object.assign(config, { errors: [], warnings: [], repoIsOnboarded: true, semanticCommits: 'enabled' });

const envFile = 'kubernetes/apps/observability/fluent-bit/image/upstream.env';
const envSource = readFileSync(envFile, 'utf8');

async function extractEnv(content = envSource) {
  const files = {};
  for (const manager of config.customManagers) {
    if (!getMatchingFiles(manager, [envFile]).includes(envFile)) continue;
    const result = await extractPackageFile(manager.customType, content, envFile, manager);
    if (!result) continue;
    for (const dep of result.deps) {
      normalizeDepNames(dep);
      dep.updates = [];
    }
    (files[manager.customType] ??= []).push({ ...result, packageFile: envFile });
  }
  return files;
}

const deps = (files) => Object.values(files).flatMap((packages) => packages.flatMap((file) => file.deps));

test('upstream.env extracts exactly one immutable fluent/fluent-bit source pin', async () => {
  const files = await extractEnv();
  const extracted = deps(files);
  assert.equal(extracted.length, 1, 'upstream.env must be extracted once without duplicate custom-manager matches');
  assert.equal(extracted[0].depName, 'fluent/fluent-bit');
  assert.equal(extracted[0].datasource, 'github-tags');
  assert.match(extracted[0].currentValue, /^v\d+\.\d+\.\d+$/);
  assert.match(extracted[0].currentDigest, /^[a-f0-9]{40}$/);
  assert.ok(!extracted[0].skipReason);
});

for (const updateType of ['patch', 'minor', 'major']) {
  test(`${updateType}: upstream.env update replaces both tag and commit SHA without automerge`, async () => {
    const files = await extractEnv();
    const dep = deps(files)[0];
    const parts = dep.currentValue.slice(1).split('.').map(Number);
    const index = { major: 0, minor: 1, patch: 2 }[updateType];
    parts[index]++;
    parts.fill(0, index + 1);
    const newValue = `v${parts.join('.')}`;
    const newDigest = 'f'.repeat(40);
    dep.updates = [{ updateType, newValue, newVersion: newValue, newDigest, newMajor: parts[0], newMinor: parts[1] }];
    const { branches } = await branchifyUpgrades(config, files);
    assert.equal(branches.length, 1);
    assert.equal(branches[0].upgrades.length, 1);
    assert.equal(branches[0].upgrades[0].automerge, false);
    const updated = await doAutoReplace(branches[0].upgrades[0], envSource, false);
    assert.equal(
      updated,
      envSource.replace(dep.currentValue, newValue).replace(dep.currentDigest, newDigest),
    );
    const reextracted = deps(await extractEnv(updated));
    assert.equal(reextracted.length, 1);
    assert.equal(reextracted[0].currentValue, newValue);
    assert.equal(reextracted[0].currentDigest, newDigest);
  });
}

for (const updateType of ['patch', 'digest']) {
  test(`fluent-bit and fluent-bit-events HelmReleases group ${updateType} image updates together`, async () => {
    const hrFiles = [
      'kubernetes/apps/observability/fluent-bit/app/helmrelease.yaml',
      'kubernetes/apps/observability/fluent-bit/app/helmrelease-events.yaml',
    ];
    const files = {};
    for (const packageFile of hrFiles) {
      const content = readFileSync(packageFile, 'utf8');
      const result = await extractPackageFile('flux', content, packageFile, config.flux);
      assert.ok(result, `flux manager did not extract ${packageFile}`);
      for (const dep of result.deps) {
        normalizeDepNames(dep);
        dep.updates = [];
      }
      (files.flux ??= []).push({ ...result, packageFile });
    }
    const images = deps(files).filter((dep) => dep.datasource === 'docker');
    assert.equal(images.length, 2);
    for (const dep of images) {
      const parts = dep.currentValue.split('.').map(Number);
      if (updateType !== 'digest') parts[2]++;
      const newValue = parts.join('.');
      dep.updates = [{
        updateType,
        newValue,
        newVersion: newValue,
        newDigest: `sha256:${'e'.repeat(64)}`,
        newMajor: parts[0],
        newMinor: parts[1],
      }];
    }
    const { branches } = await branchifyUpgrades(config, files);
    assert.equal(branches.length, 1, 'both Fluent Bit HelmReleases must land in one branch');
    assert.equal(branches[0].upgrades.length, 2);
    assert.equal(branches[0].minimumGroupSize, 2);
    assert.ok(branches[0].upgrades.every((u) => u.automerge === false));
  });
}
