VERSION := $(shell git describe --tags --always --dirty)
LDFLAGS := -ldflags "-X main.version=$(VERSION)"

.PHONY: build install test
build:
	go build $(LDFLAGS) -o demurrage .
install:
	go install $(LDFLAGS) .
test:
	go test ./...
