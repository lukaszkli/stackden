#!/bin/sh
# Installs the latest stackden release for the current user:
#   curl -fsSL https://raw.githubusercontent.com/lukaszkli/stackden/main/install.sh | sh
# Set STACKDEN_VERSION=0.1.0 for a certain version, STACKDEN_BIN=/some/dir for another place.
set -eu

repo=https://github.com/lukaszkli/stackden

fail() {
  echo "stackden: $1" >&2
  exit 1
}

main() {
  case "$(uname -s)" in
    Linux) ;;
    Darwin) fail "macOS is not supported yet; stackden needs Docker Engine on Linux or WSL2" ;;
    *) fail "this system is not supported; on Windows, run the installer inside WSL2" ;;
  esac
  case "$(uname -m)" in
    x86_64 | amd64) arch=amd64 ;;
    aarch64 | arm64) arch=arm64 ;;
    *) fail "there is no build for $(uname -m)" ;;
  esac

  version=${STACKDEN_VERSION:-}
  if [ -z "$version" ]; then
    # /releases/latest redirects to the page of the newest tag.
    latest=$(curl -fsSLI -o /dev/null -w '%{url_effective}' "$repo/releases/latest") || fail "cannot reach GitHub"
    version=${latest##*/v}
  fi
  case "$version" in
    [0-9]*) ;;
    *) fail "no release found" ;;
  esac

  if [ -n "${STACKDEN_BIN:-}" ]; then
    dir=$STACKDEN_BIN
  elif [ "$(id -u)" = 0 ]; then
    dir=/usr/local/bin
  else
    dir=$HOME/.local/bin
  fi

  tmp=$(mktemp -d)
  trap 'rm -rf "$tmp"' EXIT
  file=stackden-linux-$arch
  echo "Downloading stackden $version"
  curl -fsSL -o "$tmp/$file" "$repo/releases/download/v$version/$file" || fail "cannot download version $version"
  curl -fsSL -o "$tmp/SHA256SUMS" "$repo/releases/download/v$version/SHA256SUMS" || fail "cannot download the checksums"
  (cd "$tmp" && grep " $file\$" SHA256SUMS | sha256sum -c - >/dev/null) || fail "the checksum does not match; nothing was installed"
  mkdir -p "$dir"
  install -m 755 "$tmp/$file" "$dir/stackden"
  echo "Installed $dir/stackden"

  case ":$PATH:" in
    *":$dir:"*) ;;
    *) echo "Add $dir to your PATH to use it." ;;
  esac
  echo "Next: stackden doctor"
}

main
