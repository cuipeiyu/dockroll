VERSION ?= dev
LDFLAGS := -s -w -X main.version=$(VERSION)
TARGETS := linux/amd64 linux/arm64 darwin/amd64 darwin/arm64

.PHONY: build release test clean

dist:
	@mkdir -p dist

build: dist
	CGO_ENABLED=0 go build -trimpath -buildvcs=false -tags netgo,osusergo -ldflags "$(LDFLAGS)" -o dist/dockworker .

release: dist
	@for t in $(TARGETS); do \
		os=$${t%/*}; arch=$${t#*/}; \
		echo "building dist/dockworker-$$os-$$arch"; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath -buildvcs=false -tags netgo,osusergo \
			-ldflags "$(LDFLAGS)" -o dist/dockworker-$$os-$$arch . || exit 1; \
	done
	@cd dist && (command -v sha256sum >/dev/null 2>&1 && sha256sum dockworker-* > SHA256SUMS || shasum -a 256 dockworker-* > SHA256SUMS)

test:
	go test ./...

clean:
	rm -rf dist
