package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"time"
)

// Double-clicking mise.exe on Windows opens it in a window of its own, for
// someone who may never have used a terminal. This file is what differs then:
// the dashboard opens in the browser, problems are explained in plain words,
// and the window stays open to read them. The parts that need Windows are in
// desktop_windows.go.

// runDesktop is serve for a double-clicked mise.
func runDesktop(ctx context.Context, log *slog.Logger) error {
	// The cooks are kept beside the program, wherever it was started from.
	if exe, err := os.Executable(); err == nil {
		if err := os.Chdir(filepath.Dir(exe)); err != nil {
			return err
		}
	}
	addr := env("MISE_ADDR", ":8080")
	url := "http://localhost" + portOf(addr)
	if health() == nil {
		fmt.Println("mise is already running. Opening it in your browser.")
		openBrowser(url)
		time.Sleep(3 * time.Second)
		return nil
	}
	return serve(ctx, log, nil, func() {
		fmt.Printf(`
  mise is running at %s
  Leave this window open while you cook. Close it to stop mise.

`, url)
		openBrowser(url)
	})
}

// explain says what went wrong, and what to do about it, without jargon.
func explain(err error) string {
	switch {
	case portTaken(err):
		return "Another program is using the connection mise needs (port " + portOf(env("MISE_ADDR", ":8080"))[1:] + ").\n" +
			"Close other programs, or restart the computer, and try again."
	case errors.Is(err, fs.ErrPermission):
		return "mise isn't allowed to save your cooks in this folder.\n" +
			"Move mise.exe to a folder of your own, such as Documents\\mise, and try again."
	}
	return "mise had to stop: " + err.Error()
}

// waitForEnter keeps the window open until its message has been read.
func waitForEnter() {
	fmt.Print("\nPress Enter to close this window. ")
	var b [1]byte
	for {
		if n, err := os.Stdin.Read(b[:]); err != nil || n == 1 && b[0] == '\n' {
			return
		}
	}
}
