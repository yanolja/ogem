#!/bin/sh
# OGEM 1-line verified binary installer.
#
# Usage:
#   curl -fsSL https://raw.githubusercontent.com/yanolja/ogem/main/scripts/install.sh | sh
#
# Environment overrides:
#   OGEM_VERSION      Release tag to install (default: latest)
#   OGEM_INSTALL_DIR  Destination directory (default: /usr/local/bin if writable, else $HOME/.local/bin)
#   OGEM_REPO         GitHub repository in owner/name format (default: yanolja/ogem)

set -eu

REPO="${OGEM_REPO:-yanolja/ogem}"
VERSION="${OGEM_VERSION:-latest}"

log() {
  printf '%s\n' "$*"
}

err() {
  printf 'error: %s\n' "$*" >&2
}

die() {
  err "$@"
  exit 1
}

need_cmd() {
  if ! command -v "$1" >/dev/null 2>&1; then
    die "required command not found: $1"
  fi
}

detect_os() {
  uname_s="$(uname -s 2>/dev/null || true)"
  case "$uname_s" in
    Linux|linux)
      printf 'Linux'
      ;;
    Darwin|darwin)
      printf 'Darwin'
      ;;
    *)
      die "unsupported operating system: ${uname_s:-unknown} (supported: Linux, Darwin)"
      ;;
  esac
}

detect_arch() {
  uname_m="$(uname -m 2>/dev/null || true)"
  case "$uname_m" in
    x86_64|amd64)
      printf 'x86_64'
      ;;
    arm64|aarch64)
      printf 'arm64'
      ;;
    *)
      die "unsupported architecture: ${uname_m:-unknown} (supported: x86_64/amd64, arm64/aarch64)"
      ;;
  esac
}

resolve_install_dir() {
  if [ -n "${OGEM_INSTALL_DIR:-}" ]; then
    printf '%s' "$OGEM_INSTALL_DIR"
    return
  fi
  if [ -d /usr/local/bin ] && [ -w /usr/local/bin ]; then
    printf '/usr/local/bin'
    return
  fi
  if [ -z "${HOME:-}" ]; then
    die "HOME is not set and /usr/local/bin is not writable; set OGEM_INSTALL_DIR explicitly"
  fi
  printf '%s/.local/bin' "$HOME"
}

download() {
  url="$1"
  dest="$2"
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL --proto '=https' --tlsv1.2 -o "$dest" "$url"
  elif command -v wget >/dev/null 2>&1; then
    wget -qO "$dest" "$url"
  else
    die "neither curl nor wget is installed; install one to download ogem"
  fi
}

sha256_file() {
  target="$1"
  if command -v sha256sum >/dev/null 2>&1; then
    sum_line="$(sha256sum "$target")"
  elif command -v shasum >/dev/null 2>&1; then
    sum_line="$(shasum -a 256 "$target")"
  else
    die "neither sha256sum nor shasum is installed; cannot verify archive checksum"
  fi
  printf '%s\n' "$sum_line" | awk '{print $1}'
}

main() {
  need_cmd uname
  need_cmd mktemp
  need_cmd tar
  need_cmd awk
  need_cmd tr

  if ! command -v curl >/dev/null 2>&1 && ! command -v wget >/dev/null 2>&1; then
    die "neither curl nor wget is installed; install one to download ogem"
  fi
  if ! command -v sha256sum >/dev/null 2>&1 && ! command -v shasum >/dev/null 2>&1; then
    die "neither sha256sum nor shasum is installed; cannot verify archive checksum"
  fi

  os="$(detect_os)"
  arch="$(detect_arch)"
  install_dir="$(resolve_install_dir)"
  archive="ogem_${os}_${arch}.tar.gz"

  case "$VERSION" in
    latest)
      base_url="https://github.com/${REPO}/releases/latest/download"
      ;;
    v*)
      base_url="https://github.com/${REPO}/releases/download/${VERSION}"
      ;;
    *)
      base_url="https://github.com/${REPO}/releases/download/v${VERSION}"
      ;;
  esac

  TMPDIR="$(mktemp -d)"
  trap 'rm -rf "$TMPDIR"' EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM

  archive_path="$TMPDIR/$archive"
  checksums_path="$TMPDIR/checksums.txt"

  log "Downloading ${archive} (${VERSION}) from ${REPO}..."
  download "${base_url}/${archive}" "$archive_path" \
    || die "failed to download ${base_url}/${archive}"

  log "Downloading checksums.txt..."
  download "${base_url}/checksums.txt" "$checksums_path" \
    || die "failed to download ${base_url}/checksums.txt"

  expected_sum="$(awk -v file="$archive" '
    {
      sub(/\r$/, "")
      name = $2
      sub(/^\*/, "", name)
      if (name == file) {
        print $1
        exit
      }
    }
  ' "$checksums_path")"
  expected_sum="$(printf '%s' "$expected_sum" | tr 'A-F' 'a-f')"

  case "$expected_sum" in
    ""|*[!0-9a-f]*)
      die "checksum entry for ${archive} missing or invalid in checksums.txt"
      ;;
  esac
  if [ "${#expected_sum}" -ne 64 ]; then
    die "invalid SHA256 checksum length for ${archive} in checksums.txt"
  fi

  actual_sum="$(sha256_file "$archive_path")"
  actual_sum="$(printf '%s' "$actual_sum" | tr 'A-F' 'a-f')"
  if [ -z "$actual_sum" ] || [ "$actual_sum" != "$expected_sum" ]; then
    err "SHA256 checksum mismatch for ${archive}!"
    err "  expected: ${expected_sum}"
    err "  actual:   ${actual_sum:-<empty>}"
    exit 1
  fi
  log "Verified SHA256 checksum (${actual_sum})."

  extract_dir="$TMPDIR/extract"
  mkdir -p "$extract_dir"
  tar -xzf "$archive_path" -C "$extract_dir"

  bin_src="$extract_dir/ogem"
  if [ ! -f "$bin_src" ]; then
    die "archive ${archive} did not contain expected ogem binary"
  fi

  mkdir -p "$install_dir" || die "failed to create install directory: ${install_dir}"
  if [ ! -w "$install_dir" ]; then
    die "install directory is not writable: ${install_dir} (set OGEM_INSTALL_DIR or re-run with sudo)"
  fi

  staged_bin="${install_dir}/.ogem.tmp.$$"
  target_bin="${install_dir}/ogem"
  if ! (cp "$bin_src" "$staged_bin" && chmod 0755 "$staged_bin" && mv -f "$staged_bin" "$target_bin"); then
    rm -f "$staged_bin"
    die "failed to install ogem to ${target_bin}"
  fi

  log ""
  log "Installed ogem to ${target_bin}"

  case ":${PATH:-}:" in
    *":${install_dir}:"*)
      ;;
    *)
      log ""
      log "Note: ${install_dir} is not in your PATH. Add it with:"
      log "  export PATH=\"${install_dir}:\$PATH\""
      ;;
  esac

  log ""
  log "Next steps (1-click quickstart):"
  log "  OPENAI_API_KEY=sk-... ogem"
  log ""
  log "Or generate a starter config:"
  log "  ogem init"
}

main "$@"
