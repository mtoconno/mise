package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"runtime"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	kernel32                    = windows.NewLazySystemDLL("kernel32.dll")
	procGetConsoleProcessList   = kernel32.NewProc("GetConsoleProcessList")
	procSetThreadExecutionState = kernel32.NewProc("SetThreadExecutionState")
)

// doubleClicked reports whether mise was opened from Explorer: then it is the
// only program in its window. In a terminal the shell is there too.
func doubleClicked() bool {
	var pids [2]uint32
	n, _, _ := procGetConsoleProcessList.Call(uintptr(unsafe.Pointer(&pids[0])), uintptr(len(pids)))
	return n == 1
}

// keepRunningWhenClicked turns off the window's text selection. A stray click
// would otherwise start one, and Windows then stops the program at its next
// line of output until the selection is cleared.
func keepRunningWhenClicked() {
	in := windows.Handle(os.Stdin.Fd())
	var mode uint32
	if windows.GetConsoleMode(in, &mode) == nil {
		_ = windows.SetConsoleMode(in, mode&^windows.ENABLE_QUICK_EDIT_MODE|windows.ENABLE_EXTENDED_FLAGS)
	}
}

func openBrowser(url string) {
	if err := exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Start(); err != nil {
		slog.Warn("could not open the browser", "err", err)
	}
}

// portTaken reports whether err is about the port: in use, or reserved by
// Windows.
func portTaken(err error) bool {
	return errors.Is(err, windows.WSAEADDRINUSE) || errors.Is(err, windows.WSAEACCES)
}

// keepAwake stops the computer from going to sleep while a cook is on. The
// screen may still turn off, and closing a laptop's lid still sleeps it.
func keepAwake(ctx context.Context, cooking func() bool) {
	const (
		esContinuous     = 0x80000000
		esSystemRequired = 0x00000001
	)
	// Windows ties the request to the thread that made it.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	set := func(on bool) bool {
		state := uintptr(esContinuous)
		if on {
			state |= esSystemRequired
		}
		r, _, _ := procSetThreadExecutionState.Call(state)
		return r != 0
	}
	defer set(false)
	tick := time.NewTicker(10 * time.Second)
	defer tick.Stop()
	awake := false
	for {
		if on := cooking(); on != awake && set(on) {
			awake = on
			slog.Info("keeping the computer awake", "on", on)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
