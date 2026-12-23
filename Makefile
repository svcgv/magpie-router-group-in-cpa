PLUGIN_ID := magpie-router-group
UNAME_S := $(shell uname -s)
ifeq ($(UNAME_S),Darwin)
EXT := dylib
else
EXT := so
endif

# Default release package target: linux amd64.
# Override with e.g. PKG_GOOS=linux PKG_GOARCH=arm64 make package.
PKG_GOOS ?= linux
PKG_GOARCH ?= amd64

.PHONY: build test integration package package-linux-amd64 clean
build:
	mkdir -p dist
	CGO_ENABLED=1 go build -trimpath -buildmode=c-shared -o dist/$(PLUGIN_ID).$(EXT) ./cmd/plugin

test:
	go test -race ./...

integration:
	python3 test/integration.py "$(CPA_BINARY)"

package:
	bash scripts/package.sh "$(PKG_GOOS)" "$(PKG_GOARCH)"

package-linux-amd64:
	bash scripts/package.sh linux amd64

clean:
	rm -rf dist
