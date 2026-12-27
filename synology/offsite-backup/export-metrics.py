#!/usr/bin/env python3
"""Export Backblaze B2 and Kopia off-site backup metrics as a node-exporter textfile.

Reads the B2 bucket via S3 ListObjectVersions (using the existing bucket-scoped
athena-kopia key) and parses Kopia snapshot/run state files written by the
sibling kopia container under /state. Writes an atomic .prom file under
/textfile for Athena's node-exporter textfile collector to serve to vmagent.
"""

from __future__ import annotations

import argparse
from dataclasses import dataclass
import datetime
import hashlib
import hmac
import http.client
import json
import os
from pathlib import Path
import re
import sys
import time
import urllib.error
import urllib.parse
import urllib.request
import xml.etree.ElementTree as ET

S3_XMLNS = "http://s3.amazonaws.com/doc/2006-03-01/"
S3_NS = {"s3": S3_XMLNS}
EXPECTED_LIST_VERSIONS_TAG = f"{{{S3_XMLNS}}}ListVersionsResult"
MAX_S3_PAGES = 1000
_FRAC_RE = re.compile(r"\.(\d+)(?=[+-]|Z|$)")


@dataclass(frozen=True)
class B2ScanResult:
    active_bytes: int
    hidden_bytes: int
    active_objects: int
    hidden_objects: int
    delete_markers: int
    duration_seconds: float
    timestamp_seconds: float


@dataclass(frozen=True)
class KopiaSourceStats:
    source: str
    snapshot_bytes: int
    snapshot_files: int
    snapshot_duration_seconds: float
    snapshot_timestamp_seconds: float
    snapshots_retained: int
    snapshot_errors: int


@dataclass(frozen=True)
class ObjectBucketStats:
    bucket: str
    size_bytes: int
    files: int


@dataclass(frozen=True)
class RunState:
    run_timestamp_seconds: float
    last_success_timestamp_seconds: float | None
    exit_code: int
    snapshot_duration_seconds: float | None
    maintenance_duration_seconds: float | None
    total_duration_seconds: float | None


def parse_rfc3339(value: str) -> datetime.datetime:
    """Parse RFC3339 timestamps including nanosecond precision from Go/Kopia."""
    normalized = value.strip()
    match = _FRAC_RE.search(normalized)
    if match:
        frac = match.group(1)
        micros = (frac[:6]).ljust(6, "0")
        normalized = normalized[: match.start(1)] + micros + normalized[match.end(1) :]
    if normalized.endswith("Z"):
        normalized = normalized[:-1] + "+00:00"
    dt = datetime.datetime.fromisoformat(normalized)
    if dt.tzinfo is None:
        dt = dt.replace(tzinfo=datetime.timezone.utc)
    return dt


def derive_region(endpoint: str) -> str:
    """Derive S3 region from a Backblaze B2 S3 endpoint like s3.us-west-000.backblazeb2.com."""
    parts = endpoint.strip().split(".")
    if len(parts) >= 3 and parts[0] == "s3" and parts[1]:
        return parts[1]
    return "us-west-000"


def _hmac_sha256(key: bytes, msg: str) -> bytes:
    return hmac.new(key, msg.encode("utf-8"), hashlib.sha256).digest()


