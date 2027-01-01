#!/usr/bin/env bash
# Installer for sessiondex (Linux and macOS).
#
# Usage:
#   curl -fsSL https://raw.githubusercontent.com/windviki/sessiondex/main/scripts/install.sh | bash
#   SESSIONDEX_VERSION=v1.0.0 SESSIONDEX_INSTALL_DIR="$HOME/.local/bin" ./scripts/install.sh
#
# Environment variables:
#   SESSIONDEX_VERSION      Release tag or version to install (default: latest)
#   SESSIONDEX_INSTALL_DIR  Destination directory for the binary (default: ~/.local/bin)
#   SESSIONDEX_REPO         GitHub repository in owner/name form (default: windviki/sessiondex)
#   GITHUB_TOKEN            Optional GitHub token to avoid unauthenticated API rate limits

set -euo pipefail

REPO="${SESSIONDEX_REPO:-windviki/sessiondex}"
REQUESTED_VERSION="${SESSIONDEX_VERSION:-latest}"
INSTALL_DIR="${SESSIONDEX_INSTALL_DIR:-${HOME}/.local/bin}"
TMP_DIR=""

cleanup() {
  if [ -n "${TMP_DIR}" ] && [ -d "${TMP_DIR}" ]; then
    rm -rf "${TMP_DIR}"
  fi
}
trap cleanup EXIT

log() {
  printf '%s\n' "$*"
}

die() {
  printf 'error: %s\n' "$*" >&2
  exit 1
}

usage() {
  cat <<'EOF'
Install sessiondex prebuilt binary from GitHub Releases (Linux / macOS).

Usage:
  install.sh [--version <tag>] [--dir <install_dir>] [--help]

Options:
  -v, --version <tag>  Release version to install (e.g. v1.0.0, 1.0.0, or latest)
  -d, --dir <path>     Installation directory (default: ~/.local/bin)
  -h, --help           Show this help message

Environment variables:
  SESSIONDEX_VERSION      Same as --version
  SESSIONDEX_INSTALL_DIR  Same as --dir
  SESSIONDEX_REPO         GitHub repo (default: windviki/sessiondex)
  GITHUB_TOKEN            Optional GitHub token for API requests
EOF
}

parse_args() {
  while [ "$#" -gt 0 ]; do
    case "$1" in
      -v|--version)
        [ "$#" -ge 2 ] || die "missing value for $1"
        REQUESTED_VERSION="$2"
        shift 2
        ;;
      -d|--dir)
        [ "$#" -ge 2 ] || die "missing value for $1"
        INSTALL_DIR="$2"
        shift 2
        ;;
      -h|--help)
        usage
        exit 0
        ;;
      *)
        die "unknown option: $1 (run with --help for usage)"
        ;;
    esac
  done
}

detect_os() {
  local uname_s
  uname_s="$(uname -s)"
  case "${uname_s}" in
    Linux)
      printf 'linux'
      ;;
    Darwin)
      printf 'darwin'
      ;;
    MINGW*|MSYS*|CYGWIN*)
      die "Windows detected (${uname_s}); please use scripts/install.ps1 in PowerShell."
      ;;
    *)
      die "unsupported operating system: ${uname_s} (supported: Linux, macOS)"
      ;;
  esac
}

detect_arch() {
  local os="$1"
  local uname_m
  uname_m="$(uname -m)"
  case "${uname_m}" in
    x86_64|amd64)
      if [ "${os}" = "darwin" ] && [ "$(sysctl -n sysctl.proc_translated 2>/dev/null || printf '0')" = "1" ]; then
        printf 'arm64'
      else
        printf 'amd64'
      fi
      ;;
    arm64|aarch64)
      printf 'arm64'
      ;;
    *)
      die "unsupported CPU architecture: ${uname_m} (supported: amd64, arm64)"
      ;;
  esac
}

fetch_to_file() {
  local url="$1"
  local dest="$2"

  if command -v curl >/dev/null 2>&1; then
    local -a curl_args=(-fsSL --retry 3 --retry-delay 1 -o "${dest}")
    if [ -n "${GITHUB_TOKEN:-}" ]; then
      curl_args+=(-H "Authorization: Bearer ${GITHUB_TOKEN}")
    fi
    curl "${curl_args[@]}" "${url}"
  elif command -v wget >/dev/null 2>&1; then
    local -a wget_args=(-qO "${dest}")
    if [ -n "${GITHUB_TOKEN:-}" ]; then
      wget_args+=(--header="Authorization: Bearer ${GITHUB_TOKEN}")
    fi
    wget "${wget_args[@]}" "${url}"
  else
    die "neither curl nor wget is installed; please install one and retry"
  fi
}

