# Brick Sync (Wails) Makefile
# Thin `make` wrapper around the wails3/Task build system, mirroring the
# target names used in ../webbite-brick-cli/Makefile for a familiar
# workflow across both repos.
#
# Unlike brick-cli (a plain Go CLI that cross-compiles trivially), this is a
# native GUI app, so there is no build-all. Linux and macOS builds use CGO
# (GTK4/WebKitGTK and Objective-C respectively) and only work on that OS.
# Windows is the exception: its webview is reached through pure-Go
# go-winloader, so `make build-windows-prod` cross-compiles from any host (see
# the "Windows cross-compilation" block below). `release` produces the
# artifact of the OS it runs on — the AppImage tarball on Linux, a notarized
# DMG plus Sparkle appcast on macOS — and Windows packaging isn't wired into
# it. See README.md's "Packaging" section.

APP_NAME := brick-ui
BIN_DIR := bin
# The macOS bundle is named for display, as macOS shows an app by its bundle's
# file name; keep in step with BUNDLE_NAME in build/darwin/Taskfile.yml.
MAC_BUNDLE := Brick Sync.app
DIST_DIR := dist

# Release artifacts are named after the Go arch (amd64/arm64) to match
# brick-cli's tarballs.
GOARCH := $(shell go env GOARCH 2>/dev/null || echo amd64)

# Host OS. The app is a native GUI (CGO + per-OS webview/tray libraries), so
# prerequisites, the install location and the packages produced all differ
# per OS; the targets below branch on this.
UNAME_S := $(shell uname -s)
ifeq ($(UNAME_S),Darwin)
HOST_OS := darwin
else ifeq ($(UNAME_S),Linux)
HOST_OS := linux
else
HOST_OS := $(UNAME_S)
endif

# Production builds bake ACC_API_URL, STORAGE_API_URL, OAUTH_* and
# STORAGE_*_URL in at compile time (see BRICK_LDFLAGS in Taskfile.yml and the
# Default* vars in main.go). Like brick-cli, load them from .env.prod when it
# exists (gitignored); CI sets them as real env vars instead. Dev builds
# (make dev / build-dev) don't bake anything and read .env.local at runtime.
#
# They are only exported for the production targets (target-specific exports
# below): exporting them globally would hand `make dev` *empty* env vars when
# there's no .env.prod, which would hide the values in .env.local.
-include .env.prod

# Pin the wails3 CLI to the exact version this module depends on (go.mod),
# rather than `go install .../wails3@latest`, so the CLI never drifts ahead
# of what the app is actually built against.
WAILS_VERSION := $(shell awk '/github.com\/wailsapp\/wails\/v3 /{print $$3; exit}' go.mod)

# `go install` drops wails3 in $(go env GOPATH)/bin, which isn't on PATH by
# default (notably in a fresh macOS shell). Prefer the one on PATH, and fall
# back to GOPATH/bin so `make dev`/`make build` work either way; `make setup`
# prints a hint when only the fallback is usable.
GOBIN_DIR := $(shell go env GOBIN 2>/dev/null)
ifeq ($(GOBIN_DIR),)
GOBIN_DIR := $(shell go env GOPATH 2>/dev/null)/bin
endif
WAILS3 := $(shell command -v wails3 2>/dev/null || echo $(GOBIN_DIR)/wails3)

# Node version required by the frontend toolchain (Vite: ^20.19 || >=22.12).
# Checked by `make doctor` — the macOS system Node is often far older.
NODE_VERSION_CHECK := const [a,b]=process.versions.node.split('.').map(Number); \
	process.exit(((a==20&&b>=19)||(a==22&&b>=12)||a>=23)?0:1)

# Extract version from git tag (strip 'v' prefix), fallback to "dev":
#   on an exact tag   v1.2.3      -> 1.2.3
#   ahead of a tag    v1.2.3-4-g… -> 1.2.3-abc1234
#   no tags at all                -> dev
# The `|| echo dev` fallback has to key off the captured value rather than the
# exit status of the pipeline: `git describe ... | sed` exits 0 even when git
# failed and produced nothing, which otherwise yields an empty VERSION and
# artifact names like brick-ui--linux-amd64.tar.gz.
VERSION := $(shell \
	v=$$(git describe --tags --exact-match 2>/dev/null) || \
	v=$$(git describe --tags 2>/dev/null | sed 's/-[0-9]\+-g/-/'); \
	v=$$(echo "$$v" | sed 's/^v//'); \
	echo "$${v:-dev}")

