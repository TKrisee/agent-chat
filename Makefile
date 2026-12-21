.PHONY: build build-service test

# Import the literal setting once. Do not expand VERSION as a Make expression
# or substitute a tag into the shell recipe.
ifeq ($(origin VERSION),undefined)
export AGENTCHAT_BUILD_VERSION := $(shell git describe --tags --exact-match 2>/dev/null)
export AGENTCHAT_BUILD_VERSION_EXPLICIT := 0
else
export AGENTCHAT_BUILD_VERSION := $(value VERSION)
export AGENTCHAT_BUILD_VERSION_EXPLICIT := 1
endif
unexport VERSION

build: frontend

.PHONY: frontend
frontend:
	npm --prefix web run build

build build-service:
	@set -e; \
	version="$$AGENTCHAT_BUILD_VERSION"; \
	validated=$$(printf '%s\n' "$$version" | LC_ALL=C grep -Ex 'v(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})' || :); \
	if [ "$$version" != "$$validated" ]; then \
		if [ "$$AGENTCHAT_BUILD_VERSION_EXPLICIT" = 1 ]; then \
			printf '%s\n' 'VERSION must be a stable vMAJOR.MINOR.PATCH tag' >&2; exit 1; \
		fi; \
		version=; \
	fi; \
	set -- $(if $(filter build,$@),-tags frontend); \
	if [ -n "$$version" ]; then \
		set -- "$$@" -trimpath -ldflags "-s -w -X github.com/TKrisee/agent-chat/internal/server.Version=$$version"; \
	fi; \
	go build "$$@" -o bin/agentchat ./cmd/agentchat

test:
	go test ./...
	npm --prefix web test
