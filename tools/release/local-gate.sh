#!/usr/bin/env bash
# local-gate.sh — gates the release artifacts on a macOS + Docker
# Desktop machine: builds them through the Makefile's own release
# targets (the single source of the build commands) into a private
# scratch DIST — never the checkout's dist/, which the gate has no
# business clearing — and proves every artifact is what it claims to
# be and runs on its platform. NOT part of CI: the release workflow
# staged beside this gate is the operative tag-push path (MOVE.md
# there records its authorized move). This host can prove all of it:
# it builds every target (darwin natively with cgo, amd64 through the
# universal SDK; linux with CGO_ENABLED=0) and runs every artifact.
#
# What the gate asserts, per artifact: file(1) names the container
# format (static ELF linux, Mach-O darwin); go version -m records the
# CGO_ENABLED the build contract requires (0 linux, 1 darwin — a
# static ELF proves no dynamic loader, not the setting behind it);
# --help exits 0 with the usage banner; the linux pair also runs in
# alpine:3.20 containers of its own architecture with no Docker
# socket mounted, where a kubeconfig probe must refuse with "kind-ocp
# requires Docker"; the darwin pair also walks the state tree
# read-only against a gate-unique prefix and a fresh state root,
# ending in "no state record and no live cluster" — the macOS
# extended-ACL checks on that walk exist only in a cgo build, so it
# is the cgo proof, and the negative control (a deliberately
# CGO_ENABLED=0 darwin build must refuse the same walk with the cgo
# error) proves the discriminator bites, so no positive smoke may
# print that refusal. SHA256SUMS is exactly four "<64 hex>  <name>"
# lines over the artifact set and verifies, and the checksum target's
# own failure contract (assembly-only, unique temp name, directory
# and missing-artifact refusals) is asserted against colliding
# scratch trees.
#
# Discipline: the gate never creates or deletes clusters. Every probe
# uses a gate-unique prefix and a fresh state root under a scratch
# directory; the default prefix (whose clusters may be live for other
# work on a shared daemon) is never referenced. The gate checks at the
# end that neither containers under its prefix nor entries under its
# state root were left behind.
#
# Usage: tools/release/local-gate.sh (no arguments). Requires: go,
# make, docker with the daemon up, file, arch with Rosetta (the
# darwin/amd64 smoke runs under it), and the alpine:3.20 image (pulled
# on demand).
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
cd "$REPO_ROOT"

die() { echo "FAIL: $*" >&2; exit 1; }
pass() { echo "PASS: $*"; }

# Unique per invocation: two gates running in the same second on the
# same daemon must never share a scope. Lowercase alphanumeric, well
# under the prefix length limit.
GATE_PREFIX="relsmoke$(date +%s)$$"
SCRATCH="$(mktemp -d "${TMPDIR:-/tmp}/kind-ocp-release-gate.XXXXXX")"
STATE_ROOT="$SCRATCH/state-root"
# The gate's build output: private and empty by construction (mktemp),
# so the gate judges exactly what the release target produces and never
# reads — or removes — anything a previous build or download left in
# the checkout's dist/.
GATE_DIST="$SCRATCH/dist"

cleanup() { rm -rf "$SCRATCH"; }
trap cleanup EXIT

preflight() {
  echo "=== preflight: the tools the gate needs"
  [ "$(uname -s)" = Darwin ] \
    || die "the release gate runs on macOS: it builds the darwin artifacts with cgo and smokes them natively"
  command -v go >/dev/null 2>&1 || die "go not found"
  command -v make >/dev/null 2>&1 || die "make not found"
  command -v docker >/dev/null 2>&1 || die "docker not found"
  command -v file >/dev/null 2>&1 || die "file(1) not found"
  command -v arch >/dev/null 2>&1 || die "arch(1) not found (the darwin/amd64 smoke runs under it)"
  arch -x86_64 /usr/bin/true 2>/dev/null \
    || die "arch -x86_64 does not run — the darwin/amd64 smoke needs Rosetta"
  # The darwin state-walk smoke constructs the real client, which
  # probes Docker before it walks anything; without a daemon both a
  # cgo and a nocgo build refuse identically and the discriminator
  # is lost.
  docker version >/dev/null 2>&1 \
    || die "no Docker daemon (the darwin state-walk smoke needs the client to construct)"
  docker image inspect alpine:3.20 >/dev/null 2>&1 || docker pull alpine:3.20 \
    || die "alpine:3.20 is unavailable"
  pass "macOS host; go, make, docker (daemon up), file, arch + Rosetta, alpine:3.20"
}

