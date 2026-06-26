.PHONY: build test test-integration test-race lint clean

GO ?= go

build:
	$(GO) build ./...

# Plain test suite (no integration tag). Use in fast feedback loops.
test:
	$(GO) test ./...

# -race across all packages. Required by GLOBAL.md Section 1 P0 gate.
test-race:
	$(GO) test -race ./...

# End-to-end boot test. Spawns the real binary in a temp dir and dials
# the unix socket. Lives behind a build tag so it doesn't run on
# plain `go test ./...`.
test-integration:
	$(GO) test -race -tags integration ./cmd/mintmux/...

# Convenience: full P0 gate. Run before declaring a milestone done.
p0-gate: build test-race test-integration

lint:
	command -v golangci-lint >/dev/null && golangci-lint run || echo "golangci-lint not installed; skipping"

clean:
	rm -f cmd/mintmux/mintmux cmd/jsonl-watch/jsonl-watch
