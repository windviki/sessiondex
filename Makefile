export CGO_ENABLED := 1
export GOFLAGS := -tags=sqlite_fts5

VERSION ?= 1.0.0-dev
BIN_DIR ?= bin
BINARY ?= $(BIN_DIR)/sessiondex
LDFLAGS := -s -w -X github.com/windviki/sessiondex/internal/model.Version=$(VERSION)

.PHONY: build test test-race vet clean

build:
	@mkdir -p $(BIN_DIR)
	go build -ldflags "$(LDFLAGS)" -o $(BINARY) ./cmd/sessiondex

test:
	go test -v ./...

test-race:
	go test -v -race ./...

vet:
	go vet ./...

clean:
	rm -rf $(BIN_DIR)
