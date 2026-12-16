#!/bin/sh
# kind-ocp installer: resolves the newest published release (or a
# pinned --version) for this platform, downloads that release's binary
# and SHA256SUMS, verifies the checksum, and installs it to a bin
# directory. POSIX sh; runs piped to sh or bash on macOS and Linux.
#
#   curl -fsSL https://raw.githubusercontent.com/guzalv/kind-ocp/main/install.sh | bash
#
# Flags, after "sh -s --" when the script is piped:
#   --version <tag>   pin a release tag instead of the newest release
#   --bin-dir <dir>   install directory (default ~/.local/bin, created
#                     if missing)
#
# KIND_OCP_INSTALL_BASE overrides the releases base URL; it exists so
# the contract tests can serve a fixture release tree from localhost.
set -eu

fail() {
    echo "install.sh: $1" >&2
    exit 1
}

latest_redirect() {
    # --no-location keeps ~/.curlrc from hiding the tag in the next hop.
    curl --no-location -fsS -o /dev/null -w '%{redirect_url}' "$1/latest/download/SHA256SUMS"
}

os=$(uname -s)
case "$os" in
    Darwin) os=darwin ;;
    Linux) os=linux ;;
    *) fail "unsupported operating system \"$os\" (supported: Darwin, Linux)" ;;
esac
arch=$(uname -m)
case "$arch" in
    x86_64) arch=amd64 ;;
    aarch64 | arm64) arch=arm64 ;;
    *) fail "unsupported architecture \"$arch\" (supported: x86_64, aarch64, arm64)" ;;
esac

version=
bin_dir=
while [ $# -gt 0 ]; do
    case "$1" in
        --version)
            [ $# -ge 2 ] || fail "--version needs a value"
            # An explicitly empty value is a mistake (an unquoted
            # empty variable, a failed substitution); resolving the
            # newest release would install something the caller did
            # not ask for.
            [ -n "$2" ] || fail "--version must not be empty (omit it to resolve the newest release)"
            version=$2
            shift 2
            ;;
        --bin-dir)
            [ $# -ge 2 ] || fail "--bin-dir needs a value"
            # An explicitly empty value is the same mistake class as an
            # empty --version (an unquoted empty variable, a failed
            # substitution); the default destination would write where
            # the caller did not ask.
            [ -n "$2" ] || fail "--bin-dir must not be empty (omit it to use the default location)"
            bin_dir=$2
            shift 2
            ;;
        *) fail "unknown argument \"$1\" (supported: --version <tag>, --bin-dir <dir>)" ;;
    esac
done

base=${KIND_OCP_INSTALL_BASE:-https://github.com/guzalv/kind-ocp/releases}
if [ -n "$version" ]; then
    base=$base/download/$version
else
    # Resolve the tag once so both assets come from the same release.
    redirect=$(latest_redirect "$base") || fail "resolving the newest release failed"
    case "$base" in
        */guzalv/kind-ocp/releases)
            # Accept only the known repository move on the same origin.
            moved_base=${base%/guzalv/kind-ocp/releases}/stackrox/kind-ocp/releases
            if [ "$redirect" = "$moved_base/latest/download/SHA256SUMS" ]; then
                base=$moved_base
                redirect=$(latest_redirect "$base") || fail "resolving the newest release failed"
            fi
            ;;
    esac
    case "$redirect" in
        "$base"/download/*/SHA256SUMS) base=${redirect%/SHA256SUMS} ;;
        *) fail "cannot find the newest release tag in: $redirect" ;;
    esac
fi

name=kind-ocp-$os-$arch

[ -n "$bin_dir" ] || bin_dir=${HOME:?HOME is not set}/.local/bin
# Missing install directories are created non-group-writable: ~/.local
# is an ancestor of kind-ocp's default state root, and kind-ocp refuses
# a group-writable ancestor (the tree holds cluster-admin kubeconfigs).
# Directories that already exist are never touched.
(umask 022 && mkdir -p "$bin_dir") || fail "cannot create $bin_dir"
# The staging directory lives inside the bin directory so the final mv
# is a same-filesystem rename: across filesystems mv must copy, and a
# copy that fails partway (ENOSPC) has already replaced a working
# binary with a partial file by the time mv reports the error.
tmp=$(mktemp -d "$bin_dir/.kind-ocp-install.XXXXXX") ||
    fail "cannot create a staging directory in $bin_dir"
trap 'rm -rf "$tmp"' EXIT

echo "Downloading $base/$name"
curl -fsSL -o "$tmp/$name" "$base/$name" || fail "downloading $name failed"
curl -fsSL -o "$tmp/SHA256SUMS" "$base/SHA256SUMS" || fail "downloading SHA256SUMS failed"

expected=$(awk -v f="$name" '$2 == f {print $1}' "$tmp/SHA256SUMS")
[ -n "$expected" ] || fail "SHA256SUMS carries no entry for $name"
if command -v sha256sum >/dev/null 2>&1; then
    actual=$(sha256sum "$tmp/$name" | awk '{print $1}')
elif command -v shasum >/dev/null 2>&1; then
    actual=$(shasum -a 256 "$tmp/$name" | awk '{print $1}')
else
    fail "neither sha256sum nor shasum found - cannot verify the download"
fi
[ "$actual" = "$expected" ] || fail "checksum mismatch for $name (expected $expected, got $actual)"

# Exact mode while the artifact is still private: mv preserves the
# source mode, so the binary never appears group-writable at the
# public path (the download's umask-born mode would be 0664 under
# umask 002), and a chmod failure leaves any existing binary in place.
chmod 0755 "$tmp/$name" || fail "cannot set the mode of $name"
# Checked here, not before the downloads: the target can become a
# directory while they run, and mv onto a directory nests the artifact
# inside it and reports success.
if [ -d "$bin_dir/kind-ocp" ]; then
    fail "$bin_dir/kind-ocp is a directory - remove it or choose another --bin-dir"
fi
mv -f "$tmp/$name" "$bin_dir/kind-ocp"

echo "kind-ocp installed to $bin_dir/kind-ocp"
case ":$PATH:" in
    *":$bin_dir:"*) ;;
    *) printf '%s is not on your PATH; add it with: export PATH="%s:$PATH"\n' "$bin_dir" "$bin_dir" ;;
esac