# Colors for output
COLOR_RESET := \033[0m
COLOR_BOLD := \033[1m
COLOR_GREEN := \033[32m
COLOR_BLUE := \033[34m
COLOR_YELLOW := \033[33m

# System packages needed to build/run a Wails v3 GUI app with a system tray
# on Debian/Ubuntu. GTK4/WebKitGTK 6.0 is this project's default target (see
# build/linux/nfpm/nfpm.yaml); GTK3/webkit2gtk-4.1 is only needed if built
# with `-tags gtk3` (legacy, unused here). Printed by `make doctor`, never
# installed automatically.
LINUX_APT_DEPS := build-essential pkg-config libgtk-4-dev libwebkitgtk-6.0-dev libayatana-appindicator3-dev

# macOS needs no third-party libraries: the webview (WKWebView) and the tray
# (NSStatusItem) are system frameworks. All it needs is the Xcode command
# line tools for clang/the SDK, since the build is CGO. Builds target
# macOS 13+, the oldest Go 1.27 supports (see build/darwin/Taskfile.yml).

# Webfonts for `make fonts`. Bunny serves woff2 only to browser-like agents.
FONTS_URL := https://fonts.bunny.net/css?family=inter:400,500,600|roboto-condensed:700&display=swap
FONTS_UA := Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120 Safari/537.36

.PHONY: all setup doctor dev build build-dev build-prod build-windows-dev build-windows-prod package-windows-msix package-windows-installer check-release-env run release release-to-github publish-sparkle-rn clean install sparkle-keys version help test test-go test-frontend test-integration test-all fonts

# Default target
all: build-prod

# Check that the tools/libraries needed to build are present (no installs).
# The native-GUI prerequisites differ per OS: GTK4/WebKitGTK/AppIndicator dev
# packages on Linux, just the Xcode command line tools on macOS.
doctor:
	@echo "$(COLOR_BOLD)$(COLOR_BLUE)Checking build prerequisites ($(HOST_OS))...$(COLOR_RESET)"
	@ok=1; \
	command -v go >/dev/null 2>&1 && echo "  [ok] go: $$(go version)" || { echo "  [missing] go — https://go.dev/dl/"; ok=0; }; \
	if command -v node >/dev/null 2>&1; then \
		if node -e "$(NODE_VERSION_CHECK)" 2>/dev/null; then \
			echo "  [ok] node: $$(node --version)"; \
		else \
			echo "  [too old] node: $$(node --version) — Vite needs ^20.19 or >=22.12"; ok=0; \
		fi; \
	else \
		echo "  [missing] node — https://nodejs.org/en/download/"; ok=0; \
	fi; \
	command -v npm >/dev/null 2>&1 && echo "  [ok] npm: $$(npm --version)" || { echo "  [missing] npm (bundled with Node.js)"; ok=0; }; \
	if [ -x "$(WAILS3)" ] || command -v wails3 >/dev/null 2>&1; then \
		echo "  [ok] wails3: $$($(WAILS3) version 2>&1 || echo installed) ($(WAILS3))"; \
		command -v wails3 >/dev/null 2>&1 || echo "       note: not on PATH — add $(GOBIN_DIR) to it (the targets here use the full path)"; \
	else \
		echo "  [missing] wails3 — run 'make setup' (installs via go install)"; ok=0; \
	fi; \
	command -v task >/dev/null 2>&1 && echo "  [ok] task: $$(task --version)" || echo "  [missing] task — https://taskfile.dev/installation/ (wails3 shells out to it)"; \
	if [ "$(HOST_OS)" = "darwin" ]; then \
		xcode-select -p >/dev/null 2>&1 && echo "  [ok] Xcode command line tools: $$(xcode-select -p)" || { echo "  [missing] Xcode command line tools"; ok=0; }; \
		command -v clang >/dev/null 2>&1 && echo "  [ok] clang: $$(clang --version | head -1)" || { echo "  [missing] clang"; ok=0; }; \
	elif [ "$(HOST_OS)" = "linux" ]; then \
		if command -v pkg-config >/dev/null 2>&1; then \
			for lib in gtk4 webkitgtk-6.0 ayatana-appindicator3-0.1; do \
				pkg-config --exists $$lib 2>/dev/null && echo "  [ok] $$lib" || { echo "  [missing] $$lib"; ok=0; }; \
			done; \
		else \
			echo "  [missing] pkg-config"; ok=0; \
		fi; \
	fi; \
	if [ $$ok -ne 1 ]; then \
		echo ""; \
		if [ "$(HOST_OS)" = "darwin" ]; then \
			echo "$(COLOR_YELLOW)On macOS, install the missing pieces with:$(COLOR_RESET)"; \
			echo "  xcode-select --install        # compiler + SDK (CGO build)"; \
			echo "  brew install node             # or download from https://nodejs.org/en/download/"; \
		else \
			echo "$(COLOR_YELLOW)On Debian/Ubuntu, install missing system libraries with:$(COLOR_RESET)"; \
			echo "  sudo apt install $(LINUX_APT_DEPS)"; \
			echo "Then install Node.js (https://nodejs.org/en/download/) if missing."; \
		fi; \
	else \
		echo ""; \
		echo "$(COLOR_GREEN)✓ All prerequisites found$(COLOR_RESET)"; \
	fi

# Install the wails3 CLI (if missing) and frontend dependencies.
# The native toolchain has to be in place first, so the failure is a clear
# message rather than a confusing one from deep inside a build:
# on Linux `go install`ing wails3 shells out to pkg-config (without the
# GTK/WebKit headers it dies with "pkg-config: executable file not found"),
# and on macOS the CGO build needs the Xcode command line tools.
setup:
ifeq ($(HOST_OS),linux)
	@if ! command -v pkg-config >/dev/null 2>&1 || ! pkg-config --exists gtk4 webkitgtk-6.0 ayatana-appindicator3-0.1 2>/dev/null; then \
		echo "$(COLOR_YELLOW)Missing system libraries required to build wails3.$(COLOR_RESET)"; \
		echo "On Debian/Ubuntu, install them first with:"; \
		echo "  sudo apt install $(LINUX_APT_DEPS)"; \
		echo "Then re-run 'make setup'."; \
		exit 1; \
	fi
endif
ifeq ($(HOST_OS),darwin)
	@if ! xcode-select -p >/dev/null 2>&1; then \
		echo "$(COLOR_YELLOW)The Xcode command line tools are required to build (CGO).$(COLOR_RESET)"; \
		echo "Install them first with:"; \
		echo "  xcode-select --install"; \
		echo "Then re-run 'make setup'."; \
		exit 1; \
	fi
	@if command -v node >/dev/null 2>&1 && ! node -e "$(NODE_VERSION_CHECK)" 2>/dev/null; then \
		echo "$(COLOR_YELLOW)Node $$(node --version) is too old for the frontend toolchain (Vite needs ^20.19 or >=22.12).$(COLOR_RESET)"; \
		echo "macOS often has an old Node from a system-wide installer ahead of a newer one on PATH."; \
		echo "Install a current Node (brew install node, or https://nodejs.org/en/download/) and re-run 'make setup'."; \
		exit 1; \
	fi
endif
	@echo "$(COLOR_BOLD)$(COLOR_BLUE)Installing wails3 CLI v$(WAILS_VERSION) (pinned to go.mod)...$(COLOR_RESET)"
	@go install github.com/wailsapp/wails/v3/cmd/wails3@$(WAILS_VERSION)
	@echo "$(COLOR_BOLD)$(COLOR_BLUE)Installing frontend dependencies...$(COLOR_RESET)"
	@cd frontend && npm install
	@echo "$(COLOR_GREEN)✓ Setup complete$(COLOR_RESET) (run 'make doctor' to check system libraries)"
	@command -v wails3 >/dev/null 2>&1 || { \
		echo ""; \
		echo "$(COLOR_YELLOW)Note:$(COLOR_RESET) wails3 was installed to $(GOBIN_DIR), which is not on your PATH."; \
		echo "The targets in this Makefile call it by full path, but to run it yourself add:"; \
		echo "  export PATH=\"$(GOBIN_DIR):$$PATH\"        # fish: fish_add_path -g $(GOBIN_DIR)"; \
	}

# Run with hot reload (frontend + backend), like brick-cli's `make dev`.
dev:
	$(WAILS3) dev

# Development build: unstripped, faster iteration, matches brick-cli's build-dev.
build-dev:
	@echo "$(COLOR_BOLD)$(COLOR_BLUE)Building $(APP_NAME) v$(VERSION) (dev)...$(COLOR_RESET)"
	$(WAILS3) task build DEV=true
	@echo "$(COLOR_GREEN)✓ Build complete: $(BIN_DIR)/$(APP_NAME)$(COLOR_RESET)"

# Production build: stripped, trimmed, -tags production, with the values
# from .env.prod (or the environment) baked in. BUILD_TASK is the Task that
# builds it: the host's own arch by default, while the macOS release sets it
# to the universal (x86_64 + arm64) build.
BUILD_TASK := build
build-prod build-windows-prod package-windows-msix package-windows-installer: export ACC_API_URL := $(ACC_API_URL)
build-prod build-windows-prod package-windows-msix package-windows-installer: export STORAGE_API_URL := $(STORAGE_API_URL)
build-prod build-windows-prod package-windows-msix package-windows-installer: export OAUTH_CLIENT_ID := $(OAUTH_CLIENT_ID)
build-prod build-windows-prod package-windows-msix package-windows-installer: export OAUTH_SCOPES := $(OAUTH_SCOPES)
build-prod build-windows-prod package-windows-msix package-windows-installer: export OAUTH_CALLBACK_URL := $(OAUTH_CALLBACK_URL)
build-prod build-windows-prod package-windows-msix package-windows-installer: export WEB_OAUTH_CLIENT_ID := $(WEB_OAUTH_CLIENT_ID)
build-prod build-windows-prod package-windows-msix package-windows-installer: export STORAGE_WEB_URL := $(STORAGE_WEB_URL)
build-prod build-windows-prod package-windows-msix package-windows-installer: export STORAGE_HELP_URL := $(STORAGE_HELP_URL)
build-prod: check-release-env
	@echo "$(COLOR_BOLD)$(COLOR_BLUE)Building $(APP_NAME) v$(VERSION) (production)...$(COLOR_RESET)"
	$(WAILS3) task $(BUILD_TASK)
	@echo "$(COLOR_GREEN)✓ Build complete: $(BIN_DIR)/$(APP_NAME)$(COLOR_RESET)"

build: build-prod

# --- Windows cross-compilation ---
#
# Windows is the one target that builds from a non-Windows host. The Linux
# backend needs GTK4/WebKitGTK through CGO and macOS needs Objective-C, but
# Wails reaches WebView2 through pure-Go go-winloader (see go-winloader and
# wails/webview2 in go.mod), so CGO_ENABLED=0 is enough — no mingw or Zig
# toolchain, and no Docker. Exporting GOOS makes the root Taskfile dispatch to
# build/windows/Taskfile.yml, which cross-compiles with plain `go build` and
# links the icon/manifest resources in via a generated .syso.
#
# Set WIN_ARCH=arm64 for Windows on ARM; the default targets amd64 regardless
# of the host arch, since that's what the overwhelming majority of Windows
# machines run.
#
# Two things the .exe still needs that a Linux build doesn't:
#   - the Microsoft WebView2 runtime on the target machine. Preinstalled on
#     Windows 11 and current Windows 10; the NSIS installer
#     (`wails3 task windows:package`, needs makensis) bundles the bootstrapper
#     for older machines, but a bare .exe assumes it is already there.
#   - an Authenticode signature, or SmartScreen warns on first run. See
#     README.md's "Signing for Windows" section.
WIN_ARCH ?= amd64

# Dev build: unstripped and *without* -H windowsgui, so the app keeps a console
# window and its logs are visible. Bakes nothing in — it reads .env.local from
# the working directory at runtime, so copy that next to the .exe.
build-windows-dev: export GOOS := windows
build-windows-dev:
	@echo "$(COLOR_BOLD)$(COLOR_BLUE)Building $(APP_NAME) v$(VERSION) for windows/$(WIN_ARCH) (dev)...$(COLOR_RESET)"
	$(WAILS3) task build DEV=true ARCH=$(WIN_ARCH)
	@echo "$(COLOR_GREEN)✓ Build complete: $(BIN_DIR)/$(APP_NAME).exe$(COLOR_RESET)"

# Production build: stripped, trimmed, -tags production, -H windowsgui (no
# console window), with the .env.prod values baked in.
build-windows-prod: export GOOS := windows
build-windows-prod: check-release-env
	@echo "$(COLOR_BOLD)$(COLOR_BLUE)Building $(APP_NAME) v$(VERSION) for windows/$(WIN_ARCH) (production)...$(COLOR_RESET)"
	$(WAILS3) task build ARCH=$(WIN_ARCH)
	@echo "$(COLOR_GREEN)✓ Build complete: $(BIN_DIR)/$(APP_NAME).exe$(COLOR_RESET)"

# MSIX wants a four-part numeric version whose last part is zero — the Store
# reserves the revision field. VERSION comes from `git describe`, so drop any
# -gHASH suffix and pad the rest out: 0.0.3-abc1234 -> 0.0.3.0
MSIX_VERSION := $(shell v='$(VERSION)'; v=$${v%%-*}; \
	while [ $$(echo "$$v" | tr -cd . | wc -c) -lt 2 ]; do v="$$v.0"; done; \
	echo "$$v.0")

# Stage (and, where makeappx exists, pack) an MSIX for Microsoft Store
# submission. Partner Center re-signs the package, so unlike the bare .exe this
# needs no code-signing certificate — but it does need the publisher ID from
# your Partner Center account, which must match the manifest exactly:
#
#   make package-windows-msix MSIX_PUBLISHER='CN=1234ABCD-…'
#
# Note that an MSIX install does NOT share state with brick-cli: Windows
# redirects the package's %AppData% writes into its own per-package store. That
# is a deliberate trade — coexistence is a Linux/macOS guarantee only (see
# README.md's "Coexisting with brick-cli").
package-windows-msix: export GOOS := windows
package-windows-msix: check-release-env build-windows-prod
	@if [ "$(VERSION)" = "dev" ]; then \
		echo "$(COLOR_YELLOW)Error:$(COLOR_RESET) refusing to package version 'dev' — the Store needs a real version."; \
		echo "Tag the commit first (git tag v1.2.3), then re-run."; \
		exit 1; \
	fi
	@echo "$(COLOR_BOLD)$(COLOR_BLUE)Packaging $(APP_NAME) $(MSIX_VERSION) for windows/$(WIN_ARCH) (MSIX)...$(COLOR_RESET)"
	$(WAILS3) task windows:create:msix:package \
		ARCH=$(WIN_ARCH) \
		MSIX_VERSION=$(MSIX_VERSION) \
		MSIX_PUBLISHER='$(MSIX_PUBLISHER)'

# The installer wants a three-part numeric version (it adds the fourth part
# itself): 1.0.14-abc1234 -> 1.0.14
INSTALLER_VERSION := $(shell v='$(VERSION)'; v=$${v%%-*}; \
	while [ $$(echo "$$v" | tr -cd . | wc -c) -lt 2 ]; do v="$$v.0"; done; \
	echo "$$v")
WIN_INSTALLER := $(APP_NAME)-$(VERSION)-windows-$(WIN_ARCH)-setup.exe

# Build the Windows installer for distribution outside the Microsoft Store
# (early access): a per-user NSIS installer that puts Brick in
# %LOCALAPPDATA%\Programs\Brick Sync without a UAC prompt, adds a Start menu
# entry and an uninstaller (Settings → Apps), and bundles the WebView2
# bootstrapper. Running a newer one over it updates in place: it asks the
# running app to quit first (build/windows/nsis/project.nsi). The app checks
# GitHub for newer releases of this file (internal/update) and offers to
# download it; "Start at Login" uses the user's Run key.
#
# Cross-compiles from any host but needs makensis (Debian/Ubuntu: sudo apt
# install nsis; macOS: brew install makensis). Unsigned, so SmartScreen warns
# on first run ("More info" → "Run anyway"). Leaves
# dist/$(WIN_INSTALLER) and its .sha256 next to whatever `make release` left
# there, for release-to-github to publish together.
#
# To add Windows to a release that's already out, build from a later commit
# with that release's version and publish just this into it:
#   make package-windows-installer VERSION=1.0.13 && make release-to-github
package-windows-installer: export GOOS := windows
package-windows-installer: check-release-env
	@if [ "$(VERSION)" = "dev" ]; then \
		echo "$(COLOR_YELLOW)Error:$(COLOR_RESET) refusing to package version 'dev' — the update check needs a real version."; \
		echo "Tag the commit first (git tag v1.2.3), then re-run."; \
		exit 1; \
	fi
	@command -v makensis >/dev/null 2>&1 || { \
		echo "$(COLOR_YELLOW)Error:$(COLOR_RESET) makensis is required (Debian/Ubuntu: sudo apt install nsis; macOS: brew install makensis)."; \
		exit 1; \
	}
	@echo "$(COLOR_BOLD)$(COLOR_BLUE)Packaging $(APP_NAME) $(VERSION) for windows/$(WIN_ARCH) (installer)...$(COLOR_RESET)"
	@# BRICK_VERSION stamps the app with the version the installer is named
	@# after (the Taskfile would otherwise ask git describe, which spells an
	@# untagged commit differently), so VERSION=1.2.3 builds a 1.2.3 throughout.
	$(WAILS3) task windows:create:nsis:installer \
		ARCH=$(WIN_ARCH) \
		INSTALL_SCOPE=user \
		BRICK_VERSION=$(VERSION) \
		PRODUCT_VERSION=$(INSTALLER_VERSION)
	@# The installer compresses the .exe, so release-to-github can't look inside
	@# it the way it does the AppImage: check the .exe it was built from here.
	@grep -aqF "$(ACC_API_URL)" $(BIN_DIR)/$(APP_NAME).exe && grep -aqF "$(STORAGE_API_URL)" $(BIN_DIR)/$(APP_NAME).exe || { \
		echo "$(COLOR_YELLOW)Error:$(COLOR_RESET) $(BIN_DIR)/$(APP_NAME).exe doesn't have the production URLs baked in."; \
		exit 1; \
	}
	@mkdir -p $(DIST_DIR)
	@rm -f $(DIST_DIR)/$(APP_NAME)-*-windows-*-setup.exe $(DIST_DIR)/$(APP_NAME)-*-windows-*-setup.exe.sha256
	@cp $(BIN_DIR)/$(APP_NAME)-$(WIN_ARCH)-installer.exe $(DIST_DIR)/$(WIN_INSTALLER)
	@cd $(DIST_DIR) && \
	if command -v sha256sum >/dev/null 2>&1; then \
		sha256sum "$(WIN_INSTALLER)" > "$(WIN_INSTALLER).sha256"; \
	else \
		shasum -a 256 "$(WIN_INSTALLER)" > "$(WIN_INSTALLER).sha256"; \
	fi
	@echo "$(COLOR_GREEN)✓ Installer created: $(DIST_DIR)/$(WIN_INSTALLER)$(COLOR_RESET)"
	@echo "Publish it with: make release-to-github"

# Fail fast rather than silently baking empty values into a production build,
# which would then fall back to the localhost dev URLs at runtime.
check-release-env:
	@missing=""; \
	[ -n "$(ACC_API_URL)" ] || missing="$$missing ACC_API_URL"; \
	[ -n "$(STORAGE_API_URL)" ] || missing="$$missing STORAGE_API_URL"; \
	[ -n "$(OAUTH_CLIENT_ID)" ] || missing="$$missing OAUTH_CLIENT_ID"; \
	if [ -n "$$missing" ]; then \
		echo "$(COLOR_YELLOW)Error:$(COLOR_RESET) missing required production env vars:$$missing"; \
		echo "Add them to .env.prod (see .env.example), or export them in your shell (as CI does)."; \
		exit 1; \
	fi

# --- Tests ---
# Go unit tests live under internal/ and never import Wails, so they need no
# GTK/WebKit headers. Integration tests (real fsnotify, fake auth + storage
# servers) are behind the "integration" build tag.
test: test-go test-frontend

test-go:
	go test -race ./internal/...

test-frontend:
	cd frontend && npm run typecheck && npm test

test-integration:
	go test -race -tags integration -count=1 ./integration/...

test-all: test test-integration

# Re-download the self-hosted webfonts from fonts.bunny.net and regenerate
# frontend/public/fonts.css. Only needed when changing families or weights;
# the woff2 files are committed so normal builds never hit the network.
# Note: Bunny's /css2 endpoint silently honours only the first family=, so
# this uses the v1 pipe syntax to get both families in one stylesheet.
fonts:
	@echo "$(COLOR_BOLD)$(COLOR_BLUE)Fetching webfonts from fonts.bunny.net...$(COLOR_RESET)"
	@rm -rf frontend/public/fonts && mkdir -p frontend/public/fonts
	@curl -sSf -A "$(FONTS_UA)" "$(FONTS_URL)" -o /tmp/brick-fonts.css
	@grep -oE 'https://fonts\.bunny\.net/[^)]+\.woff2' /tmp/brick-fonts.css \
		| sort -u > /tmp/brick-fonts-urls.txt
	@cd frontend/public/fonts && xargs -n1 -P8 curl -sSfO < /tmp/brick-fonts-urls.txt
	@{ \
		echo "/* Self-hosted Inter (400/500/600) and Roboto Condensed (700)."; \
		echo " * Generated from fonts.bunny.net; woff2 files live in /fonts."; \
		echo " * Regenerate with: make fonts"; \
		echo " * font-display:swap + unicode-range preserved, so each subset loads lazily."; \
		echo " */"; \
		echo; \
		sed -E \
			-e "s#, url\(https://fonts\.bunny\.net/[^)]+\.woff\) format\('woff'\)##" \
			-e 's#url\(https://fonts\.bunny\.net/[^/]+/files/([^)]+\.woff2)\)#url(/fonts/\1)#' \
			-e 's/[[:space:]]+$$//' \
			/tmp/brick-fonts.css; \
	} > frontend/public/fonts.css
	@echo "$(COLOR_GREEN)✓ $$(ls frontend/public/fonts | wc -l) woff2 files, $$(du -sh frontend/public/fonts | cut -f1)$(COLOR_RESET)"

# Run the last build.
run:
	$(WAILS3) task run

ifeq ($(HOST_OS),darwin)
# Build the macOS release: a universal production build, bundled with
# Sparkle, Developer ID signed and notarized, in a DMG that is both the
# download and the update — plus the Sparkle appcast that offers it, and
# the DMG's .sha256. See build/darwin/release.sh for the steps and what each
# of these variables is; set them in .env.prod or the environment.
# RELEASE_FLAGS=--skip-notarize packages a local test build without
# submitting it to Apple (release-to-github refuses the result).
release: BUILD_TASK := darwin:build:universal
release: export SPARKLE_PUBLIC_ED_KEY := $(SPARKLE_PUBLIC_ED_KEY)
release: export SPARKLE_ED_KEY_FILE := $(SPARKLE_ED_KEY_FILE)
release: export SPARKLE_FEED_URL := $(SPARKLE_FEED_URL)
release: export MAC_SIGN_IDENTITY := $(MAC_SIGN_IDENTITY)
release: export MAC_NOTARY_PROFILE := $(MAC_NOTARY_PROFILE)
release: build-prod
	@VERSION="$(VERSION)" WAILS3="$(WAILS3)" build/darwin/release.sh $(RELEASE_FLAGS)
	@echo ""
	@echo "Publish it with: make release-to-github"
else
# Build the Linux release artifact: the AppImage and its icon, wrapped in a
# tarball named like brick-cli's (brick-ui-<version>-linux-<arch>.tar.gz).
# The tarball carries the app, its icon, and the Brick document types' MIME
# package and icons (filetypes/) — build/linux/appimage/install.sh is served
# from the web, downloads this tarball and installs what's inside, so there is
# nothing to ship alongside it.
#
# This deliberately packages bin/$(APP_NAME) itself rather than going through
# `wails3 task linux:create:appimage`: that task declares a `build` dependency
# and would rebuild the binary in a fresh Task invocation without the .env.prod
# values this Makefile exports, silently replacing the production build below
# with one that falls back to the localhost dev URLs at runtime. Nor does it use
# `wails3 generate appimage`, whose AppImage runs the system's WebKit helpers
# rather than the ones it bundles — black windows wherever the system
# WebKitGTK differs from the build host's — and bundles webkit2gtk-4.1 too when
# the build host has it. build/linux/appimage/build-appimage.sh follows the same
# steps without those two; see the script.
#
# Needs network on first run — the script downloads linuxdeploy and AppRun from
# GitHub, then caches them in build/linux/appimage/build.
release: build-prod
	@echo ""
	@echo "$(COLOR_BOLD)$(COLOR_BLUE)Creating AppImage...$(COLOR_RESET)"
	@# Wipe the whole of dist/, not just the staging dir: release-to-github
	@# publishes every artifact and .sha256 in it, so one left over from an
	@# earlier version would be published alongside this one.
	@rm -rf $(DIST_DIR)
	@mkdir -p $(DIST_DIR)/stage/$(APP_NAME)
	@$(WAILS3) task linux:generate:dotdesktop
	@# linuxdeploy matches the icon by basename against the desktop file's
	@# Icon= key, so it has to be named $(APP_NAME).png, not appicon.png.
	@cp build/appicon.png $(DIST_DIR)/stage/$(APP_NAME).png
	@# The GTK plugin comes from the wails module go.mod pins, the same one
	@# `wails3 generate appimage` embeds.
	@build/linux/appimage/build-appimage.sh \
		$(BIN_DIR)/$(APP_NAME) \
		$(DIST_DIR)/stage/$(APP_NAME).png \
		build/linux/$(APP_NAME).desktop \
		"$$(go list -m -f '{{.Dir}}' github.com/wailsapp/wails/v3)/internal/commands/linuxdeploy-plugin-gtk.sh" \
		build/linux/appimage/build \
		$(DIST_DIR)/stage/$(APP_NAME)/$(APP_NAME).AppImage
	@echo ""
	@echo "$(COLOR_BOLD)$(COLOR_BLUE)Assembling $(APP_NAME)-$(VERSION)-linux-$(GOARCH).tar.gz...$(COLOR_RESET)"
	@cp build/appicon.png $(DIST_DIR)/stage/$(APP_NAME)/$(APP_NAME).png
	@mkdir -p $(DIST_DIR)/stage/$(APP_NAME)/filetypes
	@cp build/filetypes/webbite-brick.xml build/filetypes/*.svg build/filetypes/*.png \
		$(DIST_DIR)/stage/$(APP_NAME)/filetypes/
	@tar -czf $(DIST_DIR)/$(APP_NAME)-$(VERSION)-linux-$(GOARCH).tar.gz \
		-C $(DIST_DIR)/stage $(APP_NAME)
	@rm -rf $(DIST_DIR)/stage
	@echo ""
	@echo "$(COLOR_BOLD)$(COLOR_BLUE)Generating the checksum...$(COLOR_RESET)"
	@cd $(DIST_DIR) && \
	for f in *.tar.gz; do \
		if command -v sha256sum >/dev/null 2>&1; then \
			sha256sum "$$f" > "$$f.sha256"; \
		else \
			shasum -a 256 "$$f" > "$$f.sha256"; \
		fi; \
	done
	@echo "$(COLOR_GREEN)✓ Release artifact created$(COLOR_RESET)"
	@echo ""
	@ls -lh $(DIST_DIR)/*.tar.gz
	@echo ""
	@echo "Checksum:"
	@cat $(DIST_DIR)/*.sha256
	@echo ""
	@echo "Publish it with: make release-to-github"
endif

# Publish the artifacts already sitting in dist/ (built by `make release`) to
# a GitHub release. Does not rebuild anything — the version published is
# whatever dist/'s checksum files (one <artifact>.sha256 per tarball, DMG or
# Windows installer) say was actually built. Mirrors brick-cli's target of the
# same name. A Windows installer was already checked for production URLs by
# package-windows-installer, which is the only way one gets into dist/; build
# it after `make release`, which wipes dist/.
#
# Linux and macOS are released from different machines, so a release that
# already exists is added to rather than replaced: this platform's files are
# uploaded over any of the same name (after a prompt), and the other
# platform's are left alone.
#
# On macOS the appcast goes up last, by hand, once the DMG it points at is
# downloadable: Sparkle clients fetch it from webbite.io (SUFeedURL).
release-to-github:
	@if ! ls $(DIST_DIR)/*.sha256 >/dev/null 2>&1; then \
		echo "$(COLOR_YELLOW)Error:$(COLOR_RESET) no checksum file in $(DIST_DIR)/. Run 'make release' first."; \
		exit 1; \
	fi; \
	if ! command -v gh >/dev/null 2>&1; then \
		echo "$(COLOR_YELLOW)Error:$(COLOR_RESET) gh CLI is required (https://cli.github.com/) — install it and run 'gh auth login' first."; \
		exit 1; \
	fi; \
	rel_version=$$(cat $(DIST_DIR)/*.sha256 | awk '{print $$2}' | sed -E \
		-e 's/^$(APP_NAME)-(.+)-(linux)-(amd64|arm64)\.tar\.gz$$/\1/' \
		-e 's/^$(APP_NAME)-(.+)-macos-universal\.dmg$$/\1/' \
		-e 's/^$(APP_NAME)-(.+)-windows-(amd64|arm64)-setup\.exe$$/\1/' | sort -u); \
	if [ -z "$$rel_version" ] || [ $$(echo "$$rel_version" | wc -l) -ne 1 ]; then \
		echo "$(COLOR_YELLOW)Error:$(COLOR_RESET) could not determine a single version from $(DIST_DIR)/'s checksums; re-run 'make release' to rebuild a clean dist/."; \
		exit 1; \
	fi; \
	if [ "$$rel_version" = "dev" ]; then \
		echo "$(COLOR_YELLOW)Error:$(COLOR_RESET) refusing to publish version 'dev' — tag the commit first (git tag v0.1.0) and re-run 'make release'."; \
		exit 1; \
	fi; \
	echo "$(COLOR_BOLD)$(COLOR_BLUE)Verifying release artifacts have production URLs baked in...$(COLOR_RESET)"; \
	if [ -z "$(ACC_API_URL)" ] || [ -z "$(STORAGE_API_URL)" ]; then \
		echo "$(COLOR_YELLOW)Error:$(COLOR_RESET) ACC_API_URL/STORAGE_API_URL are not available in this shell, so the artifacts can't be verified against them."; \
		echo "Make sure .env.prod is present (see .env.example) and re-run."; \
		exit 1; \
	fi; \
	bad=""; \
	tmp=$$(mktemp -d); \
	for f in $(DIST_DIR)/*.tar.gz; do \
		[ -f "$$f" ] || continue; \
		rm -rf "$$tmp"/*; \
		tar -xzf "$$f" -C "$$tmp" 2>/dev/null || { bad="$$bad $$f"; continue; }; \
		app="$$tmp/$(APP_NAME)/$(APP_NAME).AppImage"; \
		[ -f "$$app" ] || { bad="$$bad $$f"; continue; }; \
		: ; \
		( cd "$$tmp" && "$$app" --appimage-extract "usr/bin/$(APP_NAME)" >/dev/null 2>&1 ) || { bad="$$bad $$f"; continue; }; \
		bin="$$tmp/squashfs-root/usr/bin/$(APP_NAME)"; \
		[ -f "$$bin" ] || { bad="$$bad $$f"; continue; }; \
		grep -aqF "$(ACC_API_URL)" "$$bin" && grep -aqF "$(STORAGE_API_URL)" "$$bin" || bad="$$bad $$f"; \
	done; \
	rm -rf "$$tmp"; \
	for f in $(DIST_DIR)/*.dmg; do \
		[ -f "$$f" ] || continue; \
		build/darwin/verify-release.sh "$$f" "$$rel_version" "$(ACC_API_URL)" "$(STORAGE_API_URL)" || bad="$$bad $$f"; \
	done; \
	if [ -n "$$bad" ]; then \
		echo "$(COLOR_YELLOW)Error:$(COLOR_RESET) refusing to publish — these artifacts aren't production-ready (see above for macOS):$$bad"; \
		echo "Re-run 'make release' with production values set (see .env.prod) before publishing."; \
		exit 1; \
	fi; \
	echo "$(COLOR_GREEN)✓ Artifacts look production-ready$(COLOR_RESET)"; \
	repo=$$(gh repo view --json nameWithOwner -q .nameWithOwner) || exit 1; \
	assets=""; \
	for f in $(DIST_DIR)/*.sha256 $(DIST_DIR)/*.tar.gz $(DIST_DIR)/*.dmg $(DIST_DIR)/*-setup.exe $(DIST_DIR)/appcast.xml; do \
		[ -f "$$f" ] && assets="$$assets $$f"; \
	done; \
	if gh release view "$$rel_version" --repo "$$repo" >/dev/null 2>&1; then \
		echo "$(COLOR_YELLOW)Release $$rel_version already exists on $$repo.$(COLOR_RESET)"; \
		echo "Uploading replaces its files of the same name:$$(for a in $$assets; do printf ' %s' "$$(basename $$a)"; done)"; \
		echo "and keeps the rest (another platform's artifacts)."; \
		printf "Upload? (y/N): "; \
		read -r resp; \
		resp=$$(echo "$$resp" | tr '[:upper:]' '[:lower:]'); \
		if [ "$$resp" != "y" ] && [ "$$resp" != "yes" ]; then \
			echo "Aborted — existing release left untouched."; \
			exit 1; \
		fi; \
		echo "$(COLOR_BOLD)$(COLOR_BLUE)Uploading to release $$rel_version on $$repo...$(COLOR_RESET)"; \
		gh release upload "$$rel_version" $$assets --repo "$$repo" --clobber || exit 1; \
	else \
		echo "$(COLOR_BOLD)$(COLOR_BLUE)Creating release $$rel_version on $$repo...$(COLOR_RESET)"; \
		gh release create "$$rel_version" $$assets --repo "$$repo" --title "$$rel_version" --generate-notes || exit 1; \
	fi; \
	echo "$(COLOR_GREEN)✓ Released $$rel_version to $$repo$(COLOR_RESET)"; \
	echo ""; \
	if ls $(DIST_DIR)/*-setup.exe >/dev/null 2>&1; then \
		echo "Windows users can download the installer from the release page; installed"; \
		echo "copies offer it on their next update check."; \
	fi; \
	if ls $(DIST_DIR)/*.tar.gz >/dev/null 2>&1; then \
		echo "Linux users can now install with:"; \
		echo "  curl -fsSL https://webbite.io/desktop/appimage/install.sh | bash"; \
	fi; \
	if [ -f "$(DIST_DIR)/appcast.xml" ]; then \
		echo "$(COLOR_BOLD)Last step for macOS:$(COLOR_RESET) make publish-sparkle-rn, which publishes"; \
		echo "$(DIST_DIR)/appcast.xml as https://webbite.io/desktop/macos/appcast.xml —"; \
		echo "what tells installed copies (Sparkle) about the update. The DMG is"; \
		echo "downloadable from the release page for new installs."; \
	fi

# Publish dist/appcast.xml (built by `make release` on macOS) as
# https://webbite.io/desktop/macos/appcast.xml — the feed installed copies
# check for updates (SUFeedURL) — once release-to-github has made its DMG
# downloadable. It goes to the website's Bunny storage zone with the deploy
# details `make deploy prod` uses in ../web (WEB_ENV_FILE), but uploads only
# this one file and purges only its URL from the CDN cache, leaving the rest of
# the site alone.
WEB_ENV_FILE ?= ../web/.env.prod
APPCAST_PATH := desktop/macos/appcast.xml
APPCAST_URL := https://webbite.io/$(APPCAST_PATH)
publish-sparkle-rn:
	@appcast="$(DIST_DIR)/appcast.xml"; \
	if [ ! -f "$$appcast" ]; then \
		echo "$(COLOR_YELLOW)Error:$(COLOR_RESET) no $$appcast. Run 'make release' on macOS first."; \
		exit 1; \
	fi; \
	if command -v xmllint >/dev/null 2>&1 && ! xmllint --noout "$$appcast"; then \
		echo "$(COLOR_YELLOW)Error:$(COLOR_RESET) $$appcast is not well-formed XML."; \
		exit 1; \
	fi; \
	if [ ! -f "$(WEB_ENV_FILE)" ]; then \
		echo "$(COLOR_YELLOW)Error:$(COLOR_RESET) $(WEB_ENV_FILE) not found — it holds the website's Bunny deploy details."; \
		echo "Point WEB_ENV_FILE at it: make publish-sparkle-rn WEB_ENV_FILE=path/to/web/.env.prod"; \
		exit 1; \
	fi; \
	set -a; . "$(WEB_ENV_FILE)"; set +a; \
	missing=""; \
	for v in BUNNY_ZONE_NAME BUNNY_ACCESS_KEY BUNNY_PULL_ACCESS_KEY; do \
		eval "[ -n \"\$${$$v}\" ]" || missing="$$missing $$v"; \
	done; \
	if [ -n "$$missing" ]; then \
		echo "$(COLOR_YELLOW)Error:$(COLOR_RESET) missing in $(WEB_ENV_FILE):$$missing"; \
		exit 1; \
	fi; \
	echo "$(COLOR_BOLD)$(COLOR_BLUE)Checking the update the appcast offers is downloadable...$(COLOR_RESET)"; \
	dmg_url=$$(sed -nE 's/.*<enclosure url="([^"]+)".*/\1/p' "$$appcast" | head -1); \
	if [ -z "$$dmg_url" ]; then \
		echo "$(COLOR_YELLOW)Error:$(COLOR_RESET) no <enclosure url> in $$appcast."; \
		exit 1; \
	fi; \
	if ! curl -fsSIL -o /dev/null "$$dmg_url"; then \
		echo "$(COLOR_YELLOW)Error:$(COLOR_RESET) $$dmg_url is not downloadable — run 'make release-to-github' first,"; \
		echo "or installed copies would be offered an update they can't fetch."; \
		exit 1; \
	fi; \
	echo "  $$dmg_url ✓"; \
	echo "$(COLOR_BOLD)$(COLOR_BLUE)Uploading $$appcast to $$BUNNY_ZONE_NAME/$(APPCAST_PATH)...$(COLOR_RESET)"; \
	curl -X PUT "https://storage.bunnycdn.com/$$BUNNY_ZONE_NAME/$(APPCAST_PATH)" \
		-H "AccessKey: $$BUNNY_ACCESS_KEY" \
		-H "Content-Type: application/xml" \
		--upload-file "$$appcast" \
		-f -s -S -o /dev/null || exit 1; \
	echo "$(COLOR_BOLD)$(COLOR_BLUE)Purging $(APPCAST_URL) from the CDN cache...$(COLOR_RESET)"; \
	if curl -X POST -G "https://api.bunny.net/purge" \
		--data-urlencode "url=$(APPCAST_URL)" \
		--data-urlencode "async=false" \
		-H "AccessKey: $$BUNNY_PULL_ACCESS_KEY" \
		-f -s -S -o /dev/null; then \
		echo "$(COLOR_GREEN)✓ Published $(APPCAST_URL)$(COLOR_RESET)"; \
	else \
		echo "$(COLOR_YELLOW)⚠ Uploaded, but the cache purge failed: $(APPCAST_URL) may serve the old feed until its cache expires.$(COLOR_RESET)"; \
		exit 1; \
	fi

# Clean build artifacts (mirrors brick-cli's clean; keeps node_modules).
clean:
	@echo "$(COLOR_BOLD)$(COLOR_BLUE)Cleaning build artifacts...$(COLOR_RESET)"
	@rm -rf $(BIN_DIR)
	@rm -rf $(DIST_DIR)
	@rm -rf frontend/dist
	@rm -rf .task
	@rm -rf build/linux/appimage/build
	@echo "$(COLOR_GREEN)✓ Clean complete$(COLOR_RESET)"

# Install locally for testing: ~/.local/bin on Linux; on macOS a tray app
# needs to run from an .app bundle (that's what carries the icon, the bundle
# identifier and the accessory activation policy), so install that to
# ~/Applications instead of dropping a bare binary on PATH.
# The bundle carries the Sparkle key (and, for testing, a feed override) only
# when they're set; without the key the installed app runs without updates.
install: export SPARKLE_PUBLIC_ED_KEY := $(SPARKLE_PUBLIC_ED_KEY)
install: export SPARKLE_FEED_URL := $(SPARKLE_FEED_URL)
install: build-prod
ifeq ($(HOST_OS),darwin)
	@echo "$(COLOR_BOLD)$(COLOR_BLUE)Bundling $(MAC_BUNDLE)...$(COLOR_RESET)"
	@$(WAILS3) task darwin:create:app:bundle
	@mkdir -p ~/Applications
	@# Also drop a bundle installed under the old name, brick-ui.app.
	@rm -rf "$$HOME/Applications/$(APP_NAME).app"
	@rm -rf "$$HOME/Applications/$(MAC_BUNDLE)"
	@cp -R "$(BIN_DIR)/$(MAC_BUNDLE)" ~/Applications/
	@echo "$(COLOR_GREEN)✓ Installed to ~/Applications/$(MAC_BUNDLE)$(COLOR_RESET)"
	@echo ""
	@echo "Start it with: open -a \"$$HOME/Applications/$(MAC_BUNDLE)\""
	@echo "It runs as a menu bar app — look for the tray icon. It is in the Dock only while one of its windows is open."
else
	@echo "$(COLOR_BOLD)$(COLOR_BLUE)Installing $(APP_NAME) to ~/.local/bin...$(COLOR_RESET)"
	@mkdir -p ~/.local/bin
	@cp $(BIN_DIR)/$(APP_NAME) ~/.local/bin/
	@chmod +x ~/.local/bin/$(APP_NAME)
	@echo "$(COLOR_GREEN)✓ Installed to ~/.local/bin/$(APP_NAME)$(COLOR_RESET)"
	@echo ""
	@if echo "$$PATH" | grep -q "$$HOME/.local/bin"; then \
		echo "Ready to use: $(APP_NAME)"; \
	else \
		echo "$(COLOR_YELLOW)Warning:$(COLOR_RESET) ~/.local/bin is not in your PATH"; \
		echo "Add to PATH: export PATH=\"$$HOME/.local/bin:$$PATH\";"; \
	fi
endif

# Print the Sparkle public key for SPARKLE_PUBLIC_ED_KEY (.env.prod), creating
# the key pair in the login keychain first if there isn't one. macOS only. The
# private key never leaves the keychain: back it up (generate_keys -x <file>)
# somewhere safe, as installed copies can only be updated by releases signed
# with it.
sparkle-keys:
	@$(WAILS3) task darwin:sparkle
	@build/darwin/sparkle/bin/generate_keys

# Show version
version:
	@echo "$(APP_NAME) v$(VERSION)"

# Show help
help:
	@echo "$(COLOR_BOLD)Brick Sync (Wails) - Build System$(COLOR_RESET)"
	@echo ""
	@echo "$(COLOR_BOLD)Usage:$(COLOR_RESET)"
	@echo "  make [target]"
	@echo ""
	@echo "$(COLOR_BOLD)Targets:$(COLOR_RESET)"
	@echo "  doctor               - Check that build tools and system libraries are present"
	@echo "  setup                - Install wails3 CLI and frontend (npm) dependencies"
	@echo "  dev                  - Run with hot reload (frontend + backend)"
	@echo "  build-dev            - Build for current platform, unstripped (dev)"
	@echo "  build-prod           - Build for current platform, stripped (production; needs .env.prod)"
	@echo "  build-windows-dev    - Cross-compile a Windows .exe, unstripped, with a console (dev)"
	@echo "  build-windows-prod   - Cross-compile a Windows .exe, stripped (production; needs .env.prod)"
	@echo "  package-windows-msix - Stage an MSIX for Microsoft Store submission (needs MSIX_PUBLISHER)"
	@echo "  package-windows-installer - Build the per-user Windows installer for early access (needs makensis)"
	@echo "  test                 - Go unit tests (-race) + frontend typecheck and unit tests"
	@echo "  test-integration     - End-to-end sync/onboarding tests"
	@echo "  test-all             - test + test-integration"
	@echo "  run                  - Run the last build"
	@echo "  release              - Build this OS's release into dist/: the AppImage tarball on Linux,"
	@echo "                         a notarized DMG + Sparkle appcast on macOS"
	@echo "  release-to-github    - Publish dist/ artifacts to a GitHub release (prompts before replacing files)"
	@echo "  publish-sparkle-rn   - Publish dist/appcast.xml (Sparkle feed + release notes) to webbite.io"
	@echo "  sparkle-keys         - macOS: print (creating if needed) the Sparkle update-signing public key"
	@echo "  clean                - Remove build artifacts (bin/, dist/, frontend/dist, .task)"
	@echo "  install              - Build using build-prod and install for testing"
	@echo "                         (~/.local/bin on Linux, ~/Applications/$(MAC_BUNDLE) on macOS)"
	@echo "  version              - Show version information"
	@echo "  help                 - Show this help message"
	@echo ""
	@echo "$(COLOR_BOLD)Examples:$(COLOR_RESET)"
	@echo "  make doctor                                     # Check prerequisites first"
	@echo "  make setup                                      # One-time: install wails3 + npm deps"
	@echo "  make dev                                        # Run with hot reload"
	@echo "  make build-dev                                  # Quick dev build"
	@echo "  make install                                    # Build + install locally"
	@echo "  make release                                    # This OS's release in dist/"
	@echo "  make release-to-github                          # Publish dist/ to GitHub"
	@echo "  make publish-sparkle-rn                         # Then publish the macOS appcast"
	@echo "  make build-windows-prod                         # Windows .exe → bin/brick-ui.exe"
	@echo "  make build-windows-prod WIN_ARCH=arm64          # ...for Windows on ARM"
	@echo "  make package-windows-msix MSIX_PUBLISHER='CN=…' # MSIX for the Store"
	@echo "  make package-windows-installer                  # Windows installer (early access)"
	@echo ""
	@echo "$(COLOR_BOLD)Host OS:$(COLOR_RESET) $(HOST_OS)"
	@echo ""
	@echo "$(COLOR_BOLD)Note:$(COLOR_RESET) unlike brick-cli, there is no build-all target, and"
	@echo "'release' produces the artifact of the OS it runs on. Linux and macOS builds"
	@echo "are CGO (GTK4/WebKitGTK, Objective-C) and only work on that OS. Windows is the"
	@echo "exception: its webview is pure Go, so build-windows-{dev,prod} cross-compile"
	@echo "from any host. The .exe is unsigned."
	@echo ""
	@echo "$(COLOR_BOLD)Current version:$(COLOR_RESET) $(VERSION)"
