# kind-ocp — N OCP-like kind clusters for CI and local development.
#
# Recipes run the real toolchain; none of them mask exit status (no tee without
# pipefail — a bug carried over from the original PoC must not return).
GO ?= go
GOLANGCI_LINT ?= golangci-lint
BIN := bin/kind-ocp
DIST ?= dist
RELEASE_NAMES := kind-ocp-linux-amd64 kind-ocp-linux-arm64 kind-ocp-darwin-amd64 kind-ocp-darwin-arm64

.PHONY: build test lint integration generate regenerate pin-compliance-catalog pin-strimzi-catalog pin-monitoring-catalog check-pins check-prereqs release release-linux release-darwin release-checksums all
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
## the suite runs for hours and includes the Compliance Operator fitness
## proof and the StackRox consumer proof, whose value is in what they
## printed along the way. The timeout covers both proofs' image pulls on
## top of the cluster lifecycle the rest of the suite pays for: the
## consumer proof alone runs two full-profile clusters through the
## stackrox example (Central, Sensor, the master-build image family),
## installs the Compliance Operator with its catalog, operator, scanner,
## and content images, and drives one ocp4-cis scan to results before
## the custom-pool lifecycle's bounded waits.
integration:
	$(GO) test -tags integration -count=1 -v -timeout 180m ./test/integration/...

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

## pin-monitoring-catalog: regenerate the monitoring layer's committed
## catalog manifests (internal/layers/monitoring/catalog/manifests)
## from the pinned operatorhub.io bundle (needs network: the
## registries, and on first use the pinned crane's module download —
## the tool hash-verifies the bundle's manifest against its pin, pulls
## the exact pinned digest, rewrites every floating image reference
## the pin table records to its digest — re-resolving each floating
## tag and refusing one that moved under the pin — and verifies that
## every image the rewritten CSV carries plus the catalog server, the
## Prometheus operand, and the proof exporter's builder is a manifest
## list advertising linux/amd64 and linux/arm64 before writing
## anything; commit the result together with a pin bump)
pin-monitoring-catalog:
	$(GO) run ./tools/pin-monitoring-catalog

## check-pins: weekly advisory staleness report for every pinned external
## input, compared against its upstream source (needs network; check-only —
## never edits anything, and exits 0 on any complete report: drift is a
## staleness signal, not breakage)
check-pins:
	$(GO) run ./tools/check-pins

## check-prereqs: check the README's Prerequisites on this host
## (docker CLI and daemon, buildx; kubectl reported but not
## enforced) and list everything missing in one pass — never part
## of other targets: a missing prerequisite is the user's to fix,
## not a build failure to gate on
check-prereqs:
	tools/check-prereqs.sh

## release: cross-build the release artifacts into dist/ (gitignored):
## kind-ocp-<os>-<arch> for linux/amd64, linux/arm64, darwin/amd64, and
## darwin/arm64, plus SHA256SUMS — the five files a tag's GitHub release
## attaches. The builds always run (the entry points are phony and Go's
## build cache makes a rebuild cheap), so no invocation is ever answered
## from a stale artifact. DIST=<dir> relocates the output (the local
## gate builds into its own scratch directory). Gated by
## tools/release/local-gate.sh. The checksums run through a sub-make so
## they follow both platform builds under make -j.
release: release-linux release-darwin
	$(MAKE) --no-print-directory release-checksums

## release-linux / release-darwin: one platform's pair — the entry
## points for a runner that can only build its own platform (the
## darwin builds need the macOS SDK), as the release workflow does.
## Phony by design: the builds run on every invocation, so a binary an
## earlier build left behind can never ride a later release. The linux
## builds use CGO_ENABLED=0 — the linux ACL path is pure Go, and the
## artifacts come out static ELF, needing no dynamic loader (they run
## on musl). The darwin builds keep cgo ON — the state tree's macOS
## extended-ACL checks fail closed in a CGO_ENABLED=0 darwin build
## (internal/fscheck/acl_darwin_nocgo.go), so plain cross-compilation
## from linux does not suffice. Either darwin arch builds on one
## darwin host through the universal SDK. Each recipe creates and
## quotes DIST itself, so a DIST containing spaces works.
release-linux:
	mkdir -p "$(DIST)"
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) build -o "$(DIST)/kind-ocp-linux-amd64" ./cmd/kind-ocp
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 $(GO) build -o "$(DIST)/kind-ocp-linux-arm64" ./cmd/kind-ocp

release-darwin:
	mkdir -p "$(DIST)"
	CGO_ENABLED=1 GOOS=darwin GOARCH=amd64 $(GO) build -o "$(DIST)/kind-ocp-darwin-amd64" ./cmd/kind-ocp
	CGO_ENABLED=1 GOOS=darwin GOARCH=arm64 $(GO) build -o "$(DIST)/kind-ocp-darwin-arm64" ./cmd/kind-ocp

## release-checksums: write dist/SHA256SUMS over the four release
## artifacts and nothing else — the explicit names, never a glob of
## whatever else dist/ happens to hold. Assembly-only: it invokes no
## build (the release workflow's assembly job regenerates the manifest
## over downloaded artifacts), it fails on a missing artifact rather
## than hashing a partial set, and it refuses a directory at the
## manifest path instead of silently filing the manifest inside it.
## The manifest is assembled under a mktemp-unique name in DIST and
## renamed into place only after the hashing succeeds (the temp name
## is removed on failure), so a failure never trades a valid SHA256SUMS
## for a partial one and never touches an unrelated file. sha256sum
## and shasum -a 256 print the same "<64 hex>  <name>" lines; linux
## ships the first, macOS the second.
release-checksums:
	for a in $(RELEASE_NAMES); do \
	  [ -f "$(DIST)/$$a" ] || { echo "release-checksums: $(DIST)/$$a is missing — build it (make release-linux / release-darwin) or download it first" >&2; exit 1; }; \
	done; \
	[ ! -d "$(DIST)/SHA256SUMS" ] || { echo "release-checksums: $(DIST)/SHA256SUMS is a directory — the manifest must be a file; remove it first" >&2; exit 1; }; \
	cd "$(DIST)" && tmp="$$(mktemp SHA256SUMS.XXXXXX)" && trap 'rm -f "$$tmp"' EXIT && { if command -v sha256sum >/dev/null 2>&1; then sha256sum $(RELEASE_NAMES); else shasum -a 256 $(RELEASE_NAMES); fi; } > "$$tmp" && mv -f "$$tmp" SHA256SUMS
