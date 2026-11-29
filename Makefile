VERSION := $(shell git describe --tags --always --dirty)
LDFLAGS := -ldflags "-X main.version=$(VERSION)"

# The same pinned versions CI runs.
STATICCHECK := honnef.co/go/tools/cmd/staticcheck@v0.7.0
GOVULNCHECK := golang.org/x/vuln/cmd/govulncheck@v1.10.0

.PHONY: build install test vet lint check clean
build:
	go build $(LDFLAGS) -o demurrage .
install:
	go install $(LDFLAGS) .
test:
	go test -race ./...
vet:
	@out=$$(gofmt -l .); if [ -n "$$out" ]; then echo "gofmt drift in:"; echo "$$out"; exit 1; fi
	go vet ./...
lint: vet
	go run $(STATICCHECK) ./...
	go run $(GOVULNCHECK) ./...
check: lint test
clean:
	go clean
	$(RM) demurrage
