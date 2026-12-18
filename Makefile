GO ?= go
VERSION ?= dev
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: test build

test:
	$(GO) test ./...

build:
	mkdir -p bin
	$(GO) build -trimpath -ldflags "$(LDFLAGS)" -o bin/dwb ./cmd/dwb
	$(GO) build -trimpath -ldflags "$(LDFLAGS)" -o bin/dwb-host ./cmd/dwb-host
