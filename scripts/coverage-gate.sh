#!/usr/bin/env bash
set -euo pipefail

usage() {
	cat <<'EOF'
Usage: coverage-gate.sh [options]

Enforce a minimum Go statement-coverage threshold and emit structured metrics.

Options:
  --min-coverage <float>  Minimum required statement coverage % (default: 70.0)
  --profile <path>        Use an existing Go coverprofile instead of running go test
  --json                  Emit structured JSON to stdout instead of a table
  --json-out <path>       Write structured JSON summary to the specified file
  --trend-file <path>     Append a compact JSONL trend record to the specified file
  -h, --help              Show this help message
EOF
}

min_coverage="70.0"
profile_path=""
emit_json=0
json_out=""
trend_file=""

while [ $# -gt 0 ]; do
	case "$1" in
	--min-coverage)
		if [ $# -lt 2 ]; then
			echo "coverage-gate error: --min-coverage requires a value" >&2
			exit 2
		fi
		min_coverage="$2"
		shift 2
		;;
	--min-coverage=*)
		min_coverage="${1#*=}"
		shift
		;;
	--profile)
		if [ $# -lt 2 ]; then
			echo "coverage-gate error: --profile requires a value" >&2
			exit 2
		fi
		profile_path="$2"
		shift 2
		;;
	--profile=*)
		profile_path="${1#*=}"
		shift
		;;
	--json)
		emit_json=1
		shift
		;;
	--json-out)
		if [ $# -lt 2 ]; then
			echo "coverage-gate error: --json-out requires a value" >&2
			exit 2
		fi
		json_out="$2"
		shift 2
		;;
	--json-out=*)
		json_out="${1#*=}"
		shift
		;;
	--trend-file)
		if [ $# -lt 2 ]; then
			echo "coverage-gate error: --trend-file requires a value" >&2
			exit 2
		fi
		trend_file="$2"
		shift 2
		;;
	--trend-file=*)
		trend_file="${1#*=}"
		shift
		;;
	-h | --help)
		usage
		exit 0
		;;
	*)
		echo "coverage-gate error: unknown argument: $1" >&2
		usage >&2
		exit 2
		;;
	esac
done

# Validate --min-coverage is a finite decimal number in [0, 100] and normalize it.
if ! min_coverage_norm="$(LC_ALL=C awk -v val="$min_coverage" '
BEGIN {
	if (val !~ /^([0-9]+([.][0-9]+)?|[.][0-9]+)$/) {
		exit 1
	}
	num = val + 0
	if (num < 0 || num > 100) {
		exit 1
	}
	s = sprintf("%.6f", num)
	sub(/0+$/, "", s)
	if (s ~ /\.$/) {
		s = s "0"
	}
	print s
}
')"; then
	echo "coverage-gate error: --min-coverage must be a number between 0 and 100 (got: $min_coverage)" >&2
	exit 2
fi

tmp_profile=""
cleanup() {
	if [ -n "$tmp_profile" ] && [ -f "$tmp_profile" ]; then
		rm -f "$tmp_profile"
	fi
}
trap cleanup EXIT

if [ -n "$profile_path" ]; then
	if [ ! -f "$profile_path" ] || [ ! -r "$profile_path" ]; then
		echo "coverage-gate error: coverprofile not found or not readable: $profile_path" >&2
		exit 1
	fi
else
	tmp_profile="$(mktemp "${TMPDIR:-/tmp}/holt-coverage-XXXXXX.out")"
	profile_path="$tmp_profile"
	if [ "$emit_json" -eq 1 ]; then
		if ! CGO_ENABLED=0 go test -coverprofile="$profile_path" ./... >&2; then
			echo "coverage-gate error: go test failed" >&2
			exit 1
		fi
	else
		if ! CGO_ENABLED=0 go test -coverprofile="$profile_path" ./...; then
			echo "coverage-gate error: go test failed" >&2
			exit 1
		fi
	fi
fi

if ! cover_func_out="$(go tool cover -func="$profile_path")"; then
	echo "coverage-gate error: go tool cover -func failed for $profile_path" >&2
	exit 1
fi

total_pct="$(printf '%s\n' "$cover_func_out" | LC_ALL=C awk '
/^total:[[:space:]]/ {
	pct = $NF
	sub(/%$/, "", pct)
	if (pct ~ /^[0-9]+([.][0-9]+)?$/) {
		printf "%.1f\n", pct + 0
		found = 1
	}
}
END {
	if (!found) {
		exit 1
	}
}
')" || {
	echo "coverage-gate error: failed to parse total statement coverage from go tool cover output" >&2
	exit 1
}

# Compute exact statement-weighted per-package coverage from the coverprofile,
# matching go test statement coverage and go tool cover -func total.
pkg_lines="$(LC_ALL=C awk '
NR == 1 && /^mode:/ { next }
NF >= 3 {
	colon = index($1, ":")
	if (colon <= 1) {
		next
	}
	file = substr($1, 1, colon - 1)
	pkg = file
	if (sub(/\/[^\/]+$/, "", pkg) == 0) {
		pkg = "."
	}
	key = $1
	stmts = $2 + 0
	cnt = $3 + 0
	if (!(key in seen)) {
		seen[key] = 1
		tot[pkg] += stmts
	}
	if (cnt > 0 && !(key in hit)) {
		hit[key] = 1
		cov[pkg] += stmts
	}
}
END {
	for (p in tot) {
		pct = (tot[p] > 0) ? (100.0 * cov[p] / tot[p]) : 0.0
		printf "%s\t%.1f\n", p, pct
	}
}
' "$profile_path" | LC_ALL=C sort)"

