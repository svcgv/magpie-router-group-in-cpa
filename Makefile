PLUGIN_ID := magpie-router-group
UNAME_S := $(shell uname -s)
ifeq ($(UNAME_S),Darwin)
EXT := dylib
else
EXT := so
endif

.PHONY: build test integration clean
build:
	mkdir -p dist
	CGO_ENABLED=1 go build -trimpath -buildmode=c-shared -o dist/$(PLUGIN_ID).$(EXT) ./cmd/plugin

test:
	go test -race ./...

integration:
	python3 test/integration.py "$(CPA_BINARY)"

clean:
	rm -rf dist
