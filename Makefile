VERSION ?= $(or $(shell git describe --tags --exact-match 2>/dev/null | sed 's/^v//'),0.2.0)
LDFLAGS := -s -w -X main.version=$(VERSION)
PKG := ./cmd/theengine
PLATFORMS := darwin/arm64 darwin/amd64 linux/amd64 linux/arm64 windows/amd64 windows/arm64

.PHONY: build test eval eval-live fmt dist clean

build:
	CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o bin/theengine $(PKG)

test:
	go mod verify && go vet ./... && go test -race ./...

eval:
	go test -count=1 -run '^TestCodingEvaluation$$' -v ./internal/app

eval-live:
	go test -count=1 -run '^TestCodingEvaluation$$' -v ./internal/app -args -live-eval

fmt:
	gofmt -w cmd internal

dist:
	@mkdir -p dist
	@set -e; for p in $(PLATFORMS); do \
		os=$${p%/*}; arch=$${p#*/}; ext=; [ $$os = windows ] && ext=.exe; \
		echo "building $$os/$$arch"; \
		GOOS=$$os GOARCH=$$arch CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o dist/theengine-$$os-$$arch$$ext $(PKG) || exit 1; \
	done

clean:
	rm -f bin/theengine $(foreach p,$(PLATFORMS),dist/theengine-$(subst /,-,$(p))$(if $(filter windows/%,$(p)),.exe))
