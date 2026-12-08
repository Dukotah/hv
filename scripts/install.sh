#!/bin/sh
# Install a prebuilt hv from GitHub Releases (Linux, macOS, WSL).
#
#   curl -fsSL https://raw.githubusercontent.com/Dukotah/hv/main/scripts/install.sh | sh
#
# Environment:
#   HV_VERSION      release to install, e.g. v0.1.0 (default: the latest)
#   HV_INSTALL_DIR  where to put the binary (default: $HOME/.local/bin)
#   HV_DOWNLOAD_URL where the release's files are (default: the GitHub release
#                   for HV_VERSION); for mirrors and for testing this script
#                   against a local `goreleaser release --snapshot`. Needs HV_VERSION.
#
# The archive is verified against the release's checksums.txt before anything
# is installed. Nothing outside HV_INSTALL_DIR is touched, and a running hv
# daemon is left alone: `hv upgrade` (or `hv restart`) moves it onto the new
# build when you are ready.
set -eu

REPO="Dukotah/hv"
INSTALL_DIR="${HV_INSTALL_DIR:-$HOME/.local/bin}"
VERSION="${HV_VERSION:-}"

say() { printf '%s\n' "$*"; }
die() { printf 'hv install: %s\n' "$*" >&2; exit 1; }
have() { command -v "$1" >/dev/null 2>&1; }

fetch() { # fetch URL DEST
	if have curl; then
		curl -fsSL --retry 3 -o "$2" "$1"
	elif have wget; then
		wget -q -O "$2" "$1"
	else
		die "need curl or wget"
	fi
}

fetch_stdout() { # fetch_stdout URL
	if have curl; then
		curl -fsSL --retry 3 "$1"
	elif have wget; then
		wget -q -O - "$1"
	else
		die "need curl or wget"
	fi
}

case "$(uname -s)" in
Linux) os=linux ;;
Darwin) os=darwin ;;
*) die "unsupported OS $(uname -s): on Windows use scripts/install.ps1" ;;
esac

case "$(uname -m)" in
x86_64 | amd64) arch=amd64 ;;
aarch64 | arm64) arch=arm64 ;;
*) die "unsupported architecture $(uname -m) (prebuilt: amd64, arm64); build from source with 'go install github.com/Dukotah/hv/cmd/hv@latest'" ;;
esac

if [ -z "$VERSION" ] && [ -n "${HV_DOWNLOAD_URL:-}" ]; then
	die "HV_DOWNLOAD_URL needs HV_VERSION too"
fi
if [ -z "$VERSION" ]; then
	# The /releases/latest page redirects to /releases/tag/vX.Y.Z. Reading the
	# redirect avoids the GitHub API and its anonymous rate limit.
	if have curl; then
		url=$(curl -fsSLI -o /dev/null -w '%{url_effective}' "https://github.com/$REPO/releases/latest") ||
			die "could not reach github.com"
	else
		url=$(wget -q -S -O /dev/null "https://github.com/$REPO/releases/latest" 2>&1 |
			sed -n 's/^ *[Ll]ocation: *//p' | tail -n 1 | tr -d '\r')
	fi
	VERSION=${url##*/}
	case "$VERSION" in
	v[0-9]*) ;;
	*) die "could not work out the latest release (got '$VERSION'); set HV_VERSION=vX.Y.Z" ;;
	esac
fi
case "$VERSION" in
v*) ;;
*) VERSION="v$VERSION" ;;
esac
num=${VERSION#v}

archive="hv_${num}_${os}_${arch}.tar.gz"
base="${HV_DOWNLOAD_URL:-https://github.com/$REPO/releases/download/$VERSION}"
base=${base%/}

tmp=$(mktemp -d 2>/dev/null || mktemp -d -t hv-install)
trap 'rm -rf "$tmp"' EXIT
trap 'exit 1' INT TERM

say "Downloading hv $VERSION for $os/$arch"
fetch "$base/$archive" "$tmp/$archive" || die "download failed: $base/$archive"
fetch "$base/checksums.txt" "$tmp/checksums.txt" || die "download failed: $base/checksums.txt"

want=$(awk -v f="$archive" '$2 == f || $2 == "*" f { print $1 }' "$tmp/checksums.txt")
[ -n "$want" ] || die "$archive is not listed in checksums.txt"
if have sha256sum; then
	got=$(sha256sum "$tmp/$archive" | awk '{print $1}')
elif have shasum; then
	got=$(shasum -a 256 "$tmp/$archive" | awk '{print $1}')
else
	die "need sha256sum or shasum to verify the download"
fi
[ "$got" = "$want" ] || die "checksum mismatch for $archive (want $want, got $got); not installing"
say "Checksum OK"

tar -xzf "$tmp/$archive" -C "$tmp" hv || die "could not unpack $archive"
mkdir -p "$INSTALL_DIR"
# Install beside the target and rename over it: a rename is atomic, so a
# running hv keeps its old file and a new hv never sees a half-written one.
cp "$tmp/hv" "$INSTALL_DIR/.hv.new.$$"
chmod 755 "$INSTALL_DIR/.hv.new.$$"
mv -f "$INSTALL_DIR/.hv.new.$$" "$INSTALL_DIR/hv"
say "Installed $INSTALL_DIR/hv"
"$INSTALL_DIR/hv" version 2>/dev/null | sed -n 1p || true

case ":$PATH:" in
*":$INSTALL_DIR:"*) ;;
*)
	say ""
	say "$INSTALL_DIR is not on your PATH. Add it, for example:"
	say "  echo 'export PATH=\"$INSTALL_DIR:\$PATH\"' >> ~/.profile && . ~/.profile"
	;;
esac

if [ "$os" = linux ] && grep -qi microsoft /proc/version 2>/dev/null; then
	say ""
	say "WSL detected. To stop Windows sleeping while agents work, hv needs its"
	say "Windows-side helper, hv-awake.exe (see 'Keep-awake' in docs/HV.md). It is in"
	say "the Windows archive of this release:"
	say "  $base/hv_${num}_windows_${arch}.zip"
	say "Put hv-awake.exe somewhere on the Windows side, then:"
	say "  export HV_AWAKE_HELPER=/mnt/c/Users/<you>/bin/hv-awake.exe"
	say "  hv keep-awake agents"
fi

say ""
say "If an hv daemon is already running, it keeps the old build until you run"
say "'hv upgrade' (agents keep running) or 'hv restart'. Then: hv"
