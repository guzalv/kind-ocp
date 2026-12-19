#!/usr/bin/env bash
# local-gate.sh — gates the consumer actions by running their own
# `run:` scripts, called by name, with test values supplied
# explicitly, against the local Docker daemon. NOT part of CI: the
# remote self-test (self-test.yaml, moved to
# .github/workflows/action-self-test.yaml by MOVE.md) is the
# operative Linux-runner proof; this gate covers what a macOS +
# Docker Desktop machine can prove (docs/PLAN.md §8).
#
# Design: the gate is NOT a runner emulator. It never resolves a
# ${{ }} expression and never builds a runner context. It records,
# for every run step of both actions, the EXACT wiring it expects
# that step to declare — id, shell, and the whole env mapping,
# verbatim — and asserts each action.yml carries exactly that
# wiring before anything runs (a purely static check: it fails with
# empty default inputs and nothing supplied). It then runs each
# named step's own script with test values supplied explicitly for
# exactly those env keys. Step-to-step data flow — the scope step's
# outputs feeding the later steps — is read from the scope step's
# own GITHUB_OUTPUT file and passed on explicitly, which is what
# the asserted `${{ steps.scope.outputs.* }}` env wiring delivers
# on a real runner. Steps that source the shared lib get ACTION_LIB
# supplied the same way — the staged lib.sh, the gate-side
# equivalent of the asserted `${{ github.action_path }}/../lib.sh`
# mapping, still never a resolved expression. Inputs a scenario
# does not pin fall back to the action.yml's declared default,
# read straight from the YAML.
#
# Run steps carrying `if:`, `continue-on-error:`, or
# `working-directory:` are refused outright: the gate executes
# every step unconditionally in its own scratch directory and takes
# every failure, so a condition, override, or working directory it
# would silently ignore must fail statically instead.
#
# From the runner interface it takes only: per-step GITHUB_OUTPUT
# files, one cumulative GITHUB_PATH per action run, GITHUB_RUN_ID /
# RUNNER_TEMP. The `uses:` steps are skipped (Go is provided by the
# harness instead of actions/setup-go). Ambient KIND_OCP_* and GOBIN
# values are planted around every step: the scripts must neutralize
# the first and override the second. GATE_PATH_PREPEND (a
# gate-internal variable, never exported into a step's env) places
# scenario shims — a failing mktemp, a marker-emitting kind-ocp —
# ahead of a step's PATH, which is how the allocator-failure and
# sanitizer probes stay deterministic.
#
# The step arrays (CREATE_RUN_STEPS / DELETE_RUN_STEPS /
# START_RUN_STEPS / STOP_RUN_STEPS) are the single source of the
# gate's call sequence: the yaml scenario asserts each array equals
# the action.yml's declared run steps, and the drivers iterate the
# arrays, so a step the action declares is either missing from its
# array (yaml fails) or has no driver branch (the run dies) — it
# cannot silently never run.
#
# Scenarios (argument; `all` runs them in order). The full record of
# each — every probe and refusal it holds — lives in the header of
# its file under tools/local-gate/; the one-line gists here keep the
# usage text honest:
#   yaml    A: the four actions and the self-test parse; remote pins
#             resolve; injection and step-sequence invariants hold
#   smoke   A: exact per-step wiring and outputs; refusals; the
#             allocator and installer contracts; inert diagnostics
#   e2e     B+D: a default-input create of 2 full-profile clusters,
#             the output contract, verify-failure propagation,
#             delete, clean
#   failure C: a create killed mid-run; the delete refusal; --recover
#   verifykill C2: a create killed mid-verify; the always() delete
#             proves ownership of the written records
#   spaced  D: a state root containing a space keeps the clusters
#             JSON valid and usable
#   lb      E: the opt-in LoadBalancer pair — validation, download,
#             ownership, lifecycle, and every refusal
#
# Needs on PATH: bash, go, docker, jq, yq (mikefarah), kubectl,
# pgrep, ps, and curl (pin resolution only). The lb scenario additionally
# needs network for the provider download and its Envoy image pull, and
# the machine must not already run a cloud-provider-kind: start refuses
# a second provider. Each run gets a
# fresh mktemp -d scratch root and a unique run id (so the derived
# ko-<run id>-<random> prefixes never collide with another run's
# or invocation's scope); the root is removed on success and kept
# for inspection on failure.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
REPO="$(cd "$SCRIPT_DIR/.." && pwd)"
GATE_DIR="$SCRIPT_DIR/local-gate"

# The harness first, then every scenario: sourcing only defines the
# gate functions; nothing runs until the dispatch at the bottom.
source "$GATE_DIR/lib.sh"
source "$GATE_DIR/yaml.sh"
source "$GATE_DIR/smoke.sh"
source "$GATE_DIR/e2e.sh"
source "$GATE_DIR/failure.sh"
source "$GATE_DIR/verifykill.sh"
source "$GATE_DIR/spaced.sh"
source "$GATE_DIR/lb.sh"

usage() {
  # The whole header comment block, self-locating: print comment
  # lines from line 2 and stop at the first line that is not one,
  # so header edits cannot silently fall outside a fixed range.
  awk 'NR>1 && /^#/ {sub(/^# ?/, ""); print; next} NR>1 {exit}' "$0"
}

case "${1:-}" in
  yaml) gate_yaml ;;
  smoke) gate_smoke ;;
  e2e) preflight_docker; gate_e2e ;;
  failure) preflight_docker; gate_failure ;;
  verifykill) preflight_docker; gate_failure_verifykill ;;
  spaced) preflight_docker; gate_spaced ;;
  lb) preflight_docker; gate_lb ;;
  all) gate_yaml; gate_smoke; preflight_docker; gate_e2e; gate_failure; gate_failure_verifykill; gate_spaced; gate_lb ;;
  *) usage; exit 2 ;;
esac
# go marks its module cache read-only (0444 files, 0555 dirs); make
# the shared GOPATH user-writable so the scratch root is removable,
# then drop it. Only this run's self-created tree is touched.
chmod -R u+w "$GATE_ROOT/gopath" 2>/dev/null || true
rm -rf "$GATE_ROOT"
echo "ALL PASS"
