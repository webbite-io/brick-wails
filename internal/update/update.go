// Package update checks GitHub for a newer brick-wails release than the one
// currently running. On Linux it also hands off to the install script; on
// Windows the user downloads the installer the check found. Mirrors
// brick-cli's own update check (cmd/brick/main.go), with a longer timeout
// since this one runs silently on every launch rather than at a moment the
// user is already waiting on the CLI.
//
// Linux and the Windows installer build use it: on macOS Sparkle checks an
// appcast and installs the update itself (updates_darwin.go in the main
// package), and the Windows MSIX package is updated by the Microsoft Store.
package update

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"runtime"
	"strings"
	"time"
)

// checkTimeout bounds how long Check waits for GitHub before giving up, so a
// slow or unreachable network never delays startup noticeably.
const checkTimeout = 3 * time.Second

// CheckInterval is how often the app re-checks after the one at launch. A
// tray app can stay running for weeks, so the launch check alone would let a
// release go unnoticed for as long as the machine stays up.
const CheckInterval = 6 * time.Hour

// releasesURL lists the newest releases first. Check reads the list rather
// than GitHub's latest release because macOS and Linux are released from
// different machines, so the latest release can hold only a DMG for a while,
// or for good. It's a var (not a const) so tests can point it at a fake
// server.
var releasesURL = "https://api.github.com/repos/webbite-io/brick-wails/releases?per_page=20"

// ReleasesPageURL is the releases page a person can read, for when the API
// behind releasesURL won't answer.
const ReleasesPageURL = "https://github.com/webbite-io/brick-wails/releases/"

// StatusError is GitHub answering the check with something other than
// success — a rate limit (403) or an outage (5xx), say — as opposed to not
// being reachable at all.
type StatusError struct {
	Code int
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("unexpected status code: %d", e.Code)
}

// Info describes an available update.
type Info struct {
	Current string `json:"current"`
	Latest  string `json:"latest"`
	// DownloadURL is where this platform's artifact of Latest downloads
	// from. The Windows build hands it to the browser; Linux's install script
	// finds the tarball itself.
	DownloadURL string `json:"downloadUrl"`
}

// Check finds the newest release with an artifact for this platform and
// compares it to current, skipping drafts, pre-releases and releases made for
// other platforms only. It returns a nil Info (with a nil error) when already
// up to date or when no release has this platform's tarball; the caller
// treats that the same as an error — either way, say nothing to the user.
func Check(ctx context.Context, current string) (*Info, error) {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, releasesURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, &StatusError{Code: resp.StatusCode}
	}

	var releases []struct {
		TagName    string `json:"tag_name"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
		Assets     []struct {
			Name        string `json:"name"`
			DownloadURL string `json:"browser_download_url"`
		} `json:"assets"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&releases); err != nil {
		return nil, err
	}

	for _, release := range releases {
		version := strings.TrimPrefix(release.TagName, "v")
		if version == "" || release.Draft || release.Prerelease {
			continue
		}
		for _, asset := range release.Assets {
			if asset.Name == assetName(version) {
				if version == current {
					return nil, nil
				}
				return &Info{Current: current, Latest: version, DownloadURL: asset.DownloadURL}, nil
			}
		}
	}
	return nil, nil
}

// assetName is this platform's release artifact of version.
func assetName(version string) string {
	return assetNameFor(runtime.GOOS, runtime.GOARCH, version)
}

// assetNameFor names a platform's release artifact as the Makefile does: the
// tarball install.sh downloads on Linux (`make release`,
// brick-ui-<version>-linux-amd64.tar.gz) and the installer on Windows (`make
// package-windows-installer`, brick-ui-<version>-windows-amd64-setup.exe).
func assetNameFor(goos, goarch, version string) string {
	if goos == "windows" {
		return fmt.Sprintf("brick-ui-%s-windows-%s-setup.exe", version, goarch)
	}
	return fmt.Sprintf("brick-ui-%s-%s-%s.tar.gz", version, goos, goarch)
}
