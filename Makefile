VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)
E2E_HOME := $(CURDIR)/.amai-agent/e2e

.PHONY: build install check test e2e release

PREFIX ?= $(HOME)/.local

build:
	go build -trimpath -ldflags '$(LDFLAGS)' -o bin/ ./cmd/...

install: build
	install -d $(PREFIX)/bin
	install bin/amai-agent $(PREFIX)/bin/amai-agent

check:
	test -z "$$(gofmt -l .)"
	go vet ./...

test:
	go test -race ./internal/...

# Real ACPX, mock agent: no account or model needed.
e2e: build
	./bin/amai-agent --home $(E2E_HOME) setup none
	AMAI_E2E_RUNTIME=$(E2E_HOME)/runtime go test -count=1 -parallel 12 ./e2e

release:
	for p in darwin/arm64 darwin/amd64 linux/arm64 linux/amd64; do \
	  CGO_ENABLED=0 GOOS=$${p%/*} GOARCH=$${p#*/} go build -trimpath -ldflags '$(LDFLAGS)' \
	    -o dist/amai-agent-$${p%/*}-$${p#*/} ./cmd/amai-agent || exit 1; done
	cd dist && shasum -a 256 amai-agent-darwin-arm64 > SHA256SUMS
