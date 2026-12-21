#!/usr/bin/env bash
#
# install.sh - Install Brick Sync (GUI) from GitHub releases
#
# Usage:
#   curl -fsSL https://raw.githubusercontent.com/webbite-io/brick-wails/main/build/linux/appimage/install.sh | bash
#   curl -fsSL https://raw.githubusercontent.com/webbite-io/brick-wails/main/build/linux/appimage/install.sh | bash -s -- --version 0.0.1
#   curl -fsSL https://raw.githubusercontent.com/webbite-io/brick-wails/main/build/linux/appimage/install.sh | bash -s -- --uninstall
#   build/linux/appimage/install.sh --tarball dist/brick-ui-1.2.3-linux-amd64.tar.gz
#
# Downloads the AppImage release tarball, installs it to ~/.local/bin and
# registers a desktop entry + icons. Re-running upgrades in place: every
# artifact lands on a fixed path, so repeat runs overwrite rather than
# accumulate, and stale entries from older layouts are pruned.
#
# It finishes by offering to (re)start the app, so an upgrade launched from the
# desktop app's own "Update" button lands the user back in the new version
# rather than leaving the old one running.
#
# Linux only — the GUI is a GTK4/WebKitGTK app shipped as an AppImage.
#

set -euo pipefail

# Configuration
APP_NAME="brick-ui"
DISPLAY_NAME="Brick Sync"
COMMENT="Tray companion for the Brick CLI"
# The app id Wails derives from the app Name in main.go; see write_desktop_entry.
WM_CLASS="org.wails.brick_sync"
GITHUB_REPO="webbite-io/brick-wails"
DEFAULT_INSTALL_DIR="$HOME/.local/bin"

# Desktop integration paths (XDG user dirs — no root required)
DATA_HOME="${XDG_DATA_HOME:-$HOME/.local/share}"
ICON_ROOT="$DATA_HOME/icons/hicolor"
DESKTOP_DIR="$DATA_HOME/applications"
DESKTOP_FILE="$DESKTOP_DIR/${APP_NAME}.desktop"
STATE_DIR="$DATA_HOME/$APP_NAME"
VERSION_FILE="$STATE_DIR/version"
# Written by the app's "Start at Login" setting, not by this script, but
# removed on --uninstall so login doesn't go looking for a deleted binary.
AUTOSTART_FILE="${XDG_CONFIG_HOME:-$HOME/.config}/autostart/${APP_NAME}.desktop"

# Icon sizes written into the hicolor theme. The shipped PNG is 1024x1024; we
# only resize when a resizer is present, otherwise the full-size file is
# installed once at FALLBACK_SIZE and the desktop scales it down.
ICON_SIZES=(32 48 64 128 256 512)
FALLBACK_SIZE=256

# Brick documents — the pointer files a Brick package syncs as, such as a
# Webbite Write .wdoc — open in the browser through the app (openfile.go).
# Their MIME types and icons come in the tarball's filetypes/ (from
# build/filetypes); a release from before they did leaves this step out.
MIME_PACKAGE="$DATA_HOME/mime/packages/webbite-brick.xml"
MIME_TYPES=(application/x-webbite-write-doc application/x-webbite-package)
# Each type's icon, by the name the MIME package gives it, from the file in
# filetypes/ of the same basename.
MIME_ICONS=(wdoc:application-x-webbite-write-doc webbite:application-x-webbite-package)

# Parse command line arguments
VERSION=""
TARBALL=""
PREFIX=""
FORCE=false
UNINSTALL=false
# ask | always | never — whether to (re)start the app once it's installed.
RESTART="ask"

while [[ $# -gt 0 ]]; do
  case $1 in
  --version)
    VERSION="$2"
    shift 2
    ;;
  --tarball)
    TARBALL="$2"
    shift 2
    ;;
  --prefix)
    PREFIX="$2"
    shift 2
    ;;
  --force)
    FORCE=true
    shift
    ;;
  --uninstall)
    UNINSTALL=true
    shift
    ;;
  --restart)
    RESTART="always"
    shift
    ;;
  --no-restart)
    RESTART="never"
    shift
    ;;
  --help)
    cat <<EOF
$DISPLAY_NAME - Installation Script

Usage:
  install.sh [options]

