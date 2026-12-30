.PHONY: check lint test smoke site bench

SHELL := /usr/bin/env bash

check: lint test smoke

site:
	CGO_ENABLED=0 go run ./cmd/holt-site -out site/dist

lint:
	@set -euo pipefail; \
	unformatted=$$(gofmt -l .); \
	if [ -n "$$unformatted" ]; then \
		echo "Unformatted files:"; \
		echo "$$unformatted"; \
		exit 1; \
	fi
	go mod tidy
	git diff --exit-code go.mod go.sum
	go vet ./...

test:
	CGO_ENABLED=0 go test -v ./...
	CGO_ENABLED=0 go test -v -run TestMigration ./internal/store
	CGO_ENABLED=0 go run ./cmd/holt-eval

smoke:
	@set -euo pipefail; \
	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o holt ./cmd/holt; \
	if command -v file >/dev/null 2>&1; then file holt; fi; \
	if command -v ldd >/dev/null 2>&1; then \
		ldd_out=$$(ldd holt 2>&1 || true); \
		echo "$$ldd_out"; \
		echo "$$ldd_out" | grep -Eq "not a dynamic executable|statically linked"; \
	fi; \
	test "$$(./holt version)" = "holt 1.0.0"; \
	echo '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}' | ./holt mcp | grep -q '"name":"holt"'; \
	./holt telemetry status | grep -qi "disabled"; \
	./holt telemetry status --json | grep -q '"enabled": false'; \
	feedback_json=$$(./holt feedback --kind bug --title "CI smoke test" --json); \
	echo "$$feedback_json" | grep -q 'https://github.com/0ttr-hq/holt/issues/new?'; \
	echo "$$feedback_json" | grep -q '"holt_version": "1.0.0"'; \
	feedback_tmp=$$(mktemp); \
	./holt feedback --kind bug --title "CI smoke test" --out "$$feedback_tmp" >/dev/null; \
	test -s "$$feedback_tmp"; \
	grep -q "## Diagnostics" "$$feedback_tmp"; \
	rm -f "$$feedback_tmp"; \
	./holt serve --db :memory: --token local-smoke-check --ollama-url "" & \
	SERVER_PID=$$!; \
	trap 'kill "$$SERVER_PID" 2>/dev/null || true' EXIT; \
	for _ in $$(seq 1 20); do \
		if curl -sf http://127.0.0.1:8790/healthz >/dev/null; then \
			curl -sf http://127.0.0.1:8790/healthz; \
			echo ""; \
			exit 0; \
		fi; \
		sleep 0.25; \
	done; \
	echo "holt failed to pass /healthz smoke test" >&2; \
	exit 1

bench:
	CGO_ENABLED=0 go run ./bench --json-out bench-results.json --md-out bench-results.md
