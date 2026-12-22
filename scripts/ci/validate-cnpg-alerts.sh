#!/usr/bin/env bash
# Exercise the CloudNativePG cluster rules kept next to each database cluster
# and the backup rules shipped with the Barman Cloud plugin.
set -euo pipefail
ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$ROOT_DIR"
python3 scripts/ci/test-cnpg-monitoring.py
test_dir="$(mktemp -d)"
trap 'rm -rf "$test_dir"' EXIT
yq '.spec' kubernetes/apps/iot/visionect/app/alerts.yaml > "$test_dir/visionect.yaml"
yq '.spec' kubernetes/apps/printing/bambuddy/app/alerts.yaml > "$test_dir/bambuddy.yaml"
yq '.spec' kubernetes/apps/personal/dawarich/app/alerts.yaml > "$test_dir/dawarich.yaml"
yq '.spec' kubernetes/apps/personal/hangar/app/alerts.yaml > "$test_dir/hangar.yaml"
yq '.spec' kubernetes/apps/cnpg-system/plugin-barman-cloud/app/alerts.yaml > "$test_dir/backups.yaml"
promtool check rules "$test_dir/visionect.yaml" "$test_dir/bambuddy.yaml" "$test_dir/dawarich.yaml" "$test_dir/hangar.yaml" "$test_dir/backups.yaml"
cp scripts/monitoring/cnpg-alerts.test.yaml "$test_dir/tests.yaml"
promtool test rules "$test_dir/tests.yaml"
