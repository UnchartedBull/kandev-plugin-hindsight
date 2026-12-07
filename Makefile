.PHONY: build run fmt check-format vet test sdk-check check check-tooling package package-host verify-package package-file clean

.DEFAULT_GOAL := build

BIN := bin/kandev-plugin-hindsight
VERSION := 0.2.0
STAGE := .build/stage
PKG_OUT := kandev-plugin-hindsight-$(VERSION).tar.gz
# Backend-owned plugin-pack requires an explicit root checkout, not an SDK replacement.
KANDEV_TOOLING ?=
PLUGIN_ROOT := $(CURDIR)

build: sdk-check
	mkdir -p bin
	go build -o $(BIN) ./server/...

run: build
	./$(BIN)

fmt:
	gofmt -w ./server

check-format:
	@unformatted="$$(gofmt -l ./server)" && test -z "$$unformatted" || { echo 'gofmt needed:'; printf '%s\n' "$$unformatted"; exit 1; }

vet:
	go vet ./server/...

test:
	go test -race -count=1 ./server/...
	node --test ui/bundle.test.js
	sh scripts/test-verify-package.sh
	sh scripts/test-verify-release-version.sh
	sh scripts/test-check-tooling.sh

sdk-check:
	go run github.com/kdlbs/kandev/pluginsdk/cmd/kandev-sdk-check@v0.1.0 --manifest manifest.yaml

check: check-format vet test sdk-check

check-tooling:
	@test -n "$(KANDEV_TOOLING)" || { echo 'Set KANDEV_TOOLING to the root checkout pinned in .kandev-tooling-ref' >&2; exit 1; }
	@prefix="$$(git -C "$(KANDEV_TOOLING)" rev-parse --show-prefix)" && test -z "$$prefix" || { echo 'KANDEV_TOOLING must be a Git checkout root' >&2; exit 1; }
	@test "$$(git -C "$(KANDEV_TOOLING)" rev-parse HEAD)" = "$$(cat .kandev-tooling-ref)" || { echo 'KANDEV_TOOLING must match .kandev-tooling-ref' >&2; exit 1; }
	@status="$$(git -C "$(KANDEV_TOOLING)" status --porcelain --untracked-files=all)" && test -z "$$status" || { echo 'KANDEV_TOOLING must be clean (no staged, unstaged, or untracked source changes)' >&2; exit 1; }
	@test -d "$(KANDEV_TOOLING)/apps/backend/cmd/plugin-pack" && test -d "$(KANDEV_TOOLING)/pluginsdk" || { echo 'KANDEV_TOOLING must contain apps/backend/cmd/plugin-pack and root pluginsdk' >&2; exit 1; }

package: sdk-check check-tooling
	rm -rf $(STAGE)
	mkdir -p $(STAGE)/server $(STAGE)/ui
	cp manifest.yaml README.md $(STAGE)/
	cp ui/bundle.js $(STAGE)/ui/
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o $(STAGE)/server/plugin-linux-amd64 ./server/...
	CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -o $(STAGE)/server/plugin-darwin-arm64 ./server/...
	cd "$(KANDEV_TOOLING)/apps/backend" && GOWORK=off go run ./cmd/plugin-pack -dir "$(PLUGIN_ROOT)/$(STAGE)" -out "$(PLUGIN_ROOT)/$(PKG_OUT)"
	rm -rf $(STAGE)
	sh scripts/verify-package.sh "$(PKG_OUT)" full
	@echo 'Wrote $(PKG_OUT)'

package-host: sdk-check check-tooling
	rm -rf $(STAGE)
	mkdir -p $(STAGE)/server $(STAGE)/ui
	cp manifest.yaml README.md $(STAGE)/
	cp ui/bundle.js $(STAGE)/ui/
	set -eu; host_platform="$$(go env GOOS)-$$(go env GOARCH)"; \
		case "$$host_platform" in linux-amd64|darwin-arm64) ;; *) echo "Unsupported host platform: $$host_platform" >&2; exit 1 ;; esac; \
		CGO_ENABLED=0 go build -o "$(STAGE)/server/plugin-$$host_platform" ./server/...; \
		(cd "$(KANDEV_TOOLING)/apps/backend" && GOWORK=off go run ./cmd/plugin-pack -dir "$(PLUGIN_ROOT)/$(STAGE)" -out "$(PLUGIN_ROOT)/$(PKG_OUT)" -platform-only); \
		rm -rf $(STAGE); \
		sh scripts/verify-package.sh "$(PKG_OUT)" host "$$host_platform"
	@echo 'Wrote $(PKG_OUT)'

verify-package: package

package-file:
	@printf '%s\n' '$(PKG_OUT)'

clean:
	rm -rf bin $(STAGE) kandev-plugin-hindsight-*.tar.gz
