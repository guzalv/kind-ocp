#!/usr/bin/env bash
# local-gate.sh — gates the release artifacts: builds them through the
# Makefile's own release targets (the single source of the build
# commands) and proves every artifact is what it claims to be and runs
# on its platform. NOT part of CI: the release workflow (increment 2
# stages it beside this gate; MOVE.md there records its authorized
# move to .github/workflows/) is the operative tag-push path; this
# gate covers what a macOS + Docker Desktop machine can prove — which
# is all of it: this host builds every target (darwin natively with
# cgo, amd64 through the universal SDK; linux with CGO_ENABLED=0) and
# runs every artifact (linux in containers, darwin natively).
#
# What each artifact must prove:
#   - file(1) names its container format: static ELF for the linux
#     builds — "statically linked" is the proof they carry no cgo —
#     and Mach-O of the right arch for the darwin builds.
#   - `kind-ocp version` reports the gate's stamp and the artifact's
#     own GOOS/GOARCH: the platform identity of a cross-build.
#   - The artifact runs on its platform. The linux binaries run in
#     alpine:3.20 containers of their own architecture with no Docker
#     socket mounted; the run must refuse with "kind-ocp requires
#     Docker" — the binary executed far enough to probe for Docker,
#     and nothing it could reach was touched. The darwin binaries run
#     natively (arm64 directly, amd64 under arch -x86_64) through a
#     read-only kubeconfig lookup against a gate-unique prefix and a
#     fresh state root; the run must end in "no state record and no
#     live cluster", having walked the state tree — the macOS
#     extended-ACL checks on that walk are the cgo proof, and a
#     CGO_ENABLED=0 darwin build refuses the same walk outright. The
#     negative control at the end proves that refusal happens, so the
#     positive smoke's silence is evidence, not vacuity.
#   - No positive smoke output may contain "require a cgo build": a
#     darwin artifact that fails its own ACL checks is mis-built, and
#     the gate must not read a refusal as a pass.
#   - dist/SHA256SUMS is exactly four "<64 hex>  <name>" lines over
#     the artifact set and verifies (sha256sum -c, or shasum -a 256 -c
#     where macOS ships no sha256sum).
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
STAMP="v0.0.0-release-gate"
SCRATCH="$(mktemp -d "${TMPDIR:-/tmp}/kind-ocp-release-gate.XXXXXX")"
STATE_ROOT="$SCRATCH/state-root"
DIST="$REPO_ROOT/dist"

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
  desc="$(file -b "$DIST/kind-ocp-$artifact")"
  for sub in "$@"; do
    case "$desc" in
      *"$sub"*) ;;
      *) die "kind-ocp-$artifact: file(1) says \"$desc\"; want it to contain \"$sub\"" ;;
    esac
  done
}

gate_build() {
  echo "=== build: make release VERSION=$STAMP"
  # From a clean tree: the gate must judge exactly what the release
  # target produces, and a stale file would ride into SHA256SUMS.
  rm -rf "$DIST"
  make release VERSION="$STAMP" || die "make release failed"

  local got want
  got="$(ls "$DIST" | LC_ALL=C sort)"
  want="$(printf '%s\n' SHA256SUMS kind-ocp-darwin-amd64 kind-ocp-darwin-arm64 kind-ocp-linux-amd64 kind-ocp-linux-arm64 | LC_ALL=C sort)"
  [ "$got" = "$want" ] \
    || die "dist/ must hold exactly the five release files; got:"$'\n'"$got"

  # The static ELF requirement is the linux side of the cgo contract:
  # CGO_ENABLED=0 is what makes the linux builds statically linked,
  # and a dynamic ELF here would mean the build line changed under
  # the target's feet. The arch is asserted as its bare token: file(1)
  # spells the arm64 one "ARM aarch64", and the token survives that
  # phrasing.
  assert_file_format linux-amd64 "ELF 64-bit LSB executable" "x86-64" "statically linked"
  assert_file_format linux-arm64 "ELF 64-bit LSB executable" "aarch64" "statically linked"
  assert_file_format darwin-amd64 "Mach-O 64-bit executable x86_64"
  assert_file_format darwin-arm64 "Mach-O 64-bit executable arm64"
  pass "five files built; linux pair static ELF, darwin pair Mach-O of their arches"
}

gate_checksums() {
  echo "=== checksums: SHA256SUMS shape and verification"
  local sums="$DIST/SHA256SUMS"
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

  (cd "$DIST" \
    && if command -v sha256sum >/dev/null 2>&1; then sha256sum -c SHA256SUMS; else shasum -a 256 -c SHA256SUMS; fi) \
    || die "SHA256SUMS does not verify against the artifacts"
  pass "SHA256SUMS: four well-formed lines over the artifact set, verified"
}

# smoke_version LABEL PLATFORM RUN... — run `RUN... version` and
# require the one line "kind-ocp <stamp> <PLATFORM>". RUN is whatever
# it takes to execute the artifact on its platform: the binary
# directly, arch -x86_64 for the darwin/amd64 one, or a docker run for
# the linux ones.
smoke_version() {
  local label="$1" platform="$2"
  shift 2
  local out rc=0
  out="$("$@" version)" || rc=$?
  [ "$rc" -eq 0 ] || die "version failed under: $* (exit $rc)"
  [ "$out" = "kind-ocp $STAMP $platform" ] \
    || die "version output under $* is \"$out\"; want \"kind-ocp $STAMP $platform\""
  pass "$label: reports $STAMP on $platform"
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
# version output first, then the kubeconfig probe, which must refuse
# with the Docker requirement (no socket is mounted; the binary ran
# far enough to look for Docker and failed cleanly).
smoke_linux_container() {
  local label="$1" artifact="$2" platform="$3"
  smoke_version "$label" "$platform" \
    docker run --rm --platform "$platform" -v "$DIST":/dist:ro alpine:3.20 "/dist/$artifact"
  local out rc=0
  out="$(docker run --rm --platform "$platform" -v "$DIST":/dist:ro alpine:3.20 "/dist/$artifact" \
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
  # Built into the scratch tree, never dist/: the control is not a
  # release artifact, and dist/ must keep holding exactly the five
  # files the checksum gate asserted over.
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
echo "=== smoke: every artifact reports its platform"
smoke_version "kind-ocp-darwin-arm64" darwin/arm64 "$DIST/kind-ocp-darwin-arm64"
smoke_version "kind-ocp-darwin-amd64 (under arch -x86_64)" darwin/amd64 arch -x86_64 "$DIST/kind-ocp-darwin-amd64"
smoke_linux_container "kind-ocp-linux-amd64" kind-ocp-linux-amd64 linux/amd64
smoke_linux_container "kind-ocp-linux-arm64" kind-ocp-linux-arm64 linux/arm64
echo "=== smoke: darwin artifacts walk the state tree (the cgo proof)"
smoke_darwin_walk "kind-ocp-darwin-arm64" "$DIST/kind-ocp-darwin-arm64"
smoke_darwin_walk "kind-ocp-darwin-amd64 (under arch -x86_64)" arch -x86_64 "$DIST/kind-ocp-darwin-amd64"
gate_negative_control
gate_cleanliness

echo "ALL PASS"
