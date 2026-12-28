VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
DATE    ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)

.PHONY: build test lint docker clean demo-exec

build:
	CGO_ENABLED=0 go build -ldflags="-w -s -X main.version=$(VERSION) -X main.commit=$(COMMIT) -X main.date=$(DATE)" -o burn ./cmd/burn

test:
	go test -race -coverprofile=coverage.out ./...

lint:
	golangci-lint run

# Walk the operator execution lifecycle end to end against an in-memory Git
# host and a fake cluster. Nothing here reaches a network or a credential.
demo-exec:
	go test -count=1 -race -v -run 'TestLifecycleEndToEndOffline|TestWithdrawalEndToEndOffline' ./internal/operator/

docker:
	docker build -t burn:$(VERSION) .

clean:
	rm -f burn coverage.out