def build_s3_get_request(
    bucket: str,
    endpoint: str,
    access_key: str,
    secret_key: str,
    params: dict[str, str],
    now: datetime.datetime | None = None,
) -> urllib.request.Request:
    """Build an AWS SigV4-signed virtual-hosted-style S3 GET request."""
    if now is None:
        now = datetime.datetime.now(datetime.timezone.utc)
    region = derive_region(endpoint)
    host = f"{bucket}.{endpoint}"
    amz_date = now.strftime("%Y%m%dT%H%M%SZ")
    date_stamp = now.strftime("%Y%m%d")

    quote = urllib.parse.quote
    canonical_query = "&".join(
        f"{quote(k, safe='-_.~')}={quote(v, safe='-_.~')}"
        for k, v in sorted(params.items())
    )
    payload_hash = hashlib.sha256(b"").hexdigest()
    canonical_headers = (
        f"host:{host}\n"
        f"x-amz-content-sha256:{payload_hash}\n"
        f"x-amz-date:{amz_date}\n"
    )
    signed_headers = "host;x-amz-content-sha256;x-amz-date"
    canonical_request = (
        f"GET\n/\n{canonical_query}\n{canonical_headers}\n"
        f"{signed_headers}\n{payload_hash}"
    )
    scope = f"{date_stamp}/{region}/s3/aws4_request"
    string_to_sign = (
        f"AWS4-HMAC-SHA256\n{amz_date}\n{scope}\n"
        f"{hashlib.sha256(canonical_request.encode('utf-8')).hexdigest()}"
    )
    k_date = _hmac_sha256(("AWS4" + secret_key).encode("utf-8"), date_stamp)
    k_region = _hmac_sha256(k_date, region)
    k_service = _hmac_sha256(k_region, "s3")
    k_signing = _hmac_sha256(k_service, "aws4_request")
    signature = hmac.new(
        k_signing, string_to_sign.encode("utf-8"), hashlib.sha256
    ).hexdigest()

    url = f"https://{host}/?{canonical_query}"
    headers = {
        "Host": host,
        "x-amz-content-sha256": payload_hash,
        "x-amz-date": amz_date,
        "Authorization": (
            f"AWS4-HMAC-SHA256 Credential={access_key}/{scope}, "
            f"SignedHeaders={signed_headers}, Signature={signature}"
        ),
    }
    return urllib.request.Request(url, headers=headers, method="GET")


def parse_list_object_versions_page(
    xml_bytes: bytes,
) -> tuple[int, int, int, int, int, bool, str, str]:
    """Parse one S3 ListObjectVersions XML response page."""
    root = ET.fromstring(xml_bytes)
    if root.tag != EXPECTED_LIST_VERSIONS_TAG:
        raise ValueError(f"Unexpected S3 XML root element: {root.tag}")
    active_bytes = hidden_bytes = active_objects = hidden_objects = 0
    for version in root.findall("s3:Version", S3_NS):
        size_text = version.findtext("s3:Size", "", S3_NS)
        if not size_text:
            raise ValueError("Missing Size element in S3 Version entry")
        size = int(size_text)
        if version.findtext("s3:IsLatest", "false", S3_NS).lower() == "true":
            active_bytes += size
            active_objects += 1
        else:
            hidden_bytes += size
            hidden_objects += 1
    delete_markers = len(root.findall("s3:DeleteMarker", S3_NS))
    is_truncated = root.findtext("s3:IsTruncated", "false", S3_NS).lower() == "true"
    next_key = root.findtext("s3:NextKeyMarker", "", S3_NS)
    next_version = root.findtext("s3:NextVersionIdMarker", "", S3_NS)
    if is_truncated and not next_key:
        raise ValueError("Truncated S3 ListVersionsResult missing NextKeyMarker")
    return (
        active_bytes,
        hidden_bytes,
        active_objects,
        hidden_objects,
        delete_markers,
        is_truncated,
        next_key,
        next_version,
    )


