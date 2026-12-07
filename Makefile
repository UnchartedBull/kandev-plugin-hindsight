.DEFAULT_GOAL := check

TOOLING_REF := $(shell cat .kandev-tooling-ref)
KANDEV_TOOLING ?= $(CURDIR)/.work/kandev-$(TOOLING_REF)/apps/backend
STAGE := $(CURDIR)/.work/stage
PACKAGE := $(CURDIR)/dist/kandev-plugin-hindsight-0.1.0.tar.gz

.PHONY: check fmt sdk-check build package tooling

fmt:
	gofmt -w *.go

sdk-check:
	go run github.com/kdlbs/kandev/pluginsdk/cmd/kandev-sdk-check@v0.1.0 --manifest manifest.yaml

check: sdk-check
	@test -z "$$(gofmt -l *.go)" || { echo 'Run make fmt'; exit 1; }
	go vet ./...
	go test -race -count=1 ./...

build: sdk-check
	mkdir -p dist
	go build -o dist/plugin-$$(go env GOOS)-$$(go env GOARCH) .

tooling:
	@test -f "$(KANDEV_TOOLING)/go.mod" || { mkdir -p .work; curl -fsSL "https://codeload.github.com/kdlbs/kandev/tar.gz/$(TOOLING_REF)" -o .work/kandev-tooling.tar.gz && tar -xzf .work/kandev-tooling.tar.gz -C .work; }

package: sdk-check tooling
	mkdir -p "$(STAGE)/server" dist
	cp manifest.yaml "$(STAGE)/manifest.yaml"
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o "$(STAGE)/server/plugin-linux-amd64" .
	CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -o "$(STAGE)/server/plugin-darwin-arm64" .
	cd "$(KANDEV_TOOLING)" && go run ./cmd/plugin-pack -dir "$(STAGE)" -out "$(PACKAGE)"
