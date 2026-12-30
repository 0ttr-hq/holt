#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"
GATE="$REPO_ROOT/scripts/coverage-gate.sh"

if [ ! -x "$GATE" ]; then
	echo "FAIL: $GATE is missing or not executable" >&2
	exit 1
fi

TMP_DIR="$(mktemp -d "${TMPDIR:-/tmp}/holt-coverage-gate-test-XXXXXX")"
cleanup() {
	rm -rf "$TMP_DIR"
}
trap cleanup EXIT

cd "$REPO_ROOT"

# Synthetic coverprofile with 2 packages and 20 total statements:
#   internal/vector: 10/10 covered (100.0%)
#   internal/embed:   6/10 covered (60.0%)
#   total:           16/20 covered (80.0%)
PASS_PROFILE="$TMP_DIR/pass.cov"
cat >"$PASS_PROFILE" <<'EOF'
mode: set
github.com/0ttr-hq/holt/internal/vector/cosine.go:7.35,10.2 5 1
github.com/0ttr-hq/holt/internal/vector/cosine.go:11.2,22.10 5 1
github.com/0ttr-hq/holt/internal/embed/ollama.go:35.70,42.2 6 1
github.com/0ttr-hq/holt/internal/embed/ollama.go:43.2,49.2 4 0
EOF

# Synthetic coverprofile with 2 packages and 20 total statements:
#   internal/vector: 4/10 covered (40.0%)
#   internal/embed:  4/10 covered (40.0%)
#   total:           8/20 covered (40.0%)
FAIL_PROFILE="$TMP_DIR/fail.cov"
cat >"$FAIL_PROFILE" <<'EOF'
mode: set
github.com/0ttr-hq/holt/internal/vector/cosine.go:7.35,10.2 4 1
github.com/0ttr-hq/holt/internal/vector/cosine.go:11.2,22.10 6 0
github.com/0ttr-hq/holt/internal/embed/ollama.go:35.70,42.2 4 1
github.com/0ttr-hq/holt/internal/embed/ollama.go:43.2,49.2 6 0
EOF

pass_count=0

echo "Test 1: Passing above threshold with --json and --json-out"
JSON_OUT="$TMP_DIR/nested/summary.json"
TREND_FILE="$TMP_DIR/trend/coverage.jsonl"
STDOUT_PASS="$TMP_DIR/pass.stdout"
STDERR_PASS="$TMP_DIR/pass.stderr"

"$GATE" \
	--profile "$PASS_PROFILE" \
	--min-coverage 70.0 \
	--json \
	--json-out "$JSON_OUT" \
	--trend-file "$TREND_FILE" \
	>"$STDOUT_PASS" 2>"$STDERR_PASS"

python3 - "$STDOUT_PASS" "$JSON_OUT" <<'PY'
import json
import sys

with open(sys.argv[1], "r", encoding="utf-8") as f:
    out = json.load(f)
with open(sys.argv[2], "r", encoding="utf-8") as f:
    out_file = json.load(f)

assert out == out_file, f"stdout JSON != --json-out JSON:\n{out}\nvs\n{out_file}"
assert out["schema_version"] == 1
assert isinstance(out["timestamp_utc"], str) and out["timestamp_utc"].endswith("Z")
assert isinstance(out["git_sha"], str) and len(out["git_sha"]) > 0
assert out["total_pct"] == 80.0, f"expected 80.0, got {out['total_pct']}"
assert out["min_threshold_pct"] == 70.0, f"expected 70.0, got {out['min_threshold_pct']}"
assert out["passed"] is True

pkgs = {p["package"]: p["coverage_pct"] for p in out["packages"]}
assert pkgs == {
    "github.com/0ttr-hq/holt/internal/embed": 60.0,
    "github.com/0ttr-hq/holt/internal/vector": 100.0,
}, f"unexpected packages: {pkgs}"
PY
pass_count=$((pass_count + 1))

