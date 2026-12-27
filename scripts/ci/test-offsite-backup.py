#!/usr/bin/env python3
"""Exercise the scheduled inline backup command and off-site metrics exporter offline.

Only synthetic sources are mounted. Kopia, curl, date, timeout and sleep are
shell stubs; no repository, credentials, external notification or real backup
is accessed.
"""

import argparse
import datetime
import hashlib
import http.client
import importlib.util
import json
from pathlib import Path
import shutil
import stat
import subprocess
import sys
import tempfile
import urllib.error

ROOT = Path(__file__).resolve().parents[2]
parser = argparse.ArgumentParser(description=__doc__)
parser.add_argument('--context')
args = parser.parse_args()
DOCKER = ['docker'] + (['--context', args.context] if args.context else [])
compose = json.loads(subprocess.check_output(DOCKER + [
    'compose', '-f', str(ROOT / 'synology/offsite-backup/compose.yaml'),
    'config', '--no-interpolate', '--format', 'json',
]))
config = compose['services']['kopia']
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
# Metrics service must never mount /sources directly.
metrics_svc = compose['services']['metrics']
for vol in metrics_svc.get('volumes', []):
    assert not vol.get('target', '').startswith('/sources'), f'metrics must not mount /sources: {vol}'
    assert not vol.get('source', '').startswith('/volume1/object-storage'), f'metrics must not mount object-storage: {vol}'
    assert not vol.get('source', '').startswith('/volume1/backups-k8s-prod'), f'metrics must not mount backups-k8s-prod: {vol}'

# Confirm real /usr/bin/timeout exists in the pinned kopia image.
timeout_check = subprocess.run(
    DOCKER + ['run', '--rm', '--network', 'none', '--entrypoint', '/bin/bash', config['image'], '-c', 'command -v timeout'],
    text=True, capture_output=True, timeout=30,
)
assert timeout_check.returncode == 0 and timeout_check.stdout.strip(), (
    'Pinned kopia image must include timeout binary', timeout_check.stdout, timeout_check.stderr
)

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
timeout() {
  # Strip duration argument so stubbed bash functions run under timeout.
  shift
  "$@"
}
kopia() {
  if [[ "$1" == "snapshot" && "$2" == "list" && "$3" == "--all" ]]; then
    if [[ "${FIXTURE_EXPORT_FAIL:-0}" == "1" ]]; then return 42; fi
    printf '[{"source":{"path":"/sources/longhorn"},"startTime":"2026-12-26T10:00:00Z","endTime":"2026-12-26T10:05:00Z","stats":{"totalSize":50000000000,"fileCount":100,"errorCount":0}}]\n'
    return 0
  elif [[ "$1" == "snapshot" && "$2" == "list" && "$3" == "/sources/object-storage" ]]; then
    if [[ "${FIXTURE_EXPORT_FAIL:-0}" == "1" ]]; then return 42; fi
    # Include a trailing incomplete checkpoint to prove export_kopia_state skips it.
    printf '[\n {"rootEntry":{"obj":"kroot1"}},\n {"incomplete":"canceled","rootEntry":{"obj":"kbad"}}\n]\n'
    return 0
  elif [[ "$1" == "show" && "$2" == "kroot1/data" ]]; then
    printf '{"entries":[{"name":"k8s-prod-visionect-db","type":"d","summ":{"size":1234,"files":5}}]}\n'
    return 0
  elif [[ "$1" == "show" ]]; then
    echo "Unexpected kopia show target: $2" >&2
    return 43
  fi
  printf 'KOPIA'; printf ' %s' "$@"; printf '\n'
}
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