def scan_b2_bucket(
    bucket: str,
    endpoint: str,
    access_key: str,
    secret_key: str,
    timeout: float = 30.0,
    fetch_page=None,
) -> B2ScanResult:
    """Scan all object versions in the B2 bucket and sum active vs. hidden bytes."""
    t0 = time.monotonic()
    active_bytes = hidden_bytes = active_objects = hidden_objects = delete_markers = 0
    key_marker = ""
    version_marker = ""

    for _ in range(MAX_S3_PAGES):
        params = {"versions": "", "max-keys": "1000"}
        if key_marker:
            params["key-marker"] = key_marker
        if version_marker:
            params["version-id-marker"] = version_marker
        req = build_s3_get_request(bucket, endpoint, access_key, secret_key, params)
        if fetch_page is not None:
            body = fetch_page(req, params)
        else:
            with urllib.request.urlopen(req, timeout=timeout) as resp:
                body = resp.read()
        (
            p_active_b,
            p_hidden_b,
            p_active_o,
            p_hidden_o,
            p_markers,
            is_truncated,
            next_key,
            next_version,
        ) = parse_list_object_versions_page(body)
        active_bytes += p_active_b
        hidden_bytes += p_hidden_b
        active_objects += p_active_o
        hidden_objects += p_hidden_o
        delete_markers += p_markers
        if not is_truncated:
            break
        if (next_key, next_version) == (key_marker, version_marker):
            raise RuntimeError("S3 ListObjectVersions pagination did not advance")
        key_marker, version_marker = next_key, next_version
    else:
        raise RuntimeError(f"S3 ListObjectVersions exceeded {MAX_S3_PAGES} pages")

    now_ts = time.time()
    return B2ScanResult(
        active_bytes=active_bytes,
        hidden_bytes=hidden_bytes,
        active_objects=active_objects,
        hidden_objects=hidden_objects,
        delete_markers=delete_markers,
        duration_seconds=max(0.0, time.monotonic() - t0),
        timestamp_seconds=now_ts,
    )


def parse_kopia_snapshots(path: Path) -> list[KopiaSourceStats]:
    """Parse Kopia `snapshot list --all --json` into per-source latest completed metrics."""
    if not path.is_file():
        return []
    raw = json.loads(path.read_text(encoding="utf-8"))
    if not isinstance(raw, list):
        raise ValueError(f"Expected JSON list in {path}")

    grouped: dict[str, list[dict]] = {}
    for snap in raw:
        if not isinstance(snap, dict):
            continue
        source_obj = snap.get("source")
        if not isinstance(source_obj, dict):
            continue
        src_path = (source_obj.get("path") or "").rstrip("/")
        if not isinstance(src_path, str) or not src_path:
            continue
        source_name = src_path.rsplit("/", 1)[-1]
        grouped.setdefault(source_name, []).append(snap)

    results: list[KopiaSourceStats] = []
    for source_name in sorted(grouped):
        snaps = grouped[source_name]
        # Kopia 0.23.1 serializes Manifest.IncompleteReason as JSON field "incomplete".
        completed = [
            s
            for s in snaps
            if s.get("endTime")
            and not s.get("incomplete")
            and not s.get("incompleteReason")
        ]
        if not completed:
            continue
        latest = max(completed, key=lambda s: parse_rfc3339(s["endTime"]))
        start_dt = parse_rfc3339(latest["startTime"])
        end_dt = parse_rfc3339(latest["endTime"])
        stats = latest.get("stats")
        if not isinstance(stats, dict):
            stats = {}
        root_entry = latest.get("rootEntry")
        root_summ = root_entry.get("summ") if isinstance(root_entry, dict) else None
        if not isinstance(root_summ, dict):
            root_summ = {}
        total_size = int(stats.get("totalSize", root_summ.get("size", 0)))
        files = int(root_summ.get("files", stats.get("fileCount", 0)))
        errors = int(stats.get("errorCount", 0))
        results.append(
            KopiaSourceStats(
                source=source_name,
                snapshot_bytes=total_size,
                snapshot_files=files,
                snapshot_duration_seconds=max(0.0, (end_dt - start_dt).total_seconds()),
                snapshot_timestamp_seconds=end_dt.timestamp(),
                snapshots_retained=len(completed),
                snapshot_errors=errors,
            )
        )
    return results


