VERSION := $(shell git describe --tags --always --dirty)
LDFLAGS := -ldflags "-X main.version=$(VERSION)"

# The same pinned versions CI runs.
STATICCHECK := honnef.co/go/tools/cmd/staticcheck@v0.7.0
GOVULNCHECK := golang.org/x/vuln/cmd/govulncheck@v1.10.0

.PHONY: build install install-lite test vet lint check clean
build:
	go build $(LDFLAGS) -o demurrage .
install:
	go install $(LDFLAGS) .
# demurrage without the telemetry and MCP libraries, so each wrapped hook starts faster, and the full
# build beside it as demurrage-full for `export` and `mcp`.
BIN := $(or $(shell go env GOBIN),$(shell go env GOPATH)/bin)
install-lite:
	go build $(LDFLAGS) -o $(BIN)/demurrage-full.new .
	go build -tags lite $(LDFLAGS) -o $(BIN)/demurrage.new .
	mv $(BIN)/demurrage-full.new $(BIN)/demurrage-full
	mv $(BIN)/demurrage.new $(BIN)/demurrage
test:
	go test -race ./...
vet:
	@out=$$(gofmt -l .); if [ -n "$$out" ]; then echo "gofmt drift in:"; echo "$$out"; exit 1; fi
	go vet ./...
	go build -tags lite -o /dev/null .
lint: vet
	go run $(STATICCHECK) ./...
	go run $(GOVULNCHECK) ./...
check: lint test
clean:
	go clean
	$(RM) demurrage
