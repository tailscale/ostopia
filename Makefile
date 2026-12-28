# Build ostopia. On macOS, ad-hoc sign the binary with the
# com.apple.security.virtualization entitlement required by the mantsana
# Virtualization.framework backend.

BINARY ?= ostopia
ENTITLEMENTS := vmm/mantsana/entitlements.plist

.PHONY: build macos test check-readme clean

build:
	go build -o $(BINARY) ./cmd/ostopia
ifeq ($(shell uname -s),Darwin)
	codesign --force --entitlements $(ENTITLEMENTS) -s - ./$(BINARY)
endif

macos: build

test:
	go test ./...

check-readme:
	go run ./cmd/ostopia stats --json --check-ghcr --check-readme=README.md

clean:
	rm -f $(BINARY)