echo "Test 2: Failing below threshold exits 1, emits passed: false, and appends 2nd trend line"
STDOUT_FAIL="$TMP_DIR/fail.stdout"
STDERR_FAIL="$TMP_DIR/fail.stderr"
set +e
"$GATE" \
	--profile "$FAIL_PROFILE" \
	--min-coverage 70.0 \
	--json \
	--trend-file "$TREND_FILE" \
	>"$STDOUT_FAIL" 2>"$STDERR_FAIL"
rc=$?
set -e

if [ "$rc" -ne 1 ]; then
	echo "FAIL: expected exit code 1 for below-threshold profile, got $rc" >&2
	exit 1
fi
if ! grep -q "below minimum threshold" "$STDERR_FAIL"; then
	echo "FAIL: expected clear threshold error message on stderr, got: $(cat "$STDERR_FAIL")" >&2
	exit 1
fi

python3 - "$STDOUT_FAIL" "$TREND_FILE" <<'PY'
import json
import sys

with open(sys.argv[1], "r", encoding="utf-8") as f:
    out = json.load(f)

assert out["schema_version"] == 1
assert out["total_pct"] == 40.0, f"expected 40.0, got {out['total_pct']}"
assert out["min_threshold_pct"] == 70.0
assert out["passed"] is False
assert len(out["packages"]) == 2

with open(sys.argv[2], "r", encoding="utf-8") as f:
    lines = [line.rstrip("\n") for line in f if line.strip()]

assert len(lines) == 2, f"expected 2 JSONL trend lines, got {len(lines)}"
rec1 = json.loads(lines[0])
rec2 = json.loads(lines[1])

required_keys = {
    "timestamp_utc",
    "git_sha",
    "total_pct",
    "min_threshold_pct",
    "passed",
    "package_count",
}
assert set(rec1.keys()) == required_keys, f"unexpected keys in line 1: {rec1.keys()}"
assert set(rec2.keys()) == required_keys, f"unexpected keys in line 2: {rec2.keys()}"

assert rec1["total_pct"] == 80.0 and rec1["passed"] is True and rec1["package_count"] == 2
assert rec2["total_pct"] == 40.0 and rec2["passed"] is False and rec2["package_count"] == 2
PY
pass_count=$((pass_count + 1))

echo "Test 3: Human-readable output mode"
HUMAN_OUT="$("$GATE" --profile "$PASS_PROFILE" --min-coverage 70.0)"
if ! printf '%s\n' "$HUMAN_OUT" | grep -q "Coverage Gate (PASS)"; then
	echo "FAIL: expected PASS header in human output, got: $HUMAN_OUT" >&2
	exit 1
fi
if ! printf '%s\n' "$HUMAN_OUT" | grep -q "github.com/0ttr-hq/holt/internal/vector"; then
	echo "FAIL: expected package line in human output, got: $HUMAN_OUT" >&2
	exit 1
fi
pass_count=$((pass_count + 1))

echo "Test 4: Edge cases (missing profile and invalid threshold)"
set +e
"$GATE" --profile "$TMP_DIR/does-not-exist.cov" >/dev/null 2>&1
rc_missing=$?
"$GATE" --profile "$PASS_PROFILE" --min-coverage invalid >/dev/null 2>&1
rc_invalid=$?
"$GATE" --profile "$PASS_PROFILE" --min-coverage 101.5 >/dev/null 2>&1
rc_oob=$?
set -e

if [ "$rc_missing" -eq 0 ]; then
	echo "FAIL: expected non-zero exit for missing profile" >&2
	exit 1
fi
if [ "$rc_invalid" -ne 2 ]; then
	echo "FAIL: expected exit code 2 for invalid threshold, got $rc_invalid" >&2
	exit 1
fi
if [ "$rc_oob" -ne 2 ]; then
	echo "FAIL: expected exit code 2 for out-of-range threshold, got $rc_oob" >&2
	exit 1
fi
pass_count=$((pass_count + 1))

echo "PASS: all $pass_count coverage-gate test suites succeeded"