# assert_file_format ARTIFACT SUBSTR... — file(1) describes the
# artifact, and every SUBSTR appears in that description.
assert_file_format() {
  local artifact="$1" sub desc
  shift
  desc="$(file -b "$GATE_DIST/kind-ocp-$artifact")"
  for sub in "$@"; do
    case "$desc" in
      *"$sub"*) ;;
      *) die "kind-ocp-$artifact: file(1) says \"$desc\"; want it to contain \"$sub\"" ;;
    esac
  done
}

# assert_cgo ARTIFACT WANT — the artifact's embedded build settings
# must record CGO_ENABLED=WANT. go version -m decodes the buildinfo the
# toolchain wrote at link time, which is the build setting itself —
# file(1)'s "statically linked" is a consequence, not the setting.
assert_cgo() {
  local artifact="$1" want="$2" got
  got="$(go version -m "$GATE_DIST/kind-ocp-$artifact" \
    | awk '$1 == "build" && $2 ~ /^CGO_ENABLED=/ { sub(/^CGO_ENABLED=/, "", $2); print $2 }')"
  [ "$got" = "$want" ] \
    || die "kind-ocp-$artifact: go version -m records CGO_ENABLED=${got:-<nothing>}; want $want"
}

gate_build() {
  echo "=== build: make release DIST=<gate scratch>"
  make release DIST="$GATE_DIST" || die "make release failed"

  local got want
  got="$(ls "$GATE_DIST" | LC_ALL=C sort)"
  want="$(printf '%s\n' SHA256SUMS kind-ocp-darwin-amd64 kind-ocp-darwin-arm64 kind-ocp-linux-amd64 kind-ocp-linux-arm64 | LC_ALL=C sort)"
  [ "$got" = "$want" ] \
    || die "the gate's DIST must hold exactly the five release files; got:"$'\n'"$got"

  # Static ELF is the linux artifact's runtime contract — no dynamic
  # loader, so it runs on musl; the CGO_ENABLED setting behind it is
  # asserted separately. The arch is asserted as its bare token: file(1)
  # spells the arm64 one "ARM aarch64", and the token survives that
  # phrasing.
  assert_file_format linux-amd64 "ELF 64-bit LSB executable" "x86-64" "statically linked"
  assert_file_format linux-arm64 "ELF 64-bit LSB executable" "aarch64" "statically linked"
  assert_file_format darwin-amd64 "Mach-O 64-bit executable x86_64"
  assert_file_format darwin-arm64 "Mach-O 64-bit executable arm64"
  assert_cgo linux-amd64 0
  assert_cgo linux-arm64 0
  assert_cgo darwin-amd64 1
  assert_cgo darwin-arm64 1
  pass "five files built; linux pair static ELF with CGO_ENABLED=0, darwin pair Mach-O with CGO_ENABLED=1"
}

# verify_manifest DIR — check DIR/SHA256SUMS against the files beside
# it, with whichever checksum tool the host ships.
verify_manifest() {
  (cd "$1" \
    && if command -v sha256sum >/dev/null 2>&1; then sha256sum -c SHA256SUMS; else shasum -a 256 -c SHA256SUMS; fi)
}

gate_checksums() {
  echo "=== checksums: SHA256SUMS shape and verification"
  local sums="$GATE_DIST/SHA256SUMS"
  local lines
  lines="$(wc -l < "$sums" | tr -d '[:space:]')"
  [ "$lines" = 4 ] || die "SHA256SUMS carries $lines lines, want exactly 4"

  # Exactly "<64 lowercase hex><2 spaces><artifact name>": the shape
  # both sha256sum -c and shasum -a 256 -c verify, on either platform.
  local re='^[0-9a-f]{64}  kind-ocp-(linux|darwin)-(amd64|arm64)$'
  local line names want_names
  while IFS= read -r line; do
    [[ "$line" =~ $re ]] \
      || die "SHA256SUMS line is not \"<64 hex>  kind-ocp-<os>-<arch>\": $line"
  done < "$sums"
  names="$(awk '{print $2}' "$sums" | LC_ALL=C sort)"
  want_names="$(printf '%s\n' kind-ocp-darwin-amd64 kind-ocp-darwin-arm64 kind-ocp-linux-amd64 kind-ocp-linux-arm64 | LC_ALL=C sort)"
  [ "$names" = "$want_names" ] \
    || die "SHA256SUMS names differ from the artifact set:"$'\n'"$names"

  verify_manifest "$GATE_DIST" \
    || die "SHA256SUMS does not verify against the artifacts"
  pass "SHA256SUMS: four well-formed lines over the artifact set, verified"
}

