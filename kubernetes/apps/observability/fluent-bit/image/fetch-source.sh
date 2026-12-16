#!/usr/bin/env bash
# Fetch and verify the pinned upstream Fluent Bit source archive by immutable commit SHA.
set -euo pipefail

out_dir=${1:?destination directory for extracted source}
script_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
repo_root=$(cd "$script_dir/../../../../.." && pwd)

expected=$(python3 "$repo_root/scripts/ci/fluent-bit-inputs.py" expected)
release=$(sed -n 's/^release=//p' <<<"$expected")
commit=$(sed -n 's/^commit=//p' <<<"$expected")
[[ -n $release && $commit =~ ^[a-f0-9]{40}$ ]]

rm -rf "$out_dir"
mkdir -p "$out_dir"
archive="$out_dir/fluent-bit-${commit}.tar.gz"
curl --fail --silent --show-error --location \
    --retry 3 --retry-delay 5 \
    "https://github.com/fluent/fluent-bit/archive/${commit}.tar.gz" \
    -o "$archive"

src_dir="$out_dir/src"
mkdir -p "$src_dir"
tar -xzf "$archive" -C "$src_dir" --strip-components=1
rm -f "$archive"

# Verify the extracted commit actually declares the pinned release version so a
# mismatched tag/commit pair can never build the wrong release silently.
python3 - "$src_dir/CMakeLists.txt" "$release" <<'PY'
import pathlib, re, sys
cmake = pathlib.Path(sys.argv[1]).read_text()
expected = sys.argv[2]
parts = []
for key in ("FLB_VERSION_MAJOR", "FLB_VERSION_MINOR", "FLB_VERSION_PATCH"):
    m = re.search(rf"set\({key}\s+(\d+)\)", cmake)
    if not m:
        raise SystemExit(f"missing {key} in {sys.argv[1]}")
    parts.append(m.group(1))
actual = ".".join(parts)
if actual != expected:
    raise SystemExit(f"CMakeLists.txt version {actual} != pinned release {expected}")
PY

[[ -f "$src_dir/dockerfiles/Dockerfile" ]] || { echo "missing dockerfiles/Dockerfile in extracted source" >&2; exit 1; }
printf '%s\n' "$src_dir"
