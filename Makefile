.PHONY: build debug build-service test frontend

VERSION ?= $(shell git describe --tags --exact-match 2>/dev/null)
export VERSION

# debug is build with a log of what the app does, see ARCHITECTURE.md.
build: TAGS := -tags frontend
debug: TAGS := -tags frontend,debug
debug: MODE := debug
build debug: frontend

frontend:
	npm --prefix web run build -- --mode $(or $(MODE),production)

build debug build-service:
	go build $(TAGS) -trimpath -ldflags "-s -w -X github.com/TKrisee/slop-machine/internal/server.Version=$$VERSION" -o bin/slop-machine ./cmd/slop-machine

test:
	go test ./...
	go test -tags debug ./internal/debug ./internal/runner
	npm --prefix web test
