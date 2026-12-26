#!/usr/bin/env python3
"""Exercise the scheduled inline backup command offline in its pinned image.

Only synthetic sources are mounted. Kopia, curl, date and sleep are shell stubs;
no repository, credentials, external notification or real backup is accessed.
"""

import argparse
import json
from pathlib import Path
import shutil
import subprocess
import tempfile

ROOT = Path(__file__).resolve().parents[2]
parser = argparse.ArgumentParser(description=__doc__)
parser.add_argument('--context')
args = parser.parse_args()
DOCKER = ['docker'] + (['--context', args.context] if args.context else [])
config = json.loads(subprocess.check_output(DOCKER + [
    'compose', '-f', str(ROOT / 'synology/offsite-backup/compose.yaml'),
    'config', '--no-interpolate', '--format', 'json',
]))['services']['kopia']
SCRIPT = config['command'][0].replace('$$', '$')
MARKERS = {
    'longhorn': 'longhorn/backupstore/volumes/aa/bb/pvc-fixture/volume.cfg',
    'visionect-db': 'object-storage/data/k8s-prod-visionect-db/visionect-db-pg17/base/20261114T080000/backup.info',
    'bambuddy-db': 'object-storage/data/k8s-prod-bambuddy-db/bambuddy-db-pg18/base/20261114T081000/backup.info',
    'dawarich-db': 'object-storage/data/k8s-prod-dawarich-db/dawarich-db-pg17/base/20261114T082000/backup.info',
    'hangar-db': 'object-storage/data/k8s-prod-hangar-db/hangar-db-pg18/base/20261223T085500/backup.info',
    'visionect-re-archive': 'object-storage/data/visionect-re-archive/visionect-re/snapshots/2f96584ccb010c3801420d38',
}
EXPECTED_OBJECT_BUCKETS = {
    'k8s-prod-visionect-db',
    'k8s-prod-bambuddy-db',
    'k8s-prod-dawarich-db',
    'k8s-prod-hangar-db',
    'visionect-re-archive',
}
EXPECTED_SOURCE_MOUNTS = {
    ('/volume1/backups-k8s-prod/longhorn', '/sources/longhorn'),
    *(
        (f'/volume1/object-storage/{kind}/{bucket}', f'/sources/object-storage/{kind}/{bucket}')
        for bucket in EXPECTED_OBJECT_BUCKETS
        for kind in ('data', 'meta')
    ),
}


def validate_compose_mounts(volumes):
    """Verify Compose enforces an exact read-only, no-auto-create allowlist under /sources."""
    observed = set()
    for vol in volumes:
        source = vol.get('source', '')
        target = vol.get('target', '')
        is_source_mount = (
            target == '/sources'
            or target.startswith('/sources/')
            or source == '/volume1/object-storage'
            or source.startswith('/volume1/object-storage/')
            or source == '/volume1/backups-k8s-prod'
            or source.startswith('/volume1/backups-k8s-prod/')
        )
        if not is_source_mount:
            continue
        pair = (source, target)
        if pair not in EXPECTED_SOURCE_MOUNTS:
            raise AssertionError(f'Unexpected or unapproved source mount: {vol}')
        if pair in observed:
            raise AssertionError(f'Duplicate source mount: {vol}')
        if vol.get('type') != 'bind':
            raise AssertionError(f'Source mount must be a bind mount: {vol}')
        if vol.get('read_only') is not True:
            raise AssertionError(f'Source mount must be read-only: {vol}')
        if (vol.get('bind') or {}).get('create_host_path') is not False:
            raise AssertionError(f'Source mount must set bind.create_host_path: false: {vol}')
        observed.add(pair)

    if observed != EXPECTED_SOURCE_MOUNTS:
        missing = sorted(EXPECTED_SOURCE_MOUNTS - observed)
        extra = sorted(observed - EXPECTED_SOURCE_MOUNTS)
        raise AssertionError(f'Source mount set mismatch: missing={missing}, extra={extra}')


def expect_mount_rejection(label, volumes, needle):
    try:
        validate_compose_mounts(volumes)
    except AssertionError as exc:
        assert needle in str(exc), (label, str(exc))
    else:
        raise AssertionError(f'Expected mount validation failure for {label}')


validate_compose_mounts(config['volumes'])
# Every allowlisted object-storage bucket must have a live marker test exercised by run_case.
marker_buckets = {
    rel.split('/')[2]
    for rel in MARKERS.values()
    if rel.startswith('object-storage/data/')
}
assert marker_buckets == EXPECTED_OBJECT_BUCKETS, (
    f'Marker test coverage mismatch: {marker_buckets ^ EXPECTED_OBJECT_BUCKETS}'
)