resolve_tag() {
  local requested="$1"

  if [ -n "${requested}" ] && [ "${requested}" != "latest" ]; then
    case "${requested}" in
      v*) printf '%s' "${requested}" ;;
      *)  printf 'v%s' "${requested}" ;;
    esac
    return 0
  fi

  local api_url="https://api.github.com/repos/${REPO}/releases/latest"
  local json_file="${TMP_DIR}/release.json"
  local tag=""

  if fetch_to_file "${api_url}" "${json_file}" 2>/dev/null; then
    tag="$(sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "${json_file}" | head -n 1)"
  fi

  # Fallback via /releases/latest redirect if GitHub API is rate-limited.
  if [ -z "${tag}" ] && command -v curl >/dev/null 2>&1; then
    local effective_url=""
    effective_url="$(curl -fsSL -o /dev/null -w '%{url_effective}' "https://github.com/${REPO}/releases/latest" 2>/dev/null || true)"
    case "${effective_url}" in
      */releases/tag/*)
        tag="${effective_url##*/releases/tag/}"
        ;;
    esac
  fi

  [ -n "${tag}" ] || die "could not determine latest release tag for ${REPO}; specify SESSIONDEX_VERSION (e.g. v1.0.0)"
  printf '%s' "${tag}"
}

compute_sha256() {
  local file="$1"
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "${file}" | awk '{ print $1 }'
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "${file}" | awk '{ print $1 }'
  elif command -v openssl >/dev/null 2>&1; then
    openssl dgst -sha256 "${file}" | awk '{ print $NF }'
  else
    die "no SHA-256 tool found (need sha256sum, shasum, or openssl)"
  fi
}

verify_checksum() {
  local archive_file="$1"
  local archive_name="$2"
  local checksums_file="$3"

  local expected actual
  expected="$(awk -v target="${archive_name}" '
    {
      name = $2
      sub(/^\*/, "", name)
      if (name == target) {
        print tolower($1)
        exit
      }
    }
  ' "${checksums_file}")"

  [ -n "${expected}" ] || die "checksum entry for ${archive_name} not found in checksums.txt"

  actual="$(compute_sha256 "${archive_file}" | tr '[:upper:]' '[:lower:]')"
  if [ "${actual}" != "${expected}" ]; then
    die "SHA-256 mismatch for ${archive_name}: expected ${expected}, got ${actual}"
  fi
}

print_path_hint() {
  local dir="$1"
  case ":${PATH}:" in
    *":${dir}:"*)
      return 0
      ;;
  esac

  local shell_name rc_file
  shell_name="$(basename "${SHELL:-sh}")"
  case "${shell_name}" in
    zsh)  rc_file="~/.zshrc" ;;
    bash) rc_file="~/.bashrc" ;;
    fish) rc_file="~/.config/fish/config.fish" ;;
    *)    rc_file="your shell profile" ;;
  esac

  log ""
  log "Note: ${dir} is not currently on your PATH."
  if [ "${shell_name}" = "fish" ]; then
    log "Add it with:"
    log "  fish_add_path ${dir}"
  else
    log "Add it to ${rc_file}:"
    log "  export PATH=\"${dir}:\$PATH\""
  fi
}

main() {
  parse_args "$@"

  command -v tar >/dev/null 2>&1 || die "tar is required to extract release archives"

  local os arch tag version archive_name base_url archive_path checksums_path
  os="$(detect_os)"
  arch="$(detect_arch "${os}")"

  TMP_DIR="$(mktemp -d)"

  tag="$(resolve_tag "${REQUESTED_VERSION}")"
  version="${tag#v}"
  archive_name="sessiondex_${version}_${os}_${arch}.tar.gz"
  base_url="https://github.com/${REPO}/releases/download/${tag}"
  archive_path="${TMP_DIR}/${archive_name}"
  checksums_path="${TMP_DIR}/checksums.txt"

  log "Installing sessiondex ${tag} (${os}/${arch})..."
  log "Downloading ${archive_name}..."
  fetch_to_file "${base_url}/${archive_name}" "${archive_path}"

  log "Downloading checksums.txt and verifying SHA-256..."
  fetch_to_file "${base_url}/checksums.txt" "${checksums_path}"
  verify_checksum "${archive_path}" "${archive_name}" "${checksums_path}"
  log "Checksum verified."

  mkdir -p "${TMP_DIR}/extract"
  tar -xzf "${archive_path}" -C "${TMP_DIR}/extract"

  local bin_src
  bin_src="$(find "${TMP_DIR}/extract" -maxdepth 2 -type f -name 'sessiondex' | head -n 1)"
  [ -n "${bin_src}" ] || die "sessiondex binary not found inside ${archive_name}"

  mkdir -p "${INSTALL_DIR}"
  local bin_dest="${INSTALL_DIR}/sessiondex"
  local bin_stage="${INSTALL_DIR}/.sessiondex.tmp.$$"
  cp "${bin_src}" "${bin_stage}"
  chmod 0755 "${bin_stage}"
  mv -f "${bin_stage}" "${bin_dest}"

  if [ "${os}" = "darwin" ] && command -v xattr >/dev/null 2>&1; then
    xattr -dr com.apple.quarantine "${bin_dest}" 2>/dev/null || true
  fi

  log ""
  log "Installed sessiondex to ${bin_dest}"
  if "${bin_dest}" version >/dev/null 2>&1; then
    log "Version: $("${bin_dest}" version)"
  fi

  print_path_hint "${INSTALL_DIR}"

  log ""
  log "Next steps:"
  log "  sessiondex scan                   # index all discovered AI agent sessions"
  log "  sessiondex search \"query\"         # full-text search across agents"
  log "  sessiondex web                    # launch local Web UI + REST API + MCP"
  log "  sessiondex config --init          # create config.toml & enable autostart"
}

main "$@"
