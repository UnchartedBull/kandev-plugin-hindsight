.PHONY: build fmt check-format vet test sdk-check check check-tooling package package-file version clean

.DEFAULT_GOAL := build

BIN := bin/kandev-plugin-hindsight
# YAML allows the version bare, single- or double-quoted; the test target checks all three.
VERSION_OF = sed -nE "s/^version:[[:space:]]*['\"]?([^'\"[:space:]]+)['\"]?[[:space:]]*$$/\1/p"
VERSION := $(shell $(VERSION_OF) manifest.yaml)
STAGE := .build/stage
PKG_OUT := kandev-plugin-hindsight-$(VERSION).tar.gz
# Backend-owned plugin-pack requires an explicit root checkout, not an SDK replacement.
KANDEV_TOOLING ?=
PLUGIN_ROOT := $(CURDIR)

build: sdk-check
	mkdir -p bin
	go build -o $(BIN) ./server/...

fmt:
	gofmt -w ./server

check-format:
	@unformatted="$$(gofmt -l ./server)" && test -z "$$unformatted" || { echo 'gofmt needed:'; printf '%s\n' "$$unformatted"; exit 1; }

vet:
	go vet ./server/...

test:
	go test -race -count=1 ./server/...
	node --test ui/bundle.test.js
	@for v in 1.2.3 '"1.2.3"' "'1.2.3'" '"1.2.3"  '; do test "$$(printf 'version: %s\n' "$$v" | $(VERSION_OF))" = 1.2.3 || { echo "manifest version $$v parsed wrong" >&2; exit 1; }; done

sdk-check:
	go run github.com/kdlbs/kandev/pluginsdk/cmd/kandev-sdk-check@v0.1.0 --manifest manifest.yaml

check: check-format vet test sdk-check

check-tooling:
	@test -n "$(KANDEV_TOOLING)" || { echo 'Set KANDEV_TOOLING to the root checkout pinned in .kandev-tooling-ref' >&2; exit 1; }
	@prefix="$$(git -C "$(KANDEV_TOOLING)" rev-parse --show-prefix)" && test -z "$$prefix" || { echo 'KANDEV_TOOLING must be a Git checkout root' >&2; exit 1; }
	@test "$$(git -C "$(KANDEV_TOOLING)" rev-parse HEAD)" = "$$(cat .kandev-tooling-ref)" || { echo 'KANDEV_TOOLING must match .kandev-tooling-ref' >&2; exit 1; }
	@status="$$(git -C "$(KANDEV_TOOLING)" status --porcelain --untracked-files=all)" && test -z "$$status" || { echo 'KANDEV_TOOLING must be clean (no staged, unstaged, or untracked source changes)' >&2; exit 1; }
	@test -d "$(KANDEV_TOOLING)/apps/backend/cmd/plugin-pack" && test -d "$(KANDEV_TOOLING)/pluginsdk" || { echo 'KANDEV_TOOLING must contain apps/backend/cmd/plugin-pack and root pluginsdk' >&2; exit 1; }

# Kandev's own verifier: the archive, checksum and manifest checks an install runs, plus every declared executable.
package: sdk-check check-tooling
	rm -rf $(STAGE)
	mkdir -p $(STAGE)/server $(STAGE)/ui
	cp manifest.yaml README.md $(STAGE)/
	cp ui/bundle.js $(STAGE)/ui/
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o $(STAGE)/server/plugin-linux-amd64 ./server/...
	CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -o $(STAGE)/server/plugin-darwin-arm64 ./server/...
	cd "$(KANDEV_TOOLING)/apps/backend" && GOWORK=off go run ./cmd/plugin-pack -dir "$(PLUGIN_ROOT)/$(STAGE)" -out "$(PLUGIN_ROOT)/$(PKG_OUT)"
	rm -rf $(STAGE)
	cd "$(KANDEV_TOOLING)/apps/backend" && GOWORK=off go run ./cmd/plugin-package-verify -archive "$(PLUGIN_ROOT)/$(PKG_OUT)" -expected-id kandev-plugin-hindsight -expected-version "$(VERSION)"
	@echo 'Wrote $(PKG_OUT)'

package-file:
	@printf '%s\n' '$(PKG_OUT)'

version:
	@printf '%s\n' '$(VERSION)'

clean:
	rm -rf bin $(STAGE) kandev-plugin-hindsight-*.tar.gz
