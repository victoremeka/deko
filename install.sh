#!/usr/bin/env sh
# deko installer for macOS and Linux
# Usage: curl -fsSL https://raw.githubusercontent.com/victoremeka/deko/main/install.sh | sh
set -eu

REPO="victoremeka/deko"
INSTALL_DIR="${DEKO_INSTALL_DIR:-$HOME/.local/bin}"
VERSION="${DEKO_VERSION:-}"
SKIP_DEPS="${DEKO_NO_DEPS:-0}"

for arg in "$@"; do
  case "$arg" in
    --no-deps) SKIP_DEPS=1 ;;
    --version=*) VERSION="${arg#--version=}" ;;
    --dir=*) INSTALL_DIR="${arg#--dir=}" ;;
    -h|--help)
      printf "deko installer\n\n"
      printf "Usage:\n  curl -fsSL https://raw.githubusercontent.com/%s/main/install.sh | sh\n\n" "$REPO"
      printf "Options:\n"
      printf "  --no-deps         Skip installing runtime dependencies on Linux\n"
      printf "  --version=vX.Y.Z  Install a specific release version\n"
      printf "  --dir=PATH        Install binary into PATH (default: ~/.local/bin)\n"
      exit 0
      ;;
    *)
      printf "Unknown option: %s (run with --help for usage)\n" "$arg" >&2
      exit 2
      ;;
  esac
done

if [ -t 1 ] && [ -z "${NO_COLOR:-}" ]; then
  BOLD="$(printf '\033[1m')"
  DIM="$(printf '\033[2m')"
  CYAN="$(printf '\033[36m')"
  GREEN="$(printf '\033[32m')"
  YELLOW="$(printf '\033[33m')"
  RED="$(printf '\033[31m')"
  RESET="$(printf '\033[0m')"
else
  BOLD="" DIM="" CYAN="" GREEN="" YELLOW="" RED="" RESET=""
fi

step() { printf "\n%s[%s]%s %s%s%s\n" "$CYAN" "$1" "$RESET" "$BOLD" "$2" "$RESET"; }
ok()   { printf "  %s✓%s %s\n" "$GREEN" "$RESET" "$*"; }
info() { printf "  %s·%s %s\n" "$DIM" "$RESET" "$*"; }
warn() { printf "  %s!%s %s\n" "$YELLOW" "$RESET" "$*"; }
die()  { printf "\n  %s✗ %s%s\n\n" "$RED" "$*" "$RESET" >&2; exit 1; }

need_cmd() {
  command -v "$1" >/dev/null 2>&1 || die "Required command '$1' not found."
}