def parse_object_storage_buckets(path: Path) -> list[ObjectBucketStats]:
    """Parse `kopia show <object-storage-root-obj>/data` into per-bucket byte metrics."""
    if not path.is_file():
        return []
    raw = json.loads(path.read_text(encoding="utf-8"))
    if not isinstance(raw, dict):
        raise ValueError(f"Expected JSON object in {path}")
    entries = raw.get("entries") or []
    if not isinstance(entries, list):
        raise ValueError(f"Expected entries list in {path}")
    buckets: list[ObjectBucketStats] = []
    for entry in entries:
        if not isinstance(entry, dict) or entry.get("type") != "d":
            continue
        name = entry.get("name")
        if not name:
            continue
        summ = entry.get("summ")
        if not isinstance(summ, dict):
            summ = {}
        buckets.append(
            ObjectBucketStats(
                bucket=name,
                size_bytes=int(summ.get("size", 0)),
                files=int(summ.get("files", 0)),
            )
        )
    buckets.sort(key=lambda item: item.bucket)
    return buckets


def parse_run_env(path: Path) -> RunState | None:
    """Parse KEY=VALUE run telemetry written by the kopia container after a scheduled run."""
    if not path.is_file():
        return None
    kv: dict[str, str] = {}
    for line in path.read_text(encoding="utf-8").splitlines():
        line = line.strip()
        if not line or line.startswith("#") or "=" not in line:
            continue
        k, v = line.split("=", 1)
        kv[k.strip()] = v.strip()
    if "RUN_TIMESTAMP" not in kv or "EXIT_CODE" not in kv:
        return None

    def opt_float(key: str) -> float | None:
        raw = kv.get(key, "")
        return float(raw) if raw != "" else None

    return RunState(
        run_timestamp_seconds=float(kv["RUN_TIMESTAMP"]),
        last_success_timestamp_seconds=opt_float("LAST_SUCCESS_TIMESTAMP"),
        exit_code=int(kv["EXIT_CODE"]),
        snapshot_duration_seconds=opt_float("SNAPSHOT_DURATION_SECONDS"),
        maintenance_duration_seconds=opt_float("MAINTENANCE_DURATION_SECONDS"),
        total_duration_seconds=opt_float("TOTAL_DURATION_SECONDS"),
    )


def escape_label(value: str) -> str:
    return value.replace("\\", "\\\\").replace("\n", "\\n").replace('"', '\\"')


def format_prom_float(value: float) -> str:
    if value == int(value):
        return str(int(value))
    return f"{value:.3f}".rstrip("0").rstrip(".")


