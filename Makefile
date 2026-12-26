.PHONY: build debug app tarball build-service test frontend

VERSION ?= $(shell git describe --tags --exact-match 2>/dev/null)
export VERSION

# On macOS the program would otherwise need the build computer's version.
# packaging/macos/Info.plist names the same one.
ifeq ($(shell uname),Darwin)
export CGO_CFLAGS := -O2 -g -mmacosx-version-min=13.0
export CGO_LDFLAGS := -O2 -g -mmacosx-version-min=13.0
endif

# debug is build with a log of what the app does, see ARCHITECTURE.md.
build: TAGS := -tags frontend
debug: TAGS := -tags frontend,debug
debug: MODE := debug
build debug: frontend

frontend:
	npm --prefix web run build -- --mode $(or $(MODE),production)

build debug build-service:
	go build $(TAGS) -trimpath -ldflags "-s -w -X github.com/TKrisee/slop-machine/internal/server.Version=$$VERSION" -o bin/slop-machine ./cmd/slop-machine

# app packs the last build as a Mac app. SIGN names a signing identity.
APP := bin/Slop Machine.app
app:
	rm -rf "$(APP)"
	mkdir -p "$(APP)/Contents/MacOS" "$(APP)/Contents/Resources"
	cp bin/slop-machine packaging/macos/open "$(APP)/Contents/MacOS/"
	cp packaging/macos/icon.icns "$(APP)/Contents/Resources/"
	cp packaging/macos/Info.plist "$(APP)/Contents/"
	plutil -replace CFBundleShortVersionString -string "$(or $(VERSION:v%=%),0)" "$(APP)/Contents/Info.plist"
	codesign --force --options runtime --sign "$(or $(SIGN),-)" "$(APP)/Contents/MacOS/slop-machine"
	codesign --force --options runtime --sign "$(or $(SIGN),-)" "$(APP)"

# tarball packs the last build as the download for Linux.
tarball:
	tar -czf "bin/slop-machine-$(or $(VERSION),development)-linux-$(shell go env GOARCH).tar.gz" --transform 's|.*/||;s|^|slop-machine/|' --owner=0 --group=0 \
		bin/slop-machine packaging/linux/open web/src/logo.svg THIRD_PARTY_NOTICES.md

test:
	go test ./...
	go test -tags debug ./internal/debug ./internal/runner
	npm --prefix web test