if [ -n "$pkg_lines" ]; then
	package_count="$(printf '%s\n' "$pkg_lines" | wc -l | awk '{print $1}')"
else
	package_count=0
fi

passed_bool="false"
passed_exit=1
if LC_ALL=C awk -v total="$total_pct" -v min="$min_coverage_norm" 'BEGIN { exit !(total + 0 >= min + 0) }'; then
	passed_bool="true"
	passed_exit=0
fi

timestamp_utc="$(date -u +"%Y-%m-%dT%H:%M:%SZ")"
git_sha="$(git rev-parse --short HEAD 2>/dev/null || echo "unknown")"

json_payload="$(printf '%s\n' "$pkg_lines" | LC_ALL=C awk \
	-v ts="$timestamp_utc" \
	-v sha="$git_sha" \
	-v total="$total_pct" \
	-v min="$min_coverage_norm" \
	-v passed="$passed_bool" '
function json_escape(s) {
	gsub(/\\/, "\\\\", s)
	gsub(/"/, "\\\"", s)
	gsub(/\t/, "\\t", s)
	gsub(/\r/, "\\r", s)
	gsub(/\n/, "\\n", s)
	return s
}
BEGIN {
	FS = "\t"
	n = 0
}
NF >= 2 && $1 != "" {
	n++
	pkgs[n] = $1
	pcts[n] = $2
}
END {
	printf "{\n"
	printf "  \"schema_version\": 1,\n"
	printf "  \"timestamp_utc\": \"%s\",\n", json_escape(ts)
	printf "  \"git_sha\": \"%s\",\n", json_escape(sha)
	printf "  \"total_pct\": %s,\n", total
	printf "  \"min_threshold_pct\": %s,\n", min
	printf "  \"passed\": %s,\n", passed
	if (n == 0) {
		printf "  \"packages\": []\n"
	} else {
		printf "  \"packages\": [\n"
		for (i = 1; i <= n; i++) {
			comma = (i < n) ? "," : ""
			printf "    {\"package\": \"%s\", \"coverage_pct\": %s}%s\n", json_escape(pkgs[i]), pcts[i], comma
		}
		printf "  ]\n"
	}
	printf "}\n"
}
')"

if [ -n "$json_out" ]; then
	json_out_dir="$(dirname "$json_out")"
	if [ -n "$json_out_dir" ] && [ "$json_out_dir" != "." ]; then
		mkdir -p "$json_out_dir"
	fi
	printf '%s\n' "$json_payload" >"$json_out"
fi

if [ -n "$trend_file" ]; then
	trend_dir="$(dirname "$trend_file")"
	if [ -n "$trend_dir" ] && [ "$trend_dir" != "." ]; then
		mkdir -p "$trend_dir"
	fi
	LC_ALL=C awk \
		-v ts="$timestamp_utc" \
		-v sha="$git_sha" \
		-v total="$total_pct" \
		-v min="$min_coverage_norm" \
		-v passed="$passed_bool" \
		-v pkg_count="$package_count" '
function json_escape(s) {
	gsub(/\\/, "\\\\", s)
	gsub(/"/, "\\\"", s)
	gsub(/\t/, "\\t", s)
	gsub(/\r/, "\\r", s)
	gsub(/\n/, "\\n", s)
	return s
}
BEGIN {
	printf "{\"timestamp_utc\":\"%s\",\"git_sha\":\"%s\",\"total_pct\":%s,\"min_threshold_pct\":%s,\"passed\":%s,\"package_count\":%d}\n",
		json_escape(ts), json_escape(sha), total, min, passed, pkg_count
}
' >>"$trend_file"
fi

if [ "$emit_json" -eq 1 ]; then
	printf '%s\n' "$json_payload"
else
	status_label="PASS"
	if [ "$passed_exit" -ne 0 ]; then
		status_label="FAIL"
	fi
	printf '\n=== Coverage Gate (%s) ===\n' "$status_label"
	printf 'Total statement coverage: %s%% (minimum: %s%%)\n' "$total_pct" "$min_coverage_norm"
	printf 'Git SHA: %s | Timestamp: %s\n' "$git_sha" "$timestamp_utc"
	if [ -n "$pkg_lines" ]; then
		printf '\n%-52s %10s\n' "Package" "Coverage"
		printf '%-52s %10s\n' "----------------------------------------------------" "----------"
		printf '%s\n' "$pkg_lines" | LC_ALL=C awk -F'\t' '{ printf "%-52s %9s%%\n", $1, $2 }'
	fi
fi

if [ "$passed_exit" -ne 0 ]; then
	echo "coverage-gate: FAIL total statement coverage ${total_pct}% is below minimum threshold ${min_coverage_norm}%" >&2
	exit 1
fi

exit 0
