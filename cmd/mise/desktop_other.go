//go:build !windows

package main

import (
	"context"
	"errors"
	"syscall"
)

// Elsewhere mise is started from a terminal (see desktop.go).

func doubleClicked() bool { return false }

func keepRunningWhenClicked() {}

func openBrowser(string) {}

func portTaken(err error) bool { return errors.Is(err, syscall.EADDRINUSE) }

func keepAwake(context.Context, func() bool) {}
