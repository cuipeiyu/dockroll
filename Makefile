VERSION ?= dev
LDFLAGS := -s -w -X main.version=$(VERSION)
TARGETS := linux/amd64 linux/arm64 darwin/amd64 darwin/arm64
BINARIES := dockroll dockroll-agent

.PHONY: build release test clean

dist:
	@mkdir -p dist

build: dist
	@for b in $(BINARIES); do \
		CGO_ENABLED=0 go build -trimpath -buildvcs=false -tags netgo,osusergo \
			-ldflags "$(LDFLAGS)" -o dist/$$b ./cmd/$$b || exit 1; \
	done

release: dist
	@for t in $(TARGETS); do \
		os=$${t%/*}; arch=$${t#*/}; \
		for b in $(BINARIES); do \
			echo "building dist/$$b-$$os-$$arch"; \
			CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath -buildvcs=false -tags netgo,osusergo \
				-ldflags "$(LDFLAGS)" -o dist/$$b-$$os-$$arch ./cmd/$$b || exit 1; \
		done; \
	done
	@cd dist && rm -f SHA256SUMS && (command -v sha256sum >/dev/null 2>&1 && sha256sum dockroll-* dockroll-agent-* > SHA256SUMS || shasum -a 256 dockroll-* dockroll-agent-* > SHA256SUMS)

test:
	go test ./...

clean:
	rm -rf dist
