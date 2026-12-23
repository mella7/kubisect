BIN := kubisect
VERSION ?= $(shell git describe --tags --always 2>/dev/null || echo dev)
LDFLAGS := -s -w -X github.com/mella7/kubisect/internal/cli.Version=$(VERSION)

.PHONY: build test lint golden e2e install

build:
	go build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN) ./cmd/kubisect

test:
	go test -race ./...

lint:
	golangci-lint run

# Rewrite the expected reports after changing how they look.
golden:
	go test ./internal/report -update

# Solve all examples in a real kind cluster. Needs Docker or Podman, and about 15 minutes.
e2e:
	go test -tags e2e -count=1 -p 1 -timeout 60m -v ./internal/sandbox ./test/e2e

install:
	go install -trimpath -ldflags "$(LDFLAGS)" ./cmd/kubisect
