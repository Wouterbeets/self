.PHONY: test demo build lint

build:
	go build -o self .

test:
	go test ./...

demo:
	./demo.sh

# The same gate CI runs. .golangci.yml says what it holds the code to. Keep
# GOTOOLCHAIN=local so go run builds the linter with the local Go (which matches
# or exceeds go.mod) instead of downgrading to golangci-lint's own go.mod.
lint:
	GOTOOLCHAIN=local go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0 run ./...
