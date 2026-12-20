VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
DATE ?= $(shell date -u +%Y-%m-%d)
CARGO ?= $(if $(wildcard $(HOME)/.cargo/bin/cargo),$(HOME)/.cargo/bin/cargo,cargo)
RELEASE = $(CURDIR)/target/release/pearl

.PHONY: build release install test test-functional test-race clean

release:
	PEARL_VERSION="$(VERSION)" PEARL_COMMIT="$(COMMIT)" PEARL_DATE="$(DATE)" $(CARGO) build --locked --release

build: release
	install -m 755 "$(RELEASE)" pearl

install: build
	mkdir -p "$$(go env GOPATH)/bin"
	install -m 755 pearl "$$(go env GOPATH)/bin/pearl"

test: release
	$(CARGO) test --locked
	go vet ./...
	PEARL_TEST_BINARY="$(RELEASE)" go test ./... -count=1 -timeout 5m

test-functional: release
	PEARL_TEST_BINARY="$(RELEASE)" go test ./tests/functional -count=1 -timeout 5m

test-race: release
	go vet ./...
	PEARL_TEST_BINARY="$(RELEASE)" go test -race ./... -count=1 -timeout 5m

clean:
	$(CARGO) clean
	rm -f pearl
	rm -rf test-results
