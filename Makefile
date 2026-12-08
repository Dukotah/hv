# Convenience targets. CI (.github/workflows/ci.yml) runs the same checks.
GO ?= go
GOLANGCI_LINT ?= golangci-lint
TARGETS := linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64

.PHONY: build test race lint vuln cross fmt check snapshot

build:
	$(GO) build -trimpath ./cmd/hv ./cmd/hv-awake

test:
	$(GO) test ./...

race:
	$(GO) test -race ./...

lint:
	@test -z "$$(gofmt -l cmd internal)" || { gofmt -l cmd internal; echo "run: make fmt"; exit 1; }
	$(GO) vet ./...
	$(GOLANGCI_LINT) run ./...
	GOOS=windows $(GOLANGCI_LINT) run ./...
	GOOS=darwin $(GOLANGCI_LINT) run ./...

vuln:
	$(GO) run golang.org/x/vuln/cmd/govulncheck@latest ./...

# Every target .goreleaser.yaml ships.
cross:
	@for t in $(TARGETS); do \
		echo "build $$t"; \
		CGO_ENABLED=0 GOOS=$${t%/*} GOARCH=$${t#*/} $(GO) build -trimpath -o /dev/null ./cmd/hv || exit 1; \
	done
	CGO_ENABLED=0 GOOS=windows GOARCH=amd64 $(GO) build -trimpath -o /dev/null ./cmd/hv-awake
	CGO_ENABLED=0 GOOS=windows GOARCH=arm64 $(GO) build -trimpath -o /dev/null ./cmd/hv-awake

fmt:
	gofmt -w cmd internal

check: lint test cross

# A full local release into dist/, publishing nothing.
snapshot:
	goreleaser release --snapshot --clean
