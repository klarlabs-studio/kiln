# Kiln — developer tasks.
GO      ?= go
BINDIR  ?= bin
DISTDIR ?= dist
MODULE   = go.klarlabs.de/kiln
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
DATE    ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS ?= -X '$(MODULE)/internal/version.Version=$(VERSION)' -X '$(MODULE)/internal/version.Commit=$(COMMIT)' -X '$(MODULE)/internal/version.Date=$(DATE)'

IMAGE ?= ghcr.io/klarlabs-studio/kiln

.PHONY: all build install test race cover vet fmt fmt-check lint tidy dist dist-check examples-check docker release-check clean

all: fmt-check vet test build

build:
	$(GO) build -ldflags "$(LDFLAGS)" -o $(BINDIR)/kiln  ./cmd/kiln
	$(GO) build -ldflags "$(LDFLAGS)" -o $(BINDIR)/kilnd ./cmd/kilnd

install:
	$(GO) install -ldflags "$(LDFLAGS)" ./cmd/kiln ./cmd/kilnd

test:
	$(GO) test ./...

race:
	$(GO) test -race ./...

cover:
	$(GO) test -coverprofile=coverage.out ./...
	$(GO) tool cover -func=coverage.out | tail -1

vet:
	$(GO) vet ./...

fmt:
	@git ls-files '*.go' | while IFS= read -r f; do [ ! -f "$$f" ] || printf '%s\0' "$$f"; done | xargs -0 gofmt -w

fmt-check:
	@out=$$(git ls-files '*.go' | while IFS= read -r f; do [ ! -f "$$f" ] || printf '%s\0' "$$f"; done | xargs -0 gofmt -l); \
	if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi

lint:
	golangci-lint run

tidy:
	$(GO) mod tidy
	@git diff --exit-code go.mod go.sum

# The checks below boot kiln, and boot reads every tool guard record (#167).
# A directory of the build's own keeps a developer's live box records from
# deciding whether a config parses; make clean removes it with the build.
CHECK_TOOLGUARD = KILN_TOOLGUARD_DIR="$(CURDIR)/$(BINDIR)/check-toolguard"

# examples-check keeps the shipped examples honest: a pipeline in the README
# that no longer parses is worse than no example at all, and so is a
# verification policy, which is the file a consumer copies. Two kinds of file,
# two validators, the same split as CI's Examples job.
examples-check: build
	@set -e; export $(CHECK_TOOLGUARD); \
	for f in examples/*policy*.yaml; do \
		echo "checking $$f (policy)"; \
		./$(BINDIR)/kiln doctor --policy "$$f" >/dev/null || exit 1; \
	done; \
	for f in examples/pipeline*.yaml .kiln.yaml; do \
		echo "checking $$f (pipeline)"; \
		./$(BINDIR)/kiln doctor --config-only --pipeline "$$f" >/dev/null || exit 1; \
	done

# Release archives come from goreleaser, not from a hand-rolled loop here.
# Two implementations of the same tarball would drift, and only one of them
# signs the checksum manifest.
dist:
	goreleaser release --clean --snapshot

dist-check:
	goreleaser check
	$(GO) build -o $(BINDIR)/kiln ./cmd/kiln
	$(CHECK_TOOLGUARD) ./$(BINDIR)/kiln doctor --config-only

docker:
	docker build -t $(IMAGE):$(VERSION) -t $(IMAGE):latest .

release-check: examples-check dist-check all

clean:
	rm -rf $(BINDIR) $(DISTDIR) coverage.out
