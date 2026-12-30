#!/bin/sh
set -eu

REPO="0ttr-hq/holt"

fail() {
  echo "Error: $*" >&2
  exit 1
}

download() {
  url="$1"
  dest="$2"
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL "$url" -o "$dest"
  elif command -v wget >/dev/null 2>&1; then
    case "$url" in
      file://*) cp "${url#file://}" "$dest" ;;
      *) wget -qO "$dest" "$url" ;;
    esac
  else
    case "$url" in
      file://*) cp "${url#file://}" "$dest" ;;
      *) fail "curl or wget is required to download ${url}" ;;
    esac
  fi
}

fetch_stdout() {
  url="$1"
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL "$url"
  elif command -v wget >/dev/null 2>&1; then
    wget -qO- "$url"
  else
    fail "curl or wget is required to fetch ${url}"
  fi
}

detect_os() {
  raw_os="$(uname -s)"
  case "$raw_os" in
    Darwin) echo "darwin" ;;
    Linux) echo "linux" ;;
    *) fail "unsupported operating system: ${raw_os} (supported: darwin, linux)" ;;
  esac
}

detect_arch() {
  raw_arch="$(uname -m)"
  case "$raw_arch" in
    x86_64|amd64) echo "amd64" ;;
    arm64|aarch64) echo "arm64" ;;
    *) fail "unsupported architecture: ${raw_arch} (supported: amd64, arm64)" ;;
  esac
}

resolve_version() {
  if [ -n "${HOLT_VERSION:-}" ]; then
    echo "$HOLT_VERSION"
    return
  fi

  api_url="https://api.github.com/repos/${REPO}/releases/latest"
  release_json="$(fetch_stdout "$api_url")" || fail "failed to query latest release from ${api_url}"
  tag="$(printf '%s\n' "$release_json" | sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n 1)"
  if [ -z "$tag" ]; then
    fail "could not determine latest release version from ${api_url}; set HOLT_VERSION explicitly"
  fi
  echo "$tag"
}

verify_sha256() {
  archive_path="$1"
  checksums_path="$2"
  archive_name="$3"

  expected="$(awk -v file="$archive_name" '$2 == file || $2 == ("*" file) { print $1; exit }' "$checksums_path" | tr 'A-F' 'a-f')"
  if [ -z "$expected" ]; then
    fail "checksum entry for ${archive_name} not found in checksums.txt"
  fi

  if command -v sha256sum >/dev/null 2>&1; then
    actual="$(sha256sum "$archive_path" | awk '{ print $1 }' | tr 'A-F' 'a-f')"
  elif command -v shasum >/dev/null 2>&1; then
    actual="$(shasum -a 256 "$archive_path" | awk '{ print $1 }' | tr 'A-F' 'a-f')"
  else
    fail "sha256sum or shasum is required to verify download integrity"
  fi

  if [ "$actual" != "$expected" ]; then
    echo "Error: SHA-256 checksum mismatch for ${archive_name}" >&2
    echo "  expected: ${expected}" >&2
    echo "  actual:   ${actual}" >&2
    exit 1
  fi
}

main() {
  os="$(detect_os)"
  arch="$(detect_arch)"

  raw_version="$(resolve_version)"
  case "$raw_version" in
    v*)
      version_tag="$raw_version"
      version="${raw_version#v}"
      ;;
    *)
      version_tag="v${raw_version}"
      version="$raw_version"
      ;;
  esac

  if [ -z "$version" ]; then
    fail "invalid HOLT_VERSION: ${raw_version}"
  fi

  if [ -n "${HOLT_INSTALL_DIR:-}" ]; then
    install_dir="$HOLT_INSTALL_DIR"
  elif [ -d "/usr/local/bin" ] && [ -w "/usr/local/bin" ]; then
    install_dir="/usr/local/bin"
  else
    install_dir="${HOME}/.local/bin"
  fi

  if [ -n "${HOLT_BASE_URL:-}" ]; then
    base_url="${HOLT_BASE_URL%/}"
  else
    base_url="https://github.com/${REPO}/releases/download/${version_tag}"
  fi

  archive="holt_${version}_${os}_${arch}.tar.gz"

  tmp_dir="$(mktemp -d)"
  trap 'rm -rf "$tmp_dir"' EXIT INT TERM

  download "${base_url}/${archive}" "${tmp_dir}/${archive}" || fail "failed to download ${base_url}/${archive}"
  download "${base_url}/checksums.txt" "${tmp_dir}/checksums.txt" || fail "failed to download ${base_url}/checksums.txt"

  verify_sha256 "${tmp_dir}/${archive}" "${tmp_dir}/checksums.txt" "$archive"

  tar -xzf "${tmp_dir}/${archive}" -C "$tmp_dir"
  if [ ! -f "${tmp_dir}/holt" ]; then
    fail "holt binary not found in ${archive}"
  fi

  mkdir -p "$install_dir"
  if command -v install >/dev/null 2>&1; then
    install -m 0755 "${tmp_dir}/holt" "${install_dir}/holt"
  else
    cp "${tmp_dir}/holt" "${install_dir}/holt"
    chmod 0755 "${install_dir}/holt"
  fi

  echo "Installed holt to ${install_dir}/holt"
  "${install_dir}/holt" version

  case ":${PATH:-}:" in
    *":${install_dir}:"*) ;;
    *) echo "Note: add ${install_dir} to your PATH to run 'holt' directly." >&2 ;;
  esac
}

main "$@"
