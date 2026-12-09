#!/usr/bin/env bash
# check-prereqs.sh — check the README's Prerequisites on this host
# and report everything missing in one pass: a first-failure abort
# would hide the rest behind the first gap. Run by
# `make check-prereqs`.
#
# Covers the README's runtime prerequisites only: the docker CLI
# and a reachable daemon (required), the buildx CLI plugin
# (required by every profile that builds images — minimal builds
# nothing), and kubectl (the quickstart's inspection commands —
# reported, not enforced: kind-ocp itself never calls it). The
# install-line tools (curl, bash, a SHA-256 utility) and network
# access are not checked: the first are proven by whichever path
# installed the binary, and the second surfaces with a clear error
# from the layer that needed it.
#
# No `set -e` by design: every check runs, failures accumulate,
# and the script exits 1 once at the end if any required item
# failed.
set -u

failures=0
ok()  { printf '  ok    %s\n' "$1"; }
bad() { printf '  MISS  %s — %s\n' "$1" "$2"; failures=$((failures + 1)); }
note(){ printf '  note  %s — %s\n' "$1" "$2"; }

echo "== docker"
if command -v docker >/dev/null 2>&1; then
  ok "docker CLI on PATH"
  # docker version talks to the daemon, so one probe covers both.
  if docker version >/dev/null 2>&1; then
    ok "Docker daemon reachable"
  else
    bad "Docker daemon reachable" "start the daemon (docker version failed; DOCKER_HOST=${DOCKER_HOST:-unset})"
  fi
else
  bad "docker CLI on PATH" "install Docker: https://docs.docker.com/get-docker/"
fi

echo "== buildx"
# The end-to-end discoverability test from docs/troubleshooting.md:
# docker buildx version resolves the plugin the same way create
# would, DOCKER_CONFIG included, and needs no daemon.
if command -v docker >/dev/null 2>&1; then
  if docker buildx version >/dev/null 2>&1; then
    ok "buildx CLI plugin discoverable"
  else
    bad "buildx CLI plugin discoverable" \
      "install it (https://github.com/docker/buildx#installing) or use profile minimal, which builds nothing"
  fi
else
  note "buildx CLI plugin" "not checked — the docker CLI is missing, so the plugin cannot be probed"
fi

echo "== kubectl"
if command -v kubectl >/dev/null 2>&1; then
  ok "kubectl on PATH"
else
  note "kubectl on PATH" "needed only by the quickstart's inspection commands, not by kind-ocp"
fi

if [ "$failures" -gt 0 ]; then
  printf '\ncheck-prereqs: %d required prerequisite(s) missing\n' "$failures"
  exit 1
fi
printf '\ncheck-prereqs: all required prerequisites met\n'
