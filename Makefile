.PHONY: test demo build lint

build:
	go build -o self .

test:
	go test ./...

demo:
	./demo.sh

# The same gate CI runs. .golangci.yml says what it holds the code to. The
# linter must be built with the Go this module names, or it refuses the code.
GO_VERSION := $(shell go list -m -f '{{.GoVersion}}')

lint:
	GOTOOLCHAIN=go$(GO_VERSION) go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0 run ./...