TMP_DIR=""
CHILD_PID=""
cleanup() {
  if [ -n "$CHILD_PID" ]; then
    kill "$CHILD_PID" 2>/dev/null || true
    wait "$CHILD_PID" 2>/dev/null || true
    CHILD_PID=""
  fi
  if [ -n "$TMP_DIR" ] && [ -d "$TMP_DIR" ]; then
    rm -rf "$TMP_DIR"
    TMP_DIR=""
  fi
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

validate_version() {
  ver="$1"
  case "$ver" in
    ""|*/*|*\\*|*..*|*" "*) die "Invalid version: $ver" ;;
  esac
  if ! printf '%s\n' "$ver" | grep -Eq '^v?[0-9A-Za-z._-]+$'; then
    die "Invalid version format: $ver"
  fi
}

run_quiet() {
  label="$1"
  shift
  log_file="$TMP_DIR/step.log"
  if [ -t 1 ] && [ -z "${NO_COLOR:-}" ]; then
    "$@" >"$log_file" 2>&1 &
    CHILD_PID=$!
    frames='⠋ ⠙ ⠹ ⠸ ⠼ ⠴ ⠦ ⠧ ⠇ ⠏'
    while kill -0 "$CHILD_PID" 2>/dev/null; do
      for f in $frames; do
        kill -0 "$CHILD_PID" 2>/dev/null || break
        printf "\r  %s%s%s %s" "$CYAN" "$f" "$RESET" "$label"
        sleep 0.08 2>/dev/null || sleep 1
      done
    done
    if wait "$CHILD_PID"; then
      CHILD_PID=""
      printf "\r  %s✓%s %s          \n" "$GREEN" "$RESET" "$label"
      return 0
    else
      CHILD_PID=""
      printf "\r  %s✗%s %s          \n" "$RED" "$RESET" "$label"
      printf "%s" "$DIM"
      tail -n 20 "$log_file" >&2 || true
      printf "%s" "$RESET"
      return 1
    fi
  else
    info "$label..."
    if "$@" >"$log_file" 2>&1; then
      ok "$label"
      return 0
    else
      tail -n 20 "$log_file" >&2 || true
      return 1
    fi
  fi
}

has_linux_runtime() {
  command -v gst-inspect-1.0 >/dev/null 2>&1 || return 1
  gst-inspect-1.0 rtph264pay >/dev/null 2>&1 || return 1
  gst-inspect-1.0 udpsink >/dev/null 2>&1 || return 1
  gst-inspect-1.0 pipewiresrc >/dev/null 2>&1 || return 1
  if ! gst-inspect-1.0 vah264enc >/dev/null 2>&1 && ! gst-inspect-1.0 x264enc >/dev/null 2>&1; then
    return 1
  fi
  for py in python3 python; do
    if command -v "$py" >/dev/null 2>&1; then
      if "$py" -c 'import gi; gi.require_version("Gst","1.0"); from gi.repository import GLib, Gst' >/dev/null 2>&1; then
        return 0
      fi
    fi
  done
  return 1
}

has_intel_gpu() {
  for f in /sys/bus/pci/devices/*/vendor; do
    [ -r "$f" ] || continue
    if [ "$(cat "$f" 2>/dev/null || true)" = "0x8086" ]; then
      return 0
    fi
  done
  return 1
}

run_sudo() {
  if [ "$(id -u)" -eq 0 ]; then
    "$@"
  elif command -v sudo >/dev/null 2>&1; then
    sudo "$@"
  else
    die "Root privileges needed to install packages. Re-run as root or install dependencies manually."
  fi
}

install_deps() {
  if [ "$OS" = "darwin" ]; then
    ok "No external dependencies needed on macOS (native VideoToolbox)"
    return 0
  fi

  if [ "$SKIP_DEPS" = "1" ]; then
    info "Skipping dependency check (--no-deps)"
    return 0
  fi

  if has_linux_runtime; then
    ok "GStreamer, PipeWire, and Python bindings already installed"
    return 0
  fi

  if command -v apt-get >/dev/null 2>&1; then
    info "Installing GStreamer + PipeWire + PyGObject via apt..."
    run_sudo apt-get update -qq
    run_sudo apt-get install -y \
      gstreamer1.0-tools \
      gstreamer1.0-plugins-good \
      gstreamer1.0-plugins-bad \
      gstreamer1.0-plugins-ugly \
      gstreamer1.0-pipewire \
      python3-gi \
      gir1.2-gstreamer-1.0
    if has_intel_gpu; then
      run_sudo apt-get install -y intel-media-va-driver-non-free >/dev/null 2>&1 || \
        run_sudo apt-get install -y intel-media-va-driver >/dev/null 2>&1 || true
    fi
    ok "Installed Linux runtime dependencies"
  elif command -v dnf >/dev/null 2>&1; then
    info "Installing GStreamer + PipeWire + PyGObject via dnf..."
    run_sudo dnf install -y \
      gstreamer1 \
      gstreamer1-plugins-good \
      gstreamer1-plugins-bad-free \
      gstreamer1-plugins-ugly-free \
      gstreamer1-plugin-pipewire \
      python3-gobject
    if has_intel_gpu; then
      run_sudo dnf install -y intel-media-driver >/dev/null 2>&1 || true
    fi
    ok "Installed Linux runtime dependencies"
  elif command -v pacman >/dev/null 2>&1; then
    info "Installing GStreamer + PipeWire + PyGObject via pacman..."
    run_sudo pacman -Sy --needed --noconfirm \
      gstreamer \
      gst-plugins-good \
      gst-plugins-bad \
      gst-plugins-ugly \
      gst-plugin-pipewire \
      python-gobject
    if has_intel_gpu; then
      run_sudo pacman -S --needed --noconfirm intel-media-driver >/dev/null 2>&1 || true
    fi
    ok "Installed Linux runtime dependencies"
  elif command -v zypper >/dev/null 2>&1; then
    info "Installing GStreamer + PipeWire + PyGObject via zypper..."
    run_sudo zypper --non-interactive install \
      gstreamer \
      gstreamer-plugins-good \
      gstreamer-plugins-bad \
      gstreamer-plugins-ugly \
      pipewire-gstreamer \
      python3-gobject
    ok "Installed Linux runtime dependencies"
  else
    warn "Could not detect a supported package manager (apt, dnf, pacman, zypper)."
    warn "Install GStreamer 1.0 + PipeWire + PyGObject manually — see https://github.com/$REPO"
  fi
}

resolve_latest_version() {
  effective_url="$(curl -fsSLI -o /dev/null -w '%{url_effective}' "https://github.com/$REPO/releases/latest")"
  tag="${effective_url##*/}"
  if [ -z "$tag" ] || [ "$tag" = "latest" ] || [ "$tag" = "releases" ]; then
    die "Could not determine latest release version from GitHub"
  fi
  printf '%s' "$tag"
}

verify_checksum() {
  archive_name="$1"
  archive_path="$2"
  checksums_path="$3"

  expected="$(awk -v f="$archive_name" '$2 == f || $2 == "*" f { print tolower($1); exit }' "$checksums_path")"
  if ! printf '%s\n' "$expected" | grep -Eq '^[0-9a-f]{64}$'; then
    die "Invalid or missing SHA-256 checksum entry for $archive_name"
  fi

  if command -v sha256sum >/dev/null 2>&1; then
    actual="$(sha256sum "$archive_path" | awk '{ print tolower($1) }')"
  elif command -v shasum >/dev/null 2>&1; then
    actual="$(shasum -a 256 "$archive_path" | awk '{ print tolower($1) }')"
  elif command -v openssl >/dev/null 2>&1; then
    actual="$(openssl dgst -sha256 "$archive_path" | awk '{ print tolower($NF) }')"
  else
    die "No SHA-256 verification tool found (need sha256sum, shasum, or openssl)"
  fi

  if [ "$actual" != "$expected" ]; then
    die "Checksum mismatch for $archive_name (expected $expected, got $actual)"
  fi
}

ensure_path_hint() {
  case ":$PATH:" in
    *":$INSTALL_DIR:"*) return 0 ;;
  esac

  shell_name="$(basename "${SHELL:-sh}")"
  rc_file=""
  case "$shell_name" in
    zsh)  rc_file="$HOME/.zshrc" ;;
    bash) rc_file="$HOME/.bashrc" ;;
    *)    rc_file="$HOME/.profile" ;;
  esac

  if [ "$INSTALL_DIR" = "$HOME/.local/bin" ] && [ -n "$rc_file" ]; then
    if { [ ! -e "$rc_file" ] && [ -w "$(dirname "$rc_file")" ]; } || [ -w "$rc_file" ]; then
      if ! grep -Fq '.local/bin' "$rc_file" 2>/dev/null; then
        printf '\n# Added by deko installer\nexport PATH="$HOME/.local/bin:$PATH"\n' >>"$rc_file"
        ok "Added ~/.local/bin to $rc_file"
        warn "Restart your terminal (or run: source $rc_file)"
        return 0
      fi
    fi
  fi
  warn "$INSTALL_DIR is not in your PATH — add it to your shell profile."
}

