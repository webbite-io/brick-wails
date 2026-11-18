//go:build !windows

package main

import (
	"log"

	"github.com/wailsapp/wails/v3/pkg/application"
)

// listenForQuitRequest is Windows-only: no installer elsewhere needs to ask a
// running Brick to quit.
func listenForQuitRequest(*application.App, *log.Logger) {}
