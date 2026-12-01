# kind-ocp — N OCP-like kind clusters for CI and local development.
#
# Recipes run the real toolchain; none of them mask exit status (no tee without
# pipefail — a bug carried over from the original PoC must not return).
GO ?= go
GOLANGCI_LINT ?= golangci-lint
BIN := bin/kind-ocp
VERSION ?=
RELEASE_LDFLAGS := $(if $(VERSION),-ldflags "-X github.com/guzalv/kind-ocp/internal/version.Version=$(VERSION)",)
RELEASE_ARTIFACTS := dist/kind-ocp-linux-amd64 dist/kind-ocp-linux-arm64 dist/kind-ocp-darwin-amd64 dist/kind-ocp-darwin-arm64

.PHONY: build test lint integration generate regenerate pin-compliance-catalog pin-strimzi-catalog check-pins release release-linux release-darwin release-checksums all
all: build test lint

## build: compile the kind-ocp binary to $(BIN)
build:
	$(GO) build -o $(BIN) ./cmd/kind-ocp

## test: unit tests (no Docker required)
test:
	$(GO) test ./...

## lint: golangci-lint with the committed config
lint:
	$(GOLANGCI_LINT) run

## integration: Docker-gated integration tests (build tag "integration").
## -count=1 keeps the run real: the suite's outcome depends on Docker and
## cluster state outside the go test cache's key, so a cached "ok" is not
## evidence of a passing environment. -v keeps per-test progress visible:
## the suite runs tens of minutes and includes the Compliance Operator
## fitness proof, whose value is in what it printed along the way. The
## timeout covers the CO proof's image pulls (the CO catalog, operator,
## scanner, and content images, per cluster) on top of the cluster
## lifecycle the rest of the suite pays for.
integration:
	$(GO) test -tags integration -count=1 -v -timeout 60m ./test/integration/...

## generate: regenerate build-time generated files (the openshift/api pin
## the openshift-api-crds layer fetches; needs network for the commit lookup)
generate:
	$(GO) generate ./...

## regenerate: refresh the platform-objects layer's upstream-derived asset
## content (sccs.yaml, and two fields in objects.yaml) from the pinned
## upstream commits, and record the fetched bytes as the offline test
## fixtures (needs network; commit the result together with a pin bump)
regenerate:
	$(GO) run ./tools/regenerate

## pin-compliance-catalog: regenerate the CO fitness proof's committed
## catalog manifests (internal/verify/compliance/catalog/manifests)
## from the pinned bundle and image digests (needs network: the
## registries, and on first use the pinned crane's module download —
## the tool requests digests only, hashes every manifest it reads
## against its pin, pulls each platform's image by the concrete child
## digest the verified index names into a digest-verified local
## archive before unpacking it, and verifies that every pinned index
## advertises linux/amd64 and linux/arm64 entries — only the bundle's
## child manifests and layers are pulled — before writing anything;
## commit the result together with a pin bump)
pin-compliance-catalog:
	$(GO) run ./tools/pin-compliance-catalog

## pin-strimzi-catalog: regenerate the Strimzi example's committed
## catalog manifests (examples/strimzi/catalog/manifests) from the
## pinned OperatorHub community-operators bundle (needs network: the
## registries, and on first use the pinned crane's module download —
## the tool hash-verifies the bundle's manifest against its pin, pulls
## the exact pinned digest, and verifies that every image the bundle's
## CSV carries plus the example's catalog server image is a manifest
## list advertising linux/amd64 and linux/arm64 before writing
## anything; commit the result together with a pin bump)
pin-strimzi-catalog:
	$(GO) run ./tools/pin-strimzi-catalog

## check-pins: weekly advisory staleness report for every pinned external
## input, compared against its upstream source (needs network; check-only —
## never edits anything, and exits 0 on any complete report: drift is a
## staleness signal, not breakage)
check-pins:
	$(GO) run ./tools/check-pins

## release: cross-build the release artifacts into dist/ (gitignored):
## kind-ocp-<os>-<arch> for linux/amd64, linux/arm64, darwin/amd64, and
## darwin/arm64, plus SHA256SUMS — the five files a tag's GitHub release
## attaches. VERSION is the release tag stamped into the binaries; unset
## leaves them unstamped and kind-ocp version falls back to the Go build
## info. The artifacts are file targets: a tree that already holds them
## (downloaded, or built at another VERSION) is NOT rebuilt, so stamp a
## different VERSION only from a clean dist/ — the local gate empties it
## first. Gated by tools/release/local-gate.sh.
release: dist/SHA256SUMS

## release-linux / release-darwin: one platform's pair — the entry
## points for a runner that can only build its own platform (the darwin
## builds need the macOS SDK), as the release workflow does.
release-linux: dist/kind-ocp-linux-amd64 dist/kind-ocp-linux-arm64

release-darwin: dist/kind-ocp-darwin-amd64 dist/kind-ocp-darwin-arm64

## dist/ is created on demand; order-only so its timestamp never drives
## the build.
dist:
	mkdir -p dist

## The linux builds: CGO_ENABLED=0 — the linux ACL path is pure Go, so
## the artifacts come out static ELF and cross-build from any host.
dist/kind-ocp-linux-amd64: | dist
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) build $(RELEASE_LDFLAGS) -o $@ ./cmd/kind-ocp

dist/kind-ocp-linux-arm64: | dist
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 $(GO) build $(RELEASE_LDFLAGS) -o $@ ./cmd/kind-ocp

## The darwin builds: cgo stays ON — the state tree's macOS
## extended-ACL checks fail closed in a CGO_ENABLED=0 darwin build
## (internal/fscheck/acl_darwin_nocgo.go), so plain cross-compilation
## from linux does not suffice. Both arches build on one darwin host:
## the universal SDK lets each host compile the other darwin arch.
dist/kind-ocp-darwin-amd64: | dist
	CGO_ENABLED=1 GOOS=darwin GOARCH=amd64 $(GO) build $(RELEASE_LDFLAGS) -o $@ ./cmd/kind-ocp

dist/kind-ocp-darwin-arm64: | dist
	CGO_ENABLED=1 GOOS=darwin GOARCH=arm64 $(GO) build $(RELEASE_LDFLAGS) -o $@ ./cmd/kind-ocp

## release-checksums: (re)write dist/SHA256SUMS. The rule depends on
## the artifact files, never on a build recipe: a job holding
## pre-built artifacts in dist/ (the release workflow's assembly job
## downloads them) regenerates the checksums without building
## anything, and under make -j the checksums wait for the builds.
## sha256sum and shasum -a 256 print the same "<64 hex>  <name>"
## lines; linux ships the first, macOS the second.
release-checksums: dist/SHA256SUMS

dist/SHA256SUMS: $(RELEASE_ARTIFACTS)
	cd dist && if command -v sha256sum >/dev/null 2>&1; then sha256sum kind-ocp-* > SHA256SUMS; else shasum -a 256 kind-ocp-* > SHA256SUMS; fi