def render_prometheus(
    bucket: str,
    b2_result: B2ScanResult | None,
    b2_scrape_ok: bool,
    kopia_sources: list[KopiaSourceStats],
    object_buckets: list[ObjectBucketStats],
    run_state: RunState | None,
) -> str:
    """Render all off-site backup gauges in Prometheus text exposition format."""
    b_lbl = escape_label(bucket)
    lines: list[str] = [
        "# HELP offsite_backup_b2_scrape_success Whether the last Backblaze B2 bucket version scan succeeded (1=ok, 0=error).",
        "# TYPE offsite_backup_b2_scrape_success gauge",
        f'offsite_backup_b2_scrape_success{{bucket="{b_lbl}"}} {1 if b2_scrape_ok else 0}',
    ]

    if b2_result is not None:
        lines.extend(
            [
                "# HELP offsite_backup_b2_bytes Total bytes stored in the Backblaze B2 off-site backup bucket by version state.",
                "# TYPE offsite_backup_b2_bytes gauge",
                f'offsite_backup_b2_bytes{{bucket="{b_lbl}",state="active"}} {b2_result.active_bytes}',
                f'offsite_backup_b2_bytes{{bucket="{b_lbl}",state="hidden"}} {b2_result.hidden_bytes}',
                "# HELP offsite_backup_b2_objects Total object versions and delete markers in the Backblaze B2 bucket.",
                "# TYPE offsite_backup_b2_objects gauge",
                f'offsite_backup_b2_objects{{bucket="{b_lbl}",state="active"}} {b2_result.active_objects}',
                f'offsite_backup_b2_objects{{bucket="{b_lbl}",state="hidden"}} {b2_result.hidden_objects}',
                f'offsite_backup_b2_objects{{bucket="{b_lbl}",state="delete_marker"}} {b2_result.delete_markers}',
                "# HELP offsite_backup_b2_scrape_timestamp_seconds Unix timestamp of the last successful Backblaze B2 bucket scan.",
                "# TYPE offsite_backup_b2_scrape_timestamp_seconds gauge",
                f'offsite_backup_b2_scrape_timestamp_seconds{{bucket="{b_lbl}"}} {format_prom_float(b2_result.timestamp_seconds)}',
                "# HELP offsite_backup_b2_scrape_duration_seconds Duration of the last successful Backblaze B2 bucket scan.",
                "# TYPE offsite_backup_b2_scrape_duration_seconds gauge",
                f'offsite_backup_b2_scrape_duration_seconds{{bucket="{b_lbl}"}} {format_prom_float(b2_result.duration_seconds)}',
            ]
        )

    if kopia_sources:
        lines.extend(
            [
                "# HELP offsite_backup_kopia_snapshot_bytes Logical size of the latest completed Kopia snapshot for each source.",
                "# TYPE offsite_backup_kopia_snapshot_bytes gauge",
                *[
                    f'offsite_backup_kopia_snapshot_bytes{{source="{escape_label(s.source)}"}} {s.snapshot_bytes}'
                    for s in kopia_sources
                ],
                "# HELP offsite_backup_kopia_snapshot_files File count of the latest completed Kopia snapshot for each source.",
                "# TYPE offsite_backup_kopia_snapshot_files gauge",
                *[
                    f'offsite_backup_kopia_snapshot_files{{source="{escape_label(s.source)}"}} {s.snapshot_files}'
                    for s in kopia_sources
                ],
                "# HELP offsite_backup_kopia_snapshot_duration_seconds Duration of the latest completed Kopia snapshot for each source.",
                "# TYPE offsite_backup_kopia_snapshot_duration_seconds gauge",
                *[
                    f'offsite_backup_kopia_snapshot_duration_seconds{{source="{escape_label(s.source)}"}} {format_prom_float(s.snapshot_duration_seconds)}'
                    for s in kopia_sources
                ],
                "# HELP offsite_backup_kopia_snapshot_timestamp_seconds Completion timestamp of the latest completed Kopia snapshot for each source.",
                "# TYPE offsite_backup_kopia_snapshot_timestamp_seconds gauge",
                *[
                    f'offsite_backup_kopia_snapshot_timestamp_seconds{{source="{escape_label(s.source)}"}} {format_prom_float(s.snapshot_timestamp_seconds)}'
                    for s in kopia_sources
                ],
                "# HELP offsite_backup_kopia_snapshots_retained Number of completed Kopia snapshots retained in the repository for each source.",
                "# TYPE offsite_backup_kopia_snapshots_retained gauge",
                *[
                    f'offsite_backup_kopia_snapshots_retained{{source="{escape_label(s.source)}"}} {s.snapshots_retained}'
                    for s in kopia_sources
                ],
                "# HELP offsite_backup_kopia_snapshot_errors Error count reported on the latest completed Kopia snapshot for each source.",
                "# TYPE offsite_backup_kopia_snapshot_errors gauge",
                *[
                    f'offsite_backup_kopia_snapshot_errors{{source="{escape_label(s.source)}"}} {s.snapshot_errors}'
                    for s in kopia_sources
                ],
            ]
        )

    if object_buckets:
        lines.extend(
            [
                "# HELP offsite_backup_object_bucket_bytes Size of each object-storage data directory captured in the latest Kopia snapshot.",
                "# TYPE offsite_backup_object_bucket_bytes gauge",
                *[
                    f'offsite_backup_object_bucket_bytes{{bucket="{escape_label(b.bucket)}"}} {b.size_bytes}'
                    for b in object_buckets
                ],
                "# HELP offsite_backup_object_bucket_files File count of each object-storage data directory captured in the latest Kopia snapshot.",
                "# TYPE offsite_backup_object_bucket_files gauge",
                *[
                    f'offsite_backup_object_bucket_files{{bucket="{escape_label(b.bucket)}"}} {b.files}'
                    for b in object_buckets
                ],
            ]
        )

    if run_state is not None:
        lines.extend(
            [
                "# HELP offsite_backup_last_run_exit_code Exit code of the last scheduled off-site backup run (0=success).",
                "# TYPE offsite_backup_last_run_exit_code gauge",
                f"offsite_backup_last_run_exit_code {run_state.exit_code}",
                "# HELP offsite_backup_last_run_timestamp_seconds Completion timestamp of the last scheduled off-site backup run.",
                "# TYPE offsite_backup_last_run_timestamp_seconds gauge",
                f"offsite_backup_last_run_timestamp_seconds {format_prom_float(run_state.run_timestamp_seconds)}",
            ]
        )
        if run_state.last_success_timestamp_seconds is not None:
            lines.extend(
                [
                    "# HELP offsite_backup_last_success_timestamp_seconds Completion timestamp of the last successful scheduled off-site backup run.",
                    "# TYPE offsite_backup_last_success_timestamp_seconds gauge",
                    f"offsite_backup_last_success_timestamp_seconds {format_prom_float(run_state.last_success_timestamp_seconds)}",
                ]
            )
        phase_values = [
            ("snapshot", run_state.snapshot_duration_seconds),
            ("maintenance", run_state.maintenance_duration_seconds),
            ("total", run_state.total_duration_seconds),
        ]
        present_phases = [(p, v) for p, v in phase_values if v is not None]
        if present_phases:
            lines.extend(
                [
                    "# HELP offsite_backup_last_run_duration_seconds Duration of the last scheduled off-site backup run by phase.",
                    "# TYPE offsite_backup_last_run_duration_seconds gauge",
                    *[
                        f'offsite_backup_last_run_duration_seconds{{phase="{phase}"}} {format_prom_float(val)}'
                        for phase, val in present_phases
                    ],
                ]
            )

    return "\n".join(lines) + "\n"