# checksum_contract — assert the checksum target's own failure
# contract against colliding scratch trees, so the properties survive
# refactors: regeneration invokes no build (GO=false is a canary — any
# build attempt fails the make) and never touches an unrelated
# SHA256SUMS.tmp (the temp name is mktemp-unique; only the rename ever
# writes the manifest), a directory at the manifest path is refused
# with nothing filed inside it, and a missing artifact is refused
# leaving a valid manifest byte-identical. The colliding trees
# hard-link the gate's artifacts, so nothing is copied or rebuilt.
checksum_contract() {
  echo "=== checksum contract: the assembly's own failure modes"
  local marker="$GATE_DIST/SHA256SUMS.tmp" before out rc=0 d
  before="$(cat "$GATE_DIST/SHA256SUMS")"
  echo "unrelated marker" > "$marker"
  make --no-print-directory release-checksums DIST="$GATE_DIST" GO=false \
    || die "release-checksums must regenerate without a working GO (assembly invokes no build)"
  [ "$(cat "$marker")" = "unrelated marker" ] \
    || die "release-checksums consumed the unrelated $marker"
  [ "$(cat "$GATE_DIST/SHA256SUMS")" = "$before" ] \
    || die "regenerating the manifest changed it over unchanged artifacts"
  rm -f "$marker"
  verify_manifest "$GATE_DIST" \
    || die "the regenerated SHA256SUMS does not verify against the artifacts"

  d="$SCRATCH/checksum-directory"
  mkdir -p "$d/SHA256SUMS"
  ln "$GATE_DIST"/kind-ocp-* "$d/"
  out="$(make --no-print-directory release-checksums DIST="$d" GO=false 2>&1)" || rc=$?
  [ "$rc" -ne 0 ] || die "release-checksums must refuse a directory at the manifest path"
  case "$out" in
    *"is a directory"*) ;;
    *) die "the directory refusal must say so; got: $out" ;;
  esac
  [ -z "$(ls -A "$d/SHA256SUMS")" ] \
    || die "the refused assembly left files inside the manifest-path directory:"$'\n'"$(ls -A "$d/SHA256SUMS")"

  rc=0
  d="$SCRATCH/checksum-missing"
  mkdir -p "$d"
  ln "$GATE_DIST"/kind-ocp-linux-amd64 "$GATE_DIST"/kind-ocp-linux-arm64 "$GATE_DIST"/kind-ocp-darwin-amd64 "$d/"
  cp "$GATE_DIST/SHA256SUMS" "$d/SHA256SUMS"
  out="$(make --no-print-directory release-checksums DIST="$d" GO=false 2>&1)" || rc=$?
  [ "$rc" -ne 0 ] || die "release-checksums must refuse a missing artifact"
  case "$out" in
    *"is missing"*) ;;
    *) die "the missing-artifact refusal must say so; got: $out" ;;
  esac
  cmp -s "$GATE_DIST/SHA256SUMS" "$d/SHA256SUMS" \
    || die "a failed assembly replaced the valid manifest at the missing-artifact refusal"
  pass "assembly-only, unique temp name, directory and missing-artifact refusals all bite"
}

# smoke_help LABEL RUN... — run `RUN... --help` and require exit 0 with
# the usage banner on stdout: the artifact executed on its platform.
# RUN is whatever it takes to execute the artifact there: the binary
# directly, arch -x86_64 for the darwin/amd64 one, or a docker run for
# the linux ones.
smoke_help() {
  local label="$1"
  shift
  local out rc=0
  out="$("$@" --help)" || rc=$?
  [ "$rc" -eq 0 ] || die "--help failed under: $* (exit $rc)"
  case "$out" in
    *Usage:*) ;;
    *) die "--help output under $* carries no usage banner; got: $out" ;;
  esac
  pass "$label: executes and prints usage (--help, exit 0)"
}

# smoke_darwin_walk LABEL RUN... — run the artifact's kubeconfig
# lookup against the gate prefix and the fresh state root, and require
# the unknown-cluster refusal. Walking the state tree passes the macOS
# extended-ACL checks, which exist only in a cgo build: a nocgo build
# refuses the walk with the cgo error instead, and that error must
# never appear here.
smoke_darwin_walk() {
  local label="$1"
  shift
  local out rc=0
  out="$("$@" kubeconfig "${GATE_PREFIX}-1" --config '' --prefix "$GATE_PREFIX" --state-root "$STATE_ROOT" 2>&1)" || rc=$?
  [ "$rc" -ne 0 ] \
    || die "$label: the kubeconfig probe unexpectedly succeeded — it must refuse an unknown cluster"
  case "$out" in
    *"require a cgo build"*)
      die "$label: the artifact refused its own state walk with the cgo error — the darwin release build lost cgo: $out"
      ;;
  esac
  case "$out" in
    *"no state record and no live cluster"*) ;;
    *) die "$label: the kubeconfig probe must end in the unknown-cluster refusal; got: $out" ;;
  esac
  pass "$label: walks the state tree and refuses the unknown cluster (no cgo refusal)"
}

