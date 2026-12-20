VERSION ?= $(or $(shell git describe --tags --exact-match 2>/dev/null | sed 's/^v//'),0.1.0)
LDFLAGS := -s -w -X main.version=$(VERSION)
PKG := ./cmd/theengine
PLATFORMS := darwin/arm64 darwin/amd64 linux/amd64 linux/arm64 windows/amd64 windows/arm64

.PHONY: build test fmt dist clean

build:
	CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o bin/theengine $(PKG)

test:
	go mod verify && go vet ./... && go test -race ./...

fmt:
	gofmt -w .

dist:
	@mkdir -p dist
	@for p in $(PLATFORMS); do \
		os=$${p%/*}; arch=$${p#*/}; ext=; [ $$os = windows ] && ext=.exe; \
		echo "building $$os/$$arch"; \
		GOOS=$$os GOARCH=$$arch CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o dist/theengine-$$os-$$arch$$ext $(PKG) || exit 1; \
	done

clean:
	rm -rf bin dist