def write_textfile_atomic(dest: Path, content: str) -> None:
    """Write a Prometheus textfile atomically with world-readable 0644 permissions."""
    tmp = dest.with_suffix(dest.suffix + ".tmp")
    tmp.write_text(content, encoding="utf-8")
    os.chmod(tmp, 0o644)
    os.replace(tmp, dest)


def state_mtime_signature(state_dir: Path) -> tuple[float | None, float | None, float | None]:
    names = ("snapshots.json", "object_storage_data.json", "run.env")
    sig: list[float | None] = []
    for name in names:
        p = state_dir / name
        try:
            sig.append(p.stat().st_mtime)
        except FileNotFoundError:
            sig.append(None)
    return (sig[0], sig[1], sig[2])


def collect_once(
    bucket: str,
    endpoint: str,
    access_key: str,
    secret_key: str,
    state_dir: Path,
    out_file: Path,
    last_b2: B2ScanResult | None = None,
    scanner=None,
    ready_file: Path | None = None,
) -> tuple[B2ScanResult | None, bool]:
    """Run one metrics collection pass and write out_file atomically."""
    scan_fn = scanner or scan_b2_bucket
    b2_result = last_b2
    try:
        b2_result = scan_fn(bucket, endpoint, access_key, secret_key)
        b2_ok = True
        print(
            f"b2 scan ok: active={b2_result.active_bytes} hidden={b2_result.hidden_bytes} "
            f"delete_markers={b2_result.delete_markers} dur={b2_result.duration_seconds:.1f}s",
            flush=True,
        )
    except (
        urllib.error.URLError,
        http.client.HTTPException,
        ET.ParseError,
        OSError,
        RuntimeError,
        ValueError,
    ) as exc:
        b2_ok = False
        print(f"b2 scan failed: {exc}", file=sys.stderr, flush=True)

    kopia_sources: list[KopiaSourceStats] = []
    try:
        kopia_sources = parse_kopia_snapshots(state_dir / "snapshots.json")
    except (OSError, ValueError, KeyError, TypeError, AttributeError) as exc:
        print(f"kopia snapshots parse failed: {exc}", file=sys.stderr, flush=True)

    object_buckets: list[ObjectBucketStats] = []
    try:
        object_buckets = parse_object_storage_buckets(state_dir / "object_storage_data.json")
    except (OSError, ValueError, KeyError, TypeError, AttributeError) as exc:
        print(f"object-storage buckets parse failed: {exc}", file=sys.stderr, flush=True)

    run_state: RunState | None = None
    try:
        run_state = parse_run_env(state_dir / "run.env")
    except (OSError, ValueError, TypeError, AttributeError) as exc:
        print(f"run.env parse failed: {exc}", file=sys.stderr, flush=True)

    content = render_prometheus(
        bucket=bucket,
        b2_result=b2_result,
        b2_scrape_ok=b2_ok,
        kopia_sources=kopia_sources,
        object_buckets=object_buckets,
        run_state=run_state,
    )
    write_textfile_atomic(out_file, content)
    if ready_file is not None:
        ready_file.write_text(f"{int(time.time())}\n", encoding="utf-8")
    return b2_result, b2_ok


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--once", action="store_true", help="Run a single collection pass and exit.")
    parser.add_argument("--state-dir", type=Path, default=Path(os.environ.get("STATE_DIR", "/state")))
    parser.add_argument(
        "--out-file",
        type=Path,
        default=Path(os.environ.get("TEXTFILE_PATH", "/textfile/offsite_backup.prom")),
    )
    parser.add_argument(
        "--ready-file",
        type=Path,
        default=Path(os.environ.get("READY_FILE", "/tmp/ready")),
    )
    args = parser.parse_args()

    bucket = os.environ["B2_BUCKET"]
    endpoint = os.environ["B2_ENDPOINT"]
    access_key = os.environ["AWS_ACCESS_KEY_ID"]
    secret_key = os.environ["AWS_SECRET_ACCESS_KEY"]

    # 4 B2 scans/day (~28 ListObjectVersions pages each = ~112 Class C calls/day,
    # well under Backblaze B2's 2,500 free Class C transactions/day).
    poll_interval = int(os.environ.get("POLL_INTERVAL_SECONDS", "60"))
    b2_refresh_interval = int(os.environ.get("B2_REFRESH_INTERVAL_SECONDS", "21600"))
    b2_retry_interval = int(os.environ.get("B2_RETRY_INTERVAL_SECONDS", "900"))
    startup_wait = int(os.environ.get("STARTUP_STATE_WAIT_SECONDS", "30"))

    if args.once:
        _, b2_ok = collect_once(
            bucket,
            endpoint,
            access_key,
            secret_key,
            args.state_dir,
            args.out_file,
            ready_file=args.ready_file,
        )
        return 0 if b2_ok else 1

    # Give the sibling kopia container a short window on boot to write snapshots.json.
    deadline = time.monotonic() + startup_wait
    while time.monotonic() < deadline and not (args.state_dir / "snapshots.json").is_file():
        time.sleep(2)

    last_b2: B2ScanResult | None = None
    last_b2_ok = False
    last_b2_attempt = 0.0
    last_sig: tuple[float | None, float | None, float | None] | None = None

    while True:
        now_mono = time.monotonic()
        sig = state_mtime_signature(args.state_dir)
        state_changed = last_sig is None or sig != last_sig
        interval = b2_refresh_interval if last_b2_ok else b2_retry_interval
        b2_due = last_b2_attempt == 0.0 or state_changed or (now_mono - last_b2_attempt) >= interval

        if b2_due:
            last_b2_attempt = now_mono
            last_b2, last_b2_ok = collect_once(
                bucket,
                endpoint,
                access_key,
                secret_key,
                args.state_dir,
                args.out_file,
                last_b2=last_b2,
                ready_file=args.ready_file,
            )
            last_sig = sig

        time.sleep(poll_interval)


if __name__ == "__main__":
    raise SystemExit(main())