# smoke_linux_container LABEL ARTIFACT PLATFORM — run the linux
# artifact in an alpine:3.20 container of its own architecture: the
# --help execution smoke first, then the kubeconfig probe, which must
# refuse with the Docker requirement (no socket is mounted; the binary
# ran far enough to look for Docker and failed cleanly).
smoke_linux_container() {
  local label="$1" artifact="$2" platform="$3"
  smoke_help "$label" \
    docker run --rm --platform "$platform" -v "$GATE_DIST":/dist:ro alpine:3.20 "/dist/$artifact"
  local out rc=0
  out="$(docker run --rm --platform "$platform" -v "$GATE_DIST":/dist:ro alpine:3.20 "/dist/$artifact" \
    kubeconfig "${GATE_PREFIX}-1" --config '' --prefix "$GATE_PREFIX" --state-root /tmp/kind-ocp-release-gate 2>&1)" || rc=$?
  [ "$rc" -ne 0 ] \
    || die "$label: the container probe unexpectedly succeeded — without a Docker socket it must refuse"
  case "$out" in
    *"kind-ocp requires Docker"*) ;;
    *) die "$label: the container probe must refuse with the Docker requirement; got: $out" ;;
  esac
  pass "$label: runs in an alpine:3.20 container of its own arch; refuses cleanly without Docker"
}

gate_negative_control() {
  echo "=== negative control: a CGO_ENABLED=0 darwin build must fail the darwin smoke"
  # Built into the scratch tree, never the gate's DIST: the control is
  # not a release artifact, and the gate's DIST must keep holding
  # exactly the five files the checksum gate asserted over.
  local control="$SCRATCH/kind-ocp-darwin-arm64-nocgo"
  CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -o "$control" ./cmd/kind-ocp \
    || die "building the negative control failed"
  local out rc=0
  out="$("$control" kubeconfig "${GATE_PREFIX}-1" --config '' --prefix "$GATE_PREFIX" --state-root "$STATE_ROOT" 2>&1)" || rc=$?
  [ "$rc" -ne 0 ] \
    || die "the nocgo control SUCCEEDED the state walk — the positive smoke's cgo proof is vacuous"
  case "$out" in
    *"require a cgo build"*) ;;
    *) die "the nocgo control failed without the cgo refusal; got: $out" ;;
  esac
  pass "the nocgo darwin build refuses the state walk with the cgo error (the discriminator bites)"
}

gate_cleanliness() {
  echo "=== cleanliness: nothing left under the gate's scope"
  # Docker's listing is captured first: a Docker failure must fail the
  # gate instead of reading as "no containers".
  local names
  names="$(docker ps -a --format '{{.Names}}')" \
    || die "docker ps failed while checking for gate leftovers"
  if grep -q "^${GATE_PREFIX}-" <<<"$names"; then
    die "containers exist under the gate prefix $GATE_PREFIX:"$'\n'"$(grep "^${GATE_PREFIX}-" <<<"$names")"
  fi
  # The probes are read-only: no state root, or an empty one.
  if [ -e "$STATE_ROOT" ]; then
    local left
    left="$(ls -A "$STATE_ROOT")"
    [ -z "$left" ] || die "the smokes left state under $STATE_ROOT:"$'\n'"$left"
  fi
  pass "no containers under $GATE_PREFIX, no state under the gate's root"
}

[ "$#" -eq 0 ] || die "usage: tools/release/local-gate.sh (no arguments)"

preflight
gate_build
gate_checksums
checksum_contract
echo "=== smoke: every artifact executes on its platform"
smoke_help "kind-ocp-darwin-arm64" "$GATE_DIST/kind-ocp-darwin-arm64"
smoke_help "kind-ocp-darwin-amd64 (under arch -x86_64)" arch -x86_64 "$GATE_DIST/kind-ocp-darwin-amd64"
smoke_linux_container "kind-ocp-linux-amd64" kind-ocp-linux-amd64 linux/amd64
smoke_linux_container "kind-ocp-linux-arm64" kind-ocp-linux-arm64 linux/arm64
echo "=== smoke: darwin artifacts walk the state tree (the cgo proof)"
smoke_darwin_walk "kind-ocp-darwin-arm64" "$GATE_DIST/kind-ocp-darwin-arm64"
smoke_darwin_walk "kind-ocp-darwin-amd64 (under arch -x86_64)" arch -x86_64 "$GATE_DIST/kind-ocp-darwin-amd64"
gate_negative_control
gate_cleanliness

echo "ALL PASS"
