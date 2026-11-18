//go:build !linux && !darwin && !windows

package main

import (
	"errors"
	"log"

	"github.com/wailsapp/wails/v3/pkg/application"
)

// appUpdater does nothing on the platforms Brick isn't released for.
type appUpdater struct{}

func newAppUpdater(*log.Logger, *UpdateService) *appUpdater { return &appUpdater{} }

func (*appUpdater) addMenuItem(*application.Menu) *application.MenuItem { return nil }

func (*appUpdater) start(*application.App, *application.MenuItem, func(bool)) {}

const updateIsDownload = false

func (*UpdateService) install() error { return errors.New("updates aren't supported on this platform") }
