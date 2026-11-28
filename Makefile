# EndlexAPI is updated by hand, never by itself: `make install` then restart the unit.

VERSION := $(shell git describe --always --dirty 2>/dev/null || echo dev)
BIN     := bin/endlexapi
PREFIX  ?= $(HOME)/.local
CADDY_BIN ?=

.PHONY: build test test-caddy vet install caddy-boot

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o $(BIN) ./cmd/endlexapi

vet:
	@unformatted=$$(gofmt -l .); if [ -n "$$unformatted" ]; then echo "gofmt needed: $$unformatted"; exit 1; fi
	go vet ./...

test: vet
	go test -race ./...

# The Caddy client tests need a real caddy binary.
test-caddy:
	CADDY_BIN=$(CADDY_BIN) go test -count=1 -v ./internal/caddy/

install: build
	install -D -m 0755 $(BIN) $(PREFIX)/bin/endlexapi

caddy-boot: build
	$(BIN) caddy-boot