# Regression checks proving the allowlist rejects bypasses and unsafe mount options.
base_volumes = config['volumes']
expect_mount_rejection(
    'parent-data-dir-under-sources',
    base_volumes + [{
        'type': 'bind',
        'source': '/volume1/object-storage/data',
        'target': '/sources/all-data',
        'read_only': True,
        'bind': {'create_host_path': False},
    }],
    'Unexpected or unapproved source mount',
)
expect_mount_rejection(
    'whole-object-storage-share',
    base_volumes + [{
        'type': 'bind',
        'source': '/volume1/object-storage',
        'target': '/sources/object-storage',
        'read_only': True,
        'bind': {'create_host_path': False},
    }],
    'Unexpected or unapproved source mount',
)
expect_mount_rejection(
    'unexpected-extra-bucket',
    base_volumes + [{
        'type': 'bind',
        'source': '/volume1/object-storage/data/k8s-prod-hangar',
        'target': '/sources/object-storage/data/k8s-prod-hangar',
        'read_only': True,
        'bind': {'create_host_path': False},
    }],
    'Unexpected or unapproved source mount',
)
expect_mount_rejection(
    'writable-source-mount',
    [{**v, 'read_only': False} if v.get('target') == '/sources/longhorn' else v for v in base_volumes],
    'must be read-only',
)
expect_mount_rejection(
    'auto-created-host-path',
    [{**v, 'bind': {'create_host_path': True}} if v.get('target') == '/sources/longhorn' else v for v in base_volumes],
    'create_host_path: false',
)
sample_bucket = sorted(EXPECTED_OBJECT_BUCKETS)[0]
expect_mount_rejection(
    'missing-meta-mount',
    [v for v in base_volumes if v.get('target') != f'/sources/object-storage/meta/{sample_bucket}'],
    'Source mount set mismatch',
)
STUBS = r'''
# Merge before Docker multiplexes the streams so diagnostics cannot split stub lines.
exec 2>&1
kopia() { printf 'KOPIA'; printf ' %s' "$@"; printf '\n'; }
curl() {
  printf 'CURL'; printf ' %s' "$@"; printf '\n'
  return "$FIXTURE_CURL_STATUS"
}
date() {
  case "$*" in
    '-u +%s') if (( sleeps == 0 )); then echo 100; else echo 201; fi ;;
    '-u -d today 10:00 +%s') echo 200 ;;
    '-u -d tomorrow 10:00 +%s') echo 300 ;;
    *) echo "Unexpected date call: $*" >&2; exit 90 ;;
  esac
}
sleeps=0
sleep() {
  sleeps=$(( sleeps + 1 ))
  # Two complete runs prove failures, including notification failure, return to
  # scheduling. Exit at the third wait instead of sleeping or touching production.
  if (( sleeps == 3 )); then exit 0; fi
  if (( sleeps == 1 )); then
    [[ "$1" = 100 ]] || exit 91
  else
    [[ "$1" = 99 ]] || exit 92
  fi
}
'''


def run_case(parent, label, mutate=None, invalid=None, curl_status=0):
    source = parent / label
    source.mkdir()
    for relative in MARKERS.values():
        marker = source / relative
        marker.parent.mkdir(parents=True, exist_ok=True)
        marker.write_text('synthetic archive metadata\n')
    if mutate:
        mutate(source)
    cmd = DOCKER + [
        'run', '--rm', '--network', 'none', '--read-only',
        '--user', config['user'], '--cap-drop', 'ALL',
        '--security-opt', 'no-new-privileges:true',
        '--mount', f'type=bind,src={source},dst=/sources,readonly',
        '-e', 'B2_BUCKET=fixture', '-e', 'B2_ENDPOINT=invalid.example',
        '-e', 'RUN_AT_UTC=10:00', '-e', 'HC_PING_URL=https://invalid.example/ping',
        '-e', f'FIXTURE_CURL_STATUS={curl_status}',
        '--entrypoint', '/bin/bash', config['image'], '-c', STUBS + SCRIPT,
    ]
    result = subprocess.run(cmd, text=True, stdout=subprocess.PIPE,
                            stderr=subprocess.STDOUT, timeout=30)
    output = result.stdout
    assert result.returncode == 0, (label, result.returncode, output)
    lines = output.splitlines()
    calls = [line for line in lines if line.startswith('KOPIA ')]
    assert calls[0].startswith('KOPIA repository connect s3 '), (label, output)
    # Clear any legacy repo-stored ignore rules; bucket selection is now the mount allowlist.
    assert calls.pop(1) == ('KOPIA policy set /sources/object-storage --no-auto-maintenance '
                            '--clear-ignore'), (label, output)
    pings = [line for line in lines if line.startswith('CURL ')]
    expected_status = '1' if invalid else '0'
    assert [line.split()[-1] for line in pings] == [
        f'https://invalid.example/ping/{suffix}'
        for suffix in ('start', expected_status, 'start', expected_status)
    ], (label, output)
    assert all('--fail --silent --show-error --max-time 10 --retry 5' in ping
               for ping in pings), (label, output)
    if invalid:
        assert len(calls) == 1, (label, 'snapshot or maintenance ran', output)
        assert output.count(f'Refusing off-site backup: {invalid} has no nonempty archive marker') == 2, (label, output)
    else:
        assert calls[1:] == [
            'KOPIA snapshot create /sources/longhorn /sources/object-storage',
            'KOPIA maintenance run --full',
        ] * 2, (label, output)
    print(f'PASS: {label}')


# A checkout-local fixture is also bind-mountable by macOS Colima contexts.
with tempfile.TemporaryDirectory(prefix='.offsite-backup-test-', dir=ROOT) as temp:
    parent = Path(temp)
    run_case(parent, 'healthy')
    for share, invalid in [('longhorn', 'longhorn'), ('object-storage', 'visionect-db')]:
        run_case(parent, f'{share}-missing',
                 lambda source, share=share: shutil.rmtree(source / share), invalid)

        def empty_share(source, share=share):
            shutil.rmtree(source / share)
            (source / share).mkdir()

        run_case(parent, f'{share}-empty', empty_share, invalid)
    for archive, relative in MARKERS.items():
        run_case(parent, f'{archive}-marker-empty',
                 lambda source, relative=relative: (source / relative).write_text(''), archive)
        run_case(parent, f'{archive}-marker-missing',
                 lambda source, relative=relative: (source / relative).unlink(), archive)
    run_case(parent, 'failed-notification-keeps-loop',
             lambda source: shutil.rmtree(source / 'longhorn'), 'longhorn', curl_status=22)

print('Off-site backup guard regression tests passed.')
