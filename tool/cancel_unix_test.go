//go:build unix

package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestReadCanceledWhileNamedPipeBlocks(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "pipe")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("mkfifo unavailable: %v", err)
	}
	release := make(chan struct{})
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		w, err := os.OpenFile(fifo, os.O_WRONLY, 0)
		if err != nil {
			return
		}
		<-release
		_ = w.Close()
	}()
	ctx, cancel := context.WithCancel(context.Background())
	timer := time.AfterFunc(100*time.Millisecond, cancel)
	defer timer.Stop()
	raw, _ := json.Marshal(map[string]any{"file_path": "pipe"})
	errc := make(chan error, 1)
	start := time.Now()
	go func() {
		_, err := NewRead().Call(ctx, raw, &ToolContext{WorkingDir: dir})
		errc <- err
	}()
	var err error
	select {
	case err = <-errc:
	case <-time.After(4 * time.Second):
		close(release)
		t.Fatal("Read did not return after ctx cancellation on a blocked named pipe")
	}
	close(release)
	select {
	case <-writerDone:
	case <-time.After(time.Second):
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Read error = %v, want context.Canceled", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("canceled Read took %v", elapsed)
	}
}

func TestRipgrepResolutionCancelsAndReleasesLock(t *testing.T) {
	bin := t.TempDir()
	marker := filepath.Join(t.TempDir(), "started")
	script := "#!/bin/sh\n: > '" + marker + "'\nexec /bin/sleep 30\n"
	if err := os.WriteFile(filepath.Join(bin, "npm"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	t.Setenv("NORMA_DISABLE_RIPGREP", "")
	t.Setenv("NORMA_RIPGREP_NO_INSTALL", "")
	rgMu.Lock()
	prevPath, prevDone, prevResolving := rgPath, rgDone, rgResolving
	rgPath, rgDone, rgResolving = "", false, nil
	rgMu.Unlock()
	t.Cleanup(func() {
		rgMu.Lock()
		rgPath, rgDone, rgResolving = prevPath, prevDone, prevResolving
		rgMu.Unlock()
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		p, err := ripgrepPath(ctx)
		if err == nil && p != "" {
			err = fmt.Errorf("unexpected rg path %q", p)
		}
		done <- err
	}()
	waitForTestFile(t, marker, 3*time.Second)
	lockFree := make(chan struct{})
	go func() {
		rgMu.Lock()
		rgMu.Unlock()
		close(lockFree)
	}()
	select {
	case <-lockFree:
	case <-time.After(time.Second):
		cancel()
		t.Fatal("rgMu held during npm resolution")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("ripgrepPath error = %v, want context.Canceled", err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("ripgrepPath did not return after context cancellation")
	}
}

func waitForTestFile(t *testing.T, path string, limit time.Duration) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", path)
}
