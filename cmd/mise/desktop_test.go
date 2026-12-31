package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestExplain(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{fmt.Errorf("open database: %w", &fs.PathError{Op: "mkdir", Path: "data", Err: fs.ErrPermission}), "Move mise.exe"},
		{errors.New("disk on fire"), "mise had to stop: disk on fire"},
	} {
		if got := explain(tc.err); !strings.Contains(got, tc.want) {
			t.Errorf("explain(%v) = %q, want %q in it", tc.err, got, tc.want)
		}
	}
}

// serve says it is ready only once it can be reached, and a port that is
// taken is reported as that.
func TestServeReadyAndPortTaken(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	args := func(addr string) []string {
		return []string{"-source", "none", "-addr", addr, "-db", filepath.Join(t.TempDir(), "mise.db")}
	}
	err = serve(context.Background(), log, args(taken.Addr().String()), func() { t.Error("ready, with the port taken") })
	if !portTaken(err) || !strings.Contains(explain(err), "Another program is using") {
		t.Errorf("port taken: %v", err)
	}

	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := free.Addr().String()
	free.Close()
	t.Setenv("MISE_ADDR", addr)
	if health() == nil {
		t.Fatal("healthy before it was started")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	ready := false
	err = serve(ctx, log, args(addr), func() {
		ready = true
		if err := health(); err != nil {
			t.Errorf("ready, but %v", err)
		}
		cancel()
	})
	if err != nil || !ready {
		t.Errorf("serve: %v, ready %v", err, ready)
	}
}