Options:
  --version VERSION    Install specific version (e.g., 0.0.1)
  --tarball FILE       Install from a local release tarball (\`make release\`)
                       instead of downloading one; always reinstalls
  --prefix PATH        Install to PATH (default: ~/.local/bin)
  --force              Reinstall even if already at the target version
  --restart            (Re)start the app afterwards without asking
  --no-restart         Leave any running instance alone
  --uninstall          Remove the app, icons, desktop entry and login entry
  --help               Show this help message

Examples:
  # Install (or upgrade to) the latest version
  ./install.sh

  # Install a specific version
  ./install.sh --version 0.0.1

  # One-line install from GitHub
  curl -fsSL https://raw.githubusercontent.com/$GITHUB_REPO/main/build/linux/appimage/install.sh | bash

  # Install a local build, without a GitHub release
  make release
  ./install.sh --tarball dist/brick-ui-*-linux-amd64.tar.gz

  # Remove it again
  ./install.sh --uninstall

EOF
    exit 0
    ;;
  *)
    echo "Unknown option: $1"
    echo "Run with --help for usage information"
    exit 1
    ;;
  esac
done

# Colors (only if terminal supports it)
if [ -t 1 ]; then
  COLOR_RESET='\033[0m'
  COLOR_BOLD='\033[1m'
  COLOR_GREEN='\033[32m'
  COLOR_BLUE='\033[34m'
  COLOR_RED='\033[31m'
  COLOR_YELLOW='\033[33m'
else
  COLOR_RESET=''
  COLOR_BOLD=''
  COLOR_GREEN=''
  COLOR_BLUE=''
  COLOR_RED=''
  COLOR_YELLOW=''
fi

# Utility functions
info() {
  echo -e "\n${COLOR_BOLD}${COLOR_BLUE}==>${COLOR_RESET} ${COLOR_BOLD}$*${COLOR_RESET}"
}

success() {
  echo -e "${COLOR_GREEN}✓${COLOR_RESET} $*"
}

error() {
  echo -e "${COLOR_RED}✗ Error:${COLOR_RESET} $*" >&2
}

warning() {
  echo -e "${COLOR_YELLOW}⚠${COLOR_RESET} $*"
}

die() {
  error "$*"
  exit 1
}

command_exists() {
  command -v "$1" >/dev/null 2>&1
}

# Cleanup function
TEMP_DIR=""
cleanup() {
  if [ -n "$TEMP_DIR" ] && [ -d "$TEMP_DIR" ]; then
    rm -rf "$TEMP_DIR"
  fi
}
trap cleanup EXIT INT TERM

check_prerequisites() {
  local missing=()

  command_exists curl || missing+=("curl")
  command_exists tar || missing+=("tar")

  if ! command_exists shasum && ! command_exists sha256sum; then
    missing+=("shasum or sha256sum")
  fi

  if [ ${#missing[@]} -gt 0 ]; then
    error "Missing required tools:"
    for tool in "${missing[@]}"; do
      echo "  - $tool"
    done
    exit 1
  fi
}

# The GUI is only released for Linux; a macOS/Windows user landing here should
# get a clear message rather than a 404 from the download step.
detect_os() {
  local os
  os="$(uname -s)"

  case "$os" in
  Linux*)
    echo "linux"
    ;;
  *)
    die "Unsupported operating system: $os ($DISPLAY_NAME is currently Linux-only)"
    ;;
  esac
}

detect_arch() {
  local arch
  arch="$(uname -m)"

  case "$arch" in
  x86_64)
    echo "amd64"
    ;;
  arm64 | aarch64)
    echo "arm64"
    ;;
  *)
    die "Unsupported architecture: $arch (supported: x86_64, arm64)"
    ;;
  esac
}

# The newest release with a tarball for this platform, rather than GitHub's
# latest release: macOS and Linux are released from different machines, so
# the latest release can hold only a DMG for a while, or for good. The list
# leaves out drafts; pre-releases are skipped by their version's "-"
# (1.2.0-rc.1), as the API's release list doesn't say which they are in a
# form grep can match up with the assets.
get_latest_version() {
  local os="$1" arch="$2"
  info "Fetching latest version from GitHub..." >&2

  local releases version
  releases=$(curl -fsSL -H "User-Agent: brick-ui-installer" "https://api.github.com/repos/$GITHUB_REPO/releases?per_page=20") ||
    die "Failed to fetch the release list from GitHub API"
  # Each asset's download URL carries its release's tag; keep the URLs of
  # this platform's tarballs whose file name matches the tag, newest first.
  version=$(printf '%s\n' "$releases" |
    grep -oE "/releases/download/[^/\"]+/${APP_NAME}-[^/\"]+-${os}-${arch}\.tar\.gz\"" |
    sed -nE "s#^/releases/download/([^/]+)/${APP_NAME}-(.+)-${os}-${arch}\.tar\.gz\"\$#\1 \2#p" |
    awk '$1 == $2 && $1 !~ /-/ { print $1 }' |
    head -n1 || true)

  if [ -z "$version" ]; then
    die "No $DISPLAY_NAME release for $os/$arch found on GitHub"
  fi

  echo "$version"
}

determine_install_dir() {
  local install_dir

  if [ -n "$PREFIX" ]; then
    install_dir="$PREFIX"
  else
    install_dir="$DEFAULT_INSTALL_DIR"
  fi

  echo "$install_dir"
}

# Remove desktop entries that point at our binary but live under a different
# filename than the one we manage. AppImageLauncher and similar helpers register
# their own `appimagekit-*.desktop` on first launch, which would otherwise leave
# the user with two identical launcher tiles after an upgrade.
prune_duplicate_desktop_entries() {
  local keep="$1"
  local binary_path="$2"

  [ -d "$DESKTOP_DIR" ] || return 0

  local entry
  for entry in "$DESKTOP_DIR"/*.desktop; do
    [ -e "$entry" ] || continue
    [ "$entry" = "$keep" ] && continue

    # Match either the exact installed path or any AppImage named after us,
    # so entries left by a previous --prefix still get cleaned up.
    if grep -qE "^Exec=.*(${binary_path//\//\\/}|${APP_NAME}(\.AppImage)?)( |$)" "$entry" 2>/dev/null; then
      rm -f "$entry"
      success "Removed duplicate desktop entry $(basename "$entry")"
    fi
  done
}

refresh_desktop_caches() {
  if command_exists update-desktop-database; then
    update-desktop-database "$DESKTOP_DIR" >/dev/null 2>&1 || true
  fi
  if command_exists gtk-update-icon-cache; then
    gtk-update-icon-cache -f -t "$ICON_ROOT" >/dev/null 2>&1 || true
  fi
}

install_icons() {
  local source_icon="$1"

  local resizer=""
  if command_exists magick; then
    resizer="magick"
  elif command_exists convert; then
    resizer="convert"
  fi

  local size dir
  if [ -n "$resizer" ]; then
    for size in "${ICON_SIZES[@]}"; do
      dir="$ICON_ROOT/${size}x${size}/apps"
      mkdir -p "$dir"
      "$resizer" "$source_icon" -resize "${size}x${size}" "$dir/${APP_NAME}.png" 2>/dev/null ||
        cp "$source_icon" "$dir/${APP_NAME}.png"
    done
    success "Installed icons (${ICON_SIZES[*]}) to $ICON_ROOT"
  else
    dir="$ICON_ROOT/${FALLBACK_SIZE}x${FALLBACK_SIZE}/apps"
    mkdir -p "$dir"
    cp "$source_icon" "$dir/${APP_NAME}.png"
    success "Installed icon to $dir/${APP_NAME}.png"
  fi
}

# Registers the Brick document types: their MIME types, their icons, and
# Brick as what opens them. The desktop entry lists them in MimeType=.
install_file_types() {
  local src="$APP_NAME/filetypes"
  [ -f "$src/webbite-brick.xml" ] || return 0

  mkdir -p "$(dirname "$MIME_PACKAGE")"
  cp "$src/webbite-brick.xml" "$MIME_PACKAGE"

  local pair file name
  for pair in "${MIME_ICONS[@]}"; do
    file="${pair%%:*}"
    name="${pair#*:}"
    if [ -f "$src/$file.svg" ]; then
      mkdir -p "$ICON_ROOT/scalable/mimetypes"
      cp "$src/$file.svg" "$ICON_ROOT/scalable/mimetypes/$name.svg"
    fi
    if [ -f "$src/$file.png" ]; then
      mkdir -p "$ICON_ROOT/256x256/mimetypes"
      cp "$src/$file.png" "$ICON_ROOT/256x256/mimetypes/$name.png"
    fi
  done

  if command_exists update-mime-database; then
    update-mime-database "$DATA_HOME/mime" >/dev/null 2>&1 || true
  fi
  success "Registered Brick documents (.wdoc, .webbite)"
}

# Makes Brick what opens Brick documents, once its desktop entry is in place.
set_default_file_handler() {
  [ -f "$MIME_PACKAGE" ] || return 0
  command_exists xdg-mime || return 0
  local type
  for type in "${MIME_TYPES[@]}"; do
    xdg-mime default "${APP_NAME}.desktop" "$type" >/dev/null 2>&1 || true
  done
}

remove_file_types() {
  local removed=0 pair name f
  if [ -e "$MIME_PACKAGE" ]; then
    rm -f "$MIME_PACKAGE"
    removed=1
    if command_exists update-mime-database; then
      update-mime-database "$DATA_HOME/mime" >/dev/null 2>&1 || true
    fi
  fi
  for pair in "${MIME_ICONS[@]}"; do
    name="${pair#*:}"
    for f in "$ICON_ROOT/scalable/mimetypes/$name.svg" "$ICON_ROOT/256x256/mimetypes/$name.png"; do
      if [ -e "$f" ]; then
        rm -f "$f"
        removed=1
      fi
    done
  done
  if [ "$removed" -eq 1 ]; then
    success "Unregistered Brick documents"
  fi
}

write_desktop_entry() {
  local binary_path="$1"
  local version="$2"

  mkdir -p "$DESKTOP_DIR"

  # Exec uses the absolute installed path rather than a bare command name:
  # desktop sessions don't source your shell rc, so ~/.local/bin is frequently
  # absent from the launcher's PATH even when it's in your terminal's.
  # StartupWMClass matches the app id Wails sets — "org.wails." plus the
  # lowercased, underscored app Name from main.go ("Brick Sync") — so the
  # running window groups under this entry, with its name and icon, instead of
  # showing up in the switcher as a bare "org.wails.brick_sync".
  # %f hands a Brick document opened from the file manager to the app, and
  # MimeType says which ones it opens (see install_file_types).
  local mime_line=""
  if [ -f "$MIME_PACKAGE" ]; then
    mime_line="MimeType=$(printf '%s;' "${MIME_TYPES[@]}")"
  fi
  cat >"$DESKTOP_FILE" <<EOF
[Desktop Entry]
Type=Application
Version=1.0
Name=$DISPLAY_NAME
Comment=$COMMENT
Exec=$binary_path %f
Icon=$APP_NAME
Categories=Network;FileTransfer;
Keywords=brick;sync;backup;webbite;
Terminal=false
StartupNotify=true
StartupWMClass=$WM_CLASS
X-AppImage-Version=$version
${mime_line}
EOF
  chmod 644 "$DESKTOP_FILE"
  success "Registered desktop entry at $DESKTOP_FILE"
}

# The checksum is published next to the tarball as <tarball>.sha256; releases
# up to 1.0.5 have a SHA256SUMS instead, listing every tarball in the release.
# Verifies a local tarball against the <tarball>.sha256 `make release` writes
# next to it, when there is one.
verify_local() {
  local tarball="$1"
  if [ ! -f "$tarball.sha256" ]; then
    warning "No $(basename "$tarball").sha256 next to it — skipping checksum verification"
    return 0
  fi
  local expected actual
  expected=$(awk '{print $1; exit}' "$tarball.sha256")
  if command_exists sha256sum; then
    actual=$(sha256sum "$tarball" | awk '{print $1}')
  else
    actual=$(shasum -a 256 "$tarball" | awk '{print $1}')
  fi
  if [ "$expected" != "$actual" ]; then
    die "Checksum verification failed!
Expected: $expected
Actual:   $actual"
  fi
  success "Checksum verified"
}

download_and_verify() {
  local url="$1"
  local archive_name="$2"
  local legacy_sums_url="$3"

  if ! curl -fsSL --progress-bar "$url" -o "$archive_name"; then
    die "Failed to download $url

If this version exists, check https://github.com/$GITHUB_REPO/releases"
  fi
  success "Downloaded $archive_name"

  if ! curl -fsSL "$url.sha256" -o checksums 2>/dev/null &&
    ! curl -fsSL "$legacy_sums_url" -o checksums 2>/dev/null; then
    warning "No checksum published for this release — skipping checksum verification"
    return 0
  fi

  local expected_checksum
  expected_checksum=$(grep -F "$archive_name" checksums | awk '{print $1}')

  if [ -z "$expected_checksum" ]; then
    warning "$archive_name not listed in the release's checksums — skipping checksum verification"
    return 0
  fi

  local actual_checksum
  if command_exists sha256sum; then
    actual_checksum=$(sha256sum "$archive_name" | awk '{print $1}')
  else
    actual_checksum=$(shasum -a 256 "$archive_name" | awk '{print $1}')
  fi

  if [ "$expected_checksum" != "$actual_checksum" ]; then
    die "Checksum verification failed!
Expected: $expected_checksum
Actual:   $actual_checksum"
  fi
  success "Checksum verified"
}

extract_archive() {
  local archive_name="$1"

  tar -xzf "$archive_name"
  if [ ! -f "$APP_NAME/${APP_NAME}.AppImage" ]; then
    die "AppImage not found in archive"
  fi
  if [ ! -f "$APP_NAME/${APP_NAME}.png" ]; then
    die "Icon not found in archive"
  fi
}

install_appimage() {
  local install_dir="$1"
  local target="$install_dir/$APP_NAME"

  mkdir -p "$install_dir" || die "Could not create $install_dir"
  [ -w "$install_dir" ] || die "$install_dir is not writable"

  # Overwriting a running AppImage in place would pull the mounted image out
  # from under the running process, so unlink first — the kernel keeps the old
  # inode alive until that process exits.
  rm -f "$target"
  cp "$APP_NAME/${APP_NAME}.AppImage" "$target"
  chmod +x "$target"
  success "Installed $target"
}

record_version() {
  mkdir -p "$STATE_DIR"
  echo "$1" >"$VERSION_FILE"
}

installed_version() {
  [ -f "$VERSION_FILE" ] && cat "$VERSION_FILE" 2>/dev/null || echo ""
}

# AppImages mount themselves with FUSE 2. Distros increasingly ship only FUSE 3,
# where the AppImage aborts with a dlopen error for libfuse.so.2. Surface that
# up front instead of letting it fail on first launch.
check_fuse() {
  command_exists ldconfig || return 0
  ldconfig -p 2>/dev/null | grep -q 'libfuse\.so\.2' && return 0

  warning "libfuse.so.2 was not found — AppImages need it in order to run."
  echo "  Install it with one of:"
  echo "    Debian/Ubuntu:  sudo apt install libfuse2"
  echo "    Fedora:         sudo dnf install fuse-libs"
  echo "    Arch:           sudo pacman -S fuse2"
  echo "  Or run without FUSE: $APP_NAME --appimage-extract-and-run"
}

check_path() {
  local install_dir="$1"

  if echo ":${PATH}:" | grep -q ":${install_dir}:"; then
    return 0
  fi

  warning "$install_dir is not in your PATH, so the '$APP_NAME' command won't resolve."
  echo "  Add it for bash/zsh:  echo 'export PATH=\"$install_dir:\$PATH\"' >> ~/.profile"
  echo "  Add it for fish:      fish_add_path $install_dir"
  echo "  (The applications-menu entry works regardless — it uses an absolute path.)"
}

uninstall() {
  info "Removing $DISPLAY_NAME..."

  local install_dir
  install_dir=$(determine_install_dir)
  local target="$install_dir/$APP_NAME"
  local removed=0

  if [ -e "$target" ]; then
    rm -f "$target"
    success "Removed $target"
    removed=1
  fi

  # Remove our own entry first, so the sweep below only ever reports entries
  # that really are strays from another installer or an older layout.
  if [ -e "$DESKTOP_FILE" ]; then
    rm -f "$DESKTOP_FILE"
    success "Removed $DESKTOP_FILE"
    removed=1
  fi

  prune_duplicate_desktop_entries "" "$target"

  if [ -e "$AUTOSTART_FILE" ]; then
    rm -f "$AUTOSTART_FILE"
    success "Removed $AUTOSTART_FILE"
    removed=1
  fi

  local size icon
  for size in "${ICON_SIZES[@]}"; do
    icon="$ICON_ROOT/${size}x${size}/apps/${APP_NAME}.png"
    if [ -e "$icon" ]; then
      rm -f "$icon"
      removed=1
    fi
  done
  if [ "$removed" -eq 1 ]; then
    success "Removed icons from $ICON_ROOT"
  fi

  remove_file_types

  rm -rf "$STATE_DIR"
  refresh_desktop_caches

  echo ""
  if [ "$removed" -eq 0 ]; then
    warning "Nothing to remove — $DISPLAY_NAME doesn't appear to be installed."
  else
    success "$DISPLAY_NAME removed"
    echo ""
    echo "Your settings and credentials in ~/.config/brick were left untouched."
    echo "That directory is shared with the brick CLI, so removing it would sign"
    echo "you out of both — delete it by hand only if you want a clean slate."
  fi
}

# PIDs of every running instance. Matched on the executable name rather than a
# command-line substring: `pkill -f brick-ui` would also match this installer's
# own shell when it was started from a path containing the name, and the
# AppImage re-execs itself from its FUSE mount, so both the outer and the inner
# process answer to the same name and both need the signal.
app_pids() {
  if command_exists pgrep; then
    pgrep -x "$APP_NAME" 2>/dev/null || true
  else
    ps -eo pid=,comm= 2>/dev/null | awk -v name="$APP_NAME" '$2 == name { print $1 }' || true
  fi
}

# Ask the running instance to quit and wait for it to go. The new AppImage is
# already on disk by this point — the old process keeps running off the
# unlinked inode — but it has to be gone before the replacement starts, or the
# two fight over the same tray icon and sync state.
stop_running_app() {
  local pids
  pids=$(app_pids)
  [ -n "$pids" ] || return 0

  echo "  Stopping the running instance..."
  # Unquoted on purpose: one signal per PID.
  # shellcheck disable=SC2086
  kill $pids 2>/dev/null || true

  local waited=0
  while [ "$waited" -lt 100 ]; do
    [ -n "$(app_pids)" ] || return 0
    sleep 0.1
    waited=$((waited + 1))
  done

  warning "The old instance didn't exit within 10s — forcing it."
  # shellcheck disable=SC2086
  kill -9 $(app_pids) 2>/dev/null || true
  sleep 0.5
}

# Start the app in its own session, so it survives this terminal closing (which
# is the very next thing we do). nohup covers the rare box without util-linux.
launch_app() {
  local target="$1"

  if command_exists setsid; then
    setsid "$target" >/dev/null 2>&1 </dev/null &
  else
    nohup "$target" >/dev/null 2>&1 </dev/null &
  fi
  disown 2>/dev/null || true
}

# Read a yes/no answer, defaulting to yes. Stdin is the curl pipe when the
# script is run the documented way, so the answer has to come from /dev/tty —
# and where there's no tty at all (CI, a hook, a headless upgrade) we don't ask.
confirm() {
  local prompt="$1" answer

  # Opened rather than just tested with -r: /dev/tty is present and readable by
  # its permission bits even where there's no controlling terminal behind it,
  # and reading it then fails noisily instead of being skipped.
  # (The braces matter: `exec 2>/dev/null 3<>…` would silence this shell's
  # stderr for good, and putting the redirect after the open reports the
  # failure before it takes effect.)
  if ! { exec 3<>/dev/tty; } 2>/dev/null; then
    return 1
  fi

  printf '%s' "$prompt" >&3
  if ! read -r answer <&3; then
    exec 3>&-
    return 1
  fi
  exec 3>&-

  case "$answer" in
  "" | [Yy] | [Yy][Ee][Ss]) return 0 ;;
  *) return 1 ;;
  esac
}

# Close the window we were launched into — but only when that window exists
# solely to run us. The desktop app's "Update" button spawns
# `bash -c '<installer>; read -n1 …'`, and leaving that behind after a
# successful restart is litter the user has to dismiss. A terminal the user
# opened themselves is theirs, so it stays.
close_terminal() {
  command_exists ps || return 0

  # A session leader's PID is the session ID, so this names the process the
  # terminal actually started.
  local sid
  sid=$(ps -o sid= -p $$ 2>/dev/null | tr -d ' ')
  [ -n "$sid" ] || return 0
  [ "$sid" != "1" ] && [ "$sid" != "$$" ] || return 0

  # An interactive shell's argv is just the shell (often "-bash"); a one-shot
  # wrapper carries the command it was handed. Only the latter is ours to close.
  local leader
  leader=$(ps -o args= -p "$sid" 2>/dev/null || echo "")
  case "$leader" in
  *" -c "*) ;;
  *) return 0 ;;
  esac

  echo "Closing this window..."
  # SIGHUP rather than TERM: it's what a closing terminal sends anyway, and a
  # shell acts on it even while it's ignoring TERM.
  kill -HUP "$sid" 2>/dev/null || true
}

maybe_restart() {
  local target="$1"

  [ "$RESTART" != "never" ] || return 0

  local running=0
  if [ -n "$(app_pids)" ]; then
    running=1
  fi

  if [ "$RESTART" != "always" ]; then
    local question="Do you want to start $DISPLAY_NAME? (Y/n): "
    if [ "$running" -eq 1 ]; then
      question="Do you want to restart $DISPLAY_NAME? (Y/n): "
    fi
    echo ""
    confirm "$question" || return 0
  fi

  if [ "$running" -eq 1 ]; then
    stop_running_app
  fi
  launch_app "$target"
  success "$DISPLAY_NAME $VERSION is running"

  close_terminal
}

main() {
  if [ "$UNINSTALL" = true ]; then
    uninstall
    exit 0
  fi

  info "$DISPLAY_NAME - Installation Script"

  check_prerequisites

  local os arch
  os=$(detect_os)
  arch=$(detect_arch)
  echo "Detected platform: $os/$arch"

  if [ -n "$TARBALL" ]; then
    # Resolved now: the install runs from a temporary directory.
    [ -f "$TARBALL" ] || die "No such tarball: $TARBALL"
    TARBALL="$(cd "$(dirname "$TARBALL")" && pwd)/$(basename "$TARBALL")"
    # The version is in the name `make release` gives it,
    # brick-ui-<version>-linux-<arch>.tar.gz, unless --version says otherwise.
    if [ -z "$VERSION" ]; then
      VERSION=$(basename "$TARBALL" | sed -nE "s/^${APP_NAME}-(.+)-linux-[^-]+\.tar\.gz\$/\1/p")
      [ -n "$VERSION" ] || die "Can't tell the version from $(basename "$TARBALL"); pass --version"
    fi
    # A local build is installed to be tried out, so even at the same
    # version it replaces what's there.
    FORCE=true
  elif [ -z "$VERSION" ]; then
    VERSION=$(get_latest_version "$os" "$arch")
  fi

  local current
  current=$(installed_version)
  if [ -n "$current" ] && [ "$current" = "$VERSION" ] && [ "$FORCE" != true ]; then
    echo ""
    success "$DISPLAY_NAME $VERSION is already installed — nothing to do."
    echo "  Reinstall anyway with: --force"
    exit 0
  fi

  local install_dir
  install_dir=$(determine_install_dir)
  echo "Install directory: $install_dir"

  if [ -n "$current" ]; then
    info "Upgrading $current -> $VERSION"
  fi

  local archive_name="${APP_NAME}-${VERSION}-${os}-${arch}.tar.gz"
  local base_url="https://github.com/${GITHUB_REPO}/releases/download/${VERSION}"

  TEMP_DIR=$(mktemp -d)
  cd "$TEMP_DIR"

  if [ -n "$TARBALL" ]; then
    info "Installing from $TARBALL..."
    verify_local "$TARBALL"
    archive_name="$TARBALL"
  else
    info "Downloading from GitHub releases..."
    download_and_verify "$base_url/$archive_name" "$archive_name" "$base_url/SHA256SUMS"
  fi
  extract_archive "$archive_name"

  info "Installing $DISPLAY_NAME $VERSION:"
  install_appimage "$install_dir"
  install_icons "$APP_NAME/${APP_NAME}.png"
  install_file_types
  # Prune before writing ours, so a stale entry sharing our filename can't be
  # deleted after we've just written it.
  prune_duplicate_desktop_entries "$DESKTOP_FILE" "$install_dir/$APP_NAME"
  write_desktop_entry "$install_dir/$APP_NAME" "$VERSION"
  record_version "$VERSION"
  refresh_desktop_caches
  set_default_file_handler

  echo ""
  success "Installation complete!"
  echo ""

  check_fuse
  check_path "$install_dir"

  echo ""
  echo "Launch $DISPLAY_NAME from your applications menu, or run:"
  echo "  $APP_NAME"

  maybe_restart "$install_dir/$APP_NAME"
  echo ""
}

main