main() {
  need_cmd curl
  need_cmd tar

  TMP_DIR="$(mktemp -d)"

  printf "\n  %s%sdeko%s  %sstream your screen to any browser%s\n" "$BOLD" "$CYAN" "$RESET" "$DIM" "$RESET"

  step "1/4" "Detecting system"
  raw_os="$(uname -s)"
  raw_arch="$(uname -m)"

  case "$raw_os" in
    Linux)  OS="linux" ;;
    Darwin) OS="darwin" ;;
    *)      die "Unsupported OS: $raw_os (use install.ps1 on Windows)" ;;
  esac

  case "$raw_arch" in
    x86_64|amd64)  ARCH="amd64" ;;
    arm64|aarch64) ARCH="arm64" ;;
    *)             die "Unsupported architecture: $raw_arch" ;;
  esac
  ok "Detected ${OS}/${ARCH}"

  step "2/4" "Checking runtime dependencies"
  install_deps

  step "3/4" "Downloading deko"
  if [ -z "$VERSION" ]; then
    VERSION="$(resolve_latest_version)"
  fi
  validate_version "$VERSION"

  archive="deko_${VERSION}_${OS}_${ARCH}.tar.gz"
  base_url="https://github.com/$REPO/releases/download/$VERSION"

  run_quiet "Downloading $archive" curl -fsSL "$base_url/$archive" -o "$TMP_DIR/$archive"
  run_quiet "Downloading checksums.txt" curl -fsSL "$base_url/checksums.txt" -o "$TMP_DIR/checksums.txt"
  verify_checksum "$archive" "$TMP_DIR/$archive" "$TMP_DIR/checksums.txt"
  ok "Checksum verified ($VERSION)"

  mkdir -p "$INSTALL_DIR"
  tar -xzf "$TMP_DIR/$archive" -C "$TMP_DIR"
  install -m 0755 "$TMP_DIR/deko" "$INSTALL_DIR/deko"

  if [ "$OS" = "darwin" ]; then
    xattr -d com.apple.quarantine "$INSTALL_DIR/deko" >/dev/null 2>&1 || true
    if command -v codesign >/dev/null 2>&1; then
      codesign --force --sign - "$INSTALL_DIR/deko" >/dev/null 2>&1 || true
    fi
  fi
  ok "Installed to $INSTALL_DIR/deko"

  step "4/4" "Finishing up"
  installed_ver="$("$INSTALL_DIR/deko" -version 2>/dev/null || echo "$VERSION")"
  ok "Verified $installed_ver"
  ensure_path_hint

  printf "\n  %s%sAll set!%s\n" "$BOLD" "$GREEN" "$RESET"
  printf "  Run %sdeko%s to start streaming, or %sdeko -test%s for a quick demo.\n" "$BOLD" "$RESET" "$BOLD" "$RESET"
  if [ "$OS" = "darwin" ]; then
    printf "  %sTip: macOS will ask for Screen Recording permission on first launch.%s\n" "$DIM" "$RESET"
  fi
  printf "\n"
}

main "$@"