def run_case(parent, label, mutate=None, invalid=None, curl_status=0,
             mount_state=True, export_fail=0, seed_state=False):
    source = parent / label
    source.mkdir()
    state_dir = parent / f'{label}-state'
    seed_snaps = '[{"seeded":"good"}]\n'
    seed_buckets = '{"entries":[{"name":"seeded-bucket","type":"d","summ":{"size":99,"files":1}}]}\n'
    seed_run_env = 'RUN_TIMESTAMP=150\nLAST_SUCCESS_TIMESTAMP=150\nEXIT_CODE=0\n'
    if mount_state:
        state_dir.mkdir()
        # Allow UID 0 with --cap-drop ALL (no DAC_OVERRIDE) to write on Linux CI runners.
        state_dir.chmod(0o777)
        if seed_state:
            (state_dir / 'snapshots.json').write_text(seed_snaps)
            (state_dir / 'object_storage_data.json').write_text(seed_buckets)
            (state_dir / 'run.env').write_text(seed_run_env)
            for name in ('snapshots.json', 'object_storage_data.json', 'run.env'):
                (state_dir / name).chmod(0o666)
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
    ]
    if mount_state:
        cmd += ['--mount', f'type=bind,src={state_dir},dst=/app/state']
    cmd += [
        '-e', 'B2_BUCKET=fixture', '-e', 'B2_ENDPOINT=invalid.example',
        '-e', 'RUN_AT_UTC=10:00', '-e', 'HC_PING_URL=https://invalid.example/ping',
        '-e', f'FIXTURE_CURL_STATUS={curl_status}',
        '-e', f'FIXTURE_EXPORT_FAIL={export_fail}',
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
    assert calls[1] == ('KOPIA policy set /sources/object-storage --no-auto-maintenance '
                        '--clear-ignore'), (label, output)
    backup_calls = [
        c for c in calls[2:]
        if c.startswith('KOPIA snapshot create ') or c.startswith('KOPIA maintenance run ')
    ]
    pings = [line for line in lines if line.startswith('CURL ')]
    expected_status = '1' if invalid else '0'
    assert [line.split()[-1] for line in pings] == [
        f'https://invalid.example/ping/{suffix}'
        for suffix in ('start', expected_status, 'start', expected_status)
    ], (label, output)
    assert all('--fail --silent --show-error --max-time 10 --retry 5' in ping
               for ping in pings), (label, output)
    if invalid:
        assert backup_calls == [], (label, 'snapshot or maintenance ran', output)
        assert output.count(f'Refusing off-site backup: {invalid} has no nonempty archive marker') == 2, (label, output)
        if mount_state and seed_state:
            run_env = (state_dir / 'run.env').read_text()
            assert 'EXIT_CODE=1\n' in run_env, (label, run_env)
            assert 'LAST_SUCCESS_TIMESTAMP=150\n' in run_env, (label, run_env)
    else:
        assert backup_calls == [
            'KOPIA snapshot create /sources/longhorn /sources/object-storage',
            'KOPIA maintenance run --full',
        ] * 2, (label, output)
        if mount_state and export_fail and seed_state:
            assert (state_dir / 'snapshots.json').read_text() == seed_snaps, (label, 'failed export overwrote snapshots.json')
            assert (state_dir / 'object_storage_data.json').read_text() == seed_buckets, (label, 'failed export overwrote object_storage_data.json')
            assert 'Warning: failed to export kopia snapshots.json' in output, (label, output)
        elif mount_state and not export_fail:
            assert json.loads((state_dir / 'snapshots.json').read_text())[0]['source']['path'] == '/sources/longhorn'
            assert json.loads((state_dir / 'object_storage_data.json').read_text())['entries'][0]['name'] == 'k8s-prod-visionect-db'
            run_env = (state_dir / 'run.env').read_text()
            assert 'EXIT_CODE=0\n' in run_env, (label, run_env)
            assert 'LAST_SUCCESS_TIMESTAMP=201\n' in run_env, (label, run_env)
    print(f'PASS: {label}')


def test_export_metrics_unit():
    """Unit-test synology/offsite-backup/export-metrics.py offline."""
    spec = importlib.util.spec_from_file_location(
        'export_metrics', ROOT / 'synology/offsite-backup/export-metrics.py'
    )
    mod = importlib.util.module_from_spec(spec)
    sys.modules[spec.name] = mod
    spec.loader.exec_module(mod)

    # 1. RFC3339 nanosecond parsing
    dt = mod.parse_rfc3339('2026-12-26T10:18:46.472350501Z')
    assert dt == datetime.datetime(2026, 12, 26, 10, 18, 46, 472350, tzinfo=datetime.timezone.utc)
    assert mod.derive_region('s3.us-west-000.backblazeb2.com') == 'us-west-000'

    # 2. SigV4 signing verifies canonical headers, empty SHA-256 payload hash, s3 scope, and signature format
    fixed_now = datetime.datetime(2026, 12, 26, 10, 0, 0, tzinfo=datetime.timezone.utc)
    req = mod.build_s3_get_request(
        'athena-home-kelch-io',
        's3.us-west-000.backblazeb2.com',
        'AKIDEXAMPLE',
        'SECRETEXAMPLE',
        {'versions': '', 'max-keys': '1000', 'key-marker': 'kopia/p1'},
        now=fixed_now,
    )
    assert req.full_url == 'https://athena-home-kelch-io.s3.us-west-000.backblazeb2.com/?key-marker=kopia%2Fp1&max-keys=1000&versions='
    empty_sha256 = hashlib.sha256(b'').hexdigest()
    assert req.headers['X-amz-content-sha256'] == empty_sha256
    assert req.headers['X-amz-date'] == '20261226T100000Z'
    auth = req.headers['Authorization']
    assert 'Credential=AKIDEXAMPLE/20261226/us-west-000/s3/aws4_request' in auth
    assert 'SignedHeaders=host;x-amz-content-sha256;x-amz-date' in auth
    sig_hex = auth.split('Signature=')[1]
    assert len(sig_hex) == 64 and all(c in '0123456789abcdef' for c in sig_hex)

    # 3. Multi-page ListObjectVersions aggregation + error validation
    page1 = b'''<?xml version="1.0" encoding="UTF-8"?>
<ListVersionsResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
  <IsTruncated>true</IsTruncated>
  <NextKeyMarker>kopia/p2</NextKeyMarker>
  <NextVersionIdMarker>v2</NextVersionIdMarker>
  <Version><Key>kopia/p1</Key><IsLatest>true</IsLatest><Size>1000</Size></Version>
  <Version><Key>kopia/p1</Key><IsLatest>false</IsLatest><Size>400</Size></Version>
  <DeleteMarker><Key>kopia/old</Key><IsLatest>true</IsLatest></DeleteMarker>
</ListVersionsResult>'''
    page2 = b'''<?xml version="1.0" encoding="UTF-8"?>
<ListVersionsResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
  <IsTruncated>false</IsTruncated>
  <Version><Key>kopia/p2</Key><IsLatest>true</IsLatest><Size>2500</Size></Version>
  <Version><Key>kopia/p2</Key><IsLatest>false</IsLatest><Size>600</Size></Version>
</ListVersionsResult>'''
    calls = []

    def fake_fetch(_req, params):
        calls.append(params)
        return page1 if len(calls) == 1 else page2

    b2 = mod.scan_b2_bucket(
        'athena-home-kelch-io',
        's3.us-west-000.backblazeb2.com',
        'ak',
        'sk',
        fetch_page=fake_fetch,
    )
    assert len(calls) == 2
    assert calls[1]['key-marker'] == 'kopia/p2' and calls[1]['version-id-marker'] == 'v2'
    assert b2.active_bytes == 3500 and b2.active_objects == 2
    assert b2.hidden_bytes == 1000 and b2.hidden_objects == 2
    assert b2.delete_markers == 1

    # Unexpected XML root must fail rather than reporting 0 bytes.
    for label, bad_xml in [
        ('unexpected-root', b'<Error><Code>AccessDenied</Code></Error>'),
        ('truncated-no-marker', b'<ListVersionsResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><IsTruncated>true</IsTruncated></ListVersionsResult>'),
    ]:
        try:
            mod.parse_list_object_versions_page(bad_xml)
        except ValueError:
            pass
        else:
            raise AssertionError(f'Expected ValueError for {label}')

    # Non-advancing pagination markers must abort with RuntimeError.
    try:
        mod.scan_b2_bucket('b', 's3.us-west-000.backblazeb2.com', 'ak', 'sk', fetch_page=lambda _r, _p: page1)
    except RuntimeError as exc:
        assert 'did not advance' in str(exc)
    else:
        raise AssertionError('Expected RuntimeError on non-advancing pagination')

    # 4. End-to-end collect_once: Kopia "incomplete" filtering, endTime timestamp, failed run preservation,
    #    HTTPException/URLError resilience preserving cached B2 values, corrupted JSON resilience, and ready file.
    with tempfile.TemporaryDirectory() as tmp:
        td = Path(tmp)
        (td / 'snapshots.json').write_text(json.dumps([
            {
                'source': {'path': '/sources/longhorn'},
                'startTime': '2026-12-25T10:00:00Z',
                'endTime': '2026-12-25T10:10:00Z',
                'stats': {'totalSize': 100, 'fileCount': 10, 'errorCount': 0},
                'rootEntry': {'summ': {'size': 100, 'files': 10}},
            },
            {
                'source': {'path': '/sources/longhorn'},
                'startTime': '2026-12-26T10:00:00Z',
                'endTime': '2026-12-26T10:12:30.500000000Z',
                'stats': {'totalSize': 51640000000, 'fileCount': 200, 'errorCount': 0},
                'rootEntry': {'summ': {'size': 51640000000, 'files': 40000}},
            },
            {
                'source': {'path': '/sources/longhorn'},
                'startTime': '2026-12-26T11:00:00Z',
                'endTime': '2026-12-26T11:01:00Z',
                'incomplete': 'canceled',
                'stats': {'totalSize': 0, 'errorCount': 1},
            },
            {
                'source': {'path': '/sources/object-storage'},
                'startTime': '2026-12-26T10:12:31Z',
                'endTime': '2026-12-26T10:15:31Z',
                'stats': {'totalSize': 25200000000, 'errorCount': 0},
                'rootEntry': {'summ': {'size': 25200000000, 'files': 29000}},
            },
        ]))
        (td / 'object_storage_data.json').write_text(json.dumps({
            'entries': [
                {'name': 'k8s-prod-visionect-db', 'type': 'd', 'summ': {'size': 11225247984, 'files': 8736}},
                {'name': 'visionect-re-archive', 'type': 'd', 'summ': {'size': 9037377688, 'files': 534}},
                {'name': '.DS_Store', 'type': 'f', 'size': 8196},
            ]
        }))
        (td / 'run.env').write_text(
            'RUN_TIMESTAMP=1798280500\n'
            'LAST_SUCCESS_TIMESTAMP=1798280131\n'
            'EXIT_CODE=2\n'
            'SNAPSHOT_DURATION_SECONDS=931\n'
            'MAINTENANCE_DURATION_SECONDS=45\n'
            'TOTAL_DURATION_SECONDS=976\n'
        )
        out = td / 'offsite_backup.prom'
        ready = td / 'ready'

        # First pass succeeds.
        res1, ok1 = mod.collect_once(
            'athena-home-kelch-io', 's3.us-west-000.backblazeb2.com', 'ak', 'sk',
            td, out, scanner=lambda *_a: b2, ready_file=ready,
        )
        assert ok1 and res1 == b2 and ready.is_file()
        assert stat.S_IMODE(out.stat().st_mode) == 0o644
        prom1 = out.read_text()
        assert 'offsite_backup_b2_bytes{bucket="athena-home-kelch-io",state="active"} 3500' in prom1
        assert 'offsite_backup_b2_bytes{bucket="athena-home-kelch-io",state="hidden"} 1000' in prom1
        assert 'offsite_backup_b2_scrape_success{bucket="athena-home-kelch-io"} 1' in prom1
        assert 'offsite_backup_kopia_snapshot_bytes{source="longhorn"} 51640000000' in prom1
        assert 'offsite_backup_kopia_snapshots_retained{source="longhorn"} 2' in prom1
        # Must use endTime (10:12:30.5Z), not startTime (10:00:00Z).
        expected_end_ts = datetime.datetime(2026, 12, 26, 10, 12, 30, 500000, tzinfo=datetime.timezone.utc).timestamp()
        assert f'offsite_backup_kopia_snapshot_timestamp_seconds{{source="longhorn"}} {mod.format_prom_float(expected_end_ts)}' in prom1
        assert 'offsite_backup_object_bucket_bytes{bucket="k8s-prod-visionect-db"} 11225247984' in prom1
        assert 'offsite_backup_last_run_exit_code 2' in prom1
        assert 'offsite_backup_last_success_timestamp_seconds 1798280131' in prom1
        assert 'offsite_backup_last_run_duration_seconds{phase="maintenance"} 45' in prom1

        # Second pass fails with http.client.IncompleteRead and corrupted non-dict object_storage_data.json:
        # must not crash, must drop b2_scrape_success to 0, and must preserve last good B2 bytes.
        (td / 'object_storage_data.json').write_text('null\n')

        def raise_incomplete(*_a):
            raise http.client.IncompleteRead(b'partial')

        res2, ok2 = mod.collect_once(
            'athena-home-kelch-io', 's3.us-west-000.backblazeb2.com', 'ak', 'sk',
            td, out, last_b2=res1, scanner=raise_incomplete, ready_file=ready,
        )
        assert not ok2 and res2 == b2
        prom2 = out.read_text()
        assert 'offsite_backup_b2_scrape_success{bucket="athena-home-kelch-io"} 0' in prom2
        assert 'offsite_backup_b2_bytes{bucket="athena-home-kelch-io",state="active"} 3500' in prom2

        # Third pass fails with URLError on a cold start and malformed nested JSON in both state files.
        (td / 'snapshots.json').write_text('[{"source":"bad-type"}]\n')
        (td / 'object_storage_data.json').write_text('{"entries":[{"name":"b","type":"d","summ":"bad-type"}]}\n')

        def raise_url(*_a):
            raise urllib.error.URLError('offline')

        res3, ok3 = mod.collect_once(
            'athena-home-kelch-io', 's3.us-west-000.backblazeb2.com', 'ak', 'sk',
            td, out, last_b2=None, scanner=raise_url, ready_file=ready,
        )
        assert not ok3 and res3 is None
        prom3 = out.read_text()
        assert 'offsite_backup_b2_scrape_success{bucket="athena-home-kelch-io"} 0' in prom3
        assert 'offsite_backup_object_bucket_bytes{bucket="b"} 0' in prom3
    print('PASS: export-metrics unit tests')


test_export_metrics_unit()

# A checkout-local fixture is also bind-mountable by macOS Colima contexts.
with tempfile.TemporaryDirectory(prefix='.offsite-backup-test-', dir=ROOT) as temp:
    parent = Path(temp)
    run_case(parent, 'healthy')
    run_case(parent, 'state-export-failure-preserves-good-state', export_fail=1, seed_state=True)
    run_case(parent, 'state-dir-readonly-nonfatal', mount_state=False)
    for share, invalid in [('longhorn', 'longhorn'), ('object-storage', 'visionect-db')]:
        run_case(parent, f'{share}-missing',
                 lambda source, share=share: shutil.rmtree(source / share), invalid, seed_state=True)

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

print('Off-site backup guard and metrics regression tests passed.')
