//go:build !windows

/*
 * Copyright (c) 2026. Nydus Developers. All rights reserved.
 *
 * SPDX-License-Identifier: Apache-2.0
 */

package converter

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	envUnpackHelperMode = "NYDUS_TEST_UNPACK_HELPER_MODE"
	envUnpackHelperDir  = "NYDUS_TEST_UNPACK_HELPER_DIR"
)

func TestMain(m *testing.M) {
	if mode := os.Getenv(envUnpackHelperMode); mode != "" {
		os.Exit(runUnpackHelper(mode, os.Getenv(envUnpackHelperDir), os.Args[1:]))
	}
	os.Exit(m.Run())
}

func runUnpackHelper(mode, dir string, args []string) int {
	var outputPath string
	for i := 0; i < len(args)-1; i++ {
		if args[i] == "--output" {
			outputPath = args[i+1]
			break
		}
	}
	if dir != "" {
		_ = os.WriteFile(filepath.Join(dir, "pid"), []byte(strconv.Itoa(os.Getpid())), 0600)
	}

	switch mode {
	case "fail-before-open":
		return 17
	case "block-until-killed":
		select {}
	case "write-forever":
		f, err := os.OpenFile(outputPath, os.O_WRONLY, 0)
		if err != nil {
			return 91
		}
		defer f.Close()
		chunk := make([]byte, 64<<10)
		for {
			if _, err := f.Write(chunk); err != nil {
				return 92
			}
		}
	case "eof-then-exit-error":
		f, err := os.OpenFile(outputPath, os.O_WRONLY, 0)
		if err != nil {
			return 93
		}
		if _, err := io.WriteString(f, "partial tar stream"); err != nil {
			_ = f.Close()
			return 94
		}
		if err := f.Close(); err != nil {
			return 95
		}
		// Give the reader a moment to observe EOF before exiting non-zero.
		time.Sleep(50 * time.Millisecond)
		return 23
	case "success":
		f, err := os.OpenFile(outputPath, os.O_WRONLY, 0)
		if err != nil {
			return 96
		}
		if _, err := io.WriteString(f, "expected tar stream"); err != nil {
			_ = f.Close()
			return 97
		}
		if err := f.Close(); err != nil {
			return 98
		}
		return 0
	default:
		return 99
	}
}

type fakeNydusReaderAt struct {
	*bytes.Reader
}

func (fakeNydusReaderAt) Close() error { return nil }

// makeFakeNydusBlob builds a minimal Nydus-formatted tar stream containing an
// image.boot entry (data followed by its 512-byte tar header).
func makeFakeNydusBlob(t *testing.T) fakeNydusReaderAt {
	t.Helper()
	payload := []byte("fake-bootstrap")
	var hdr bytes.Buffer
	tw := tar.NewWriter(&hdr)
	if err := tw.WriteHeader(&tar.Header{
		Name: EntryBootstrap,
		Size: int64(len(payload)),
		Mode: 0600,
	}); err != nil {
		t.Fatal(err)
	}
	return fakeNydusReaderAt{bytes.NewReader(append(payload, hdr.Bytes()[:512]...))}
}

func startUnpackHelper(t *testing.T, ctx context.Context, mode string, dest io.Writer) (string, <-chan error) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(envUnpackHelperMode, mode)
	t.Setenv(envUnpackHelperDir, dir)

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	errCh := make(chan error, 1)
	blob := makeFakeNydusBlob(t)
	go func() {
		errCh <- Unpack(ctx, blob, dest, UnpackOption{
			BuilderPath: exe,
			WorkDir:     dir,
		})
	}()
	return dir, errCh
}

func waitForHelperPID(t *testing.T, dir string, errCh <-chan error) int {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		if data, err := os.ReadFile(filepath.Join(dir, "pid")); err == nil {
			pid, err := strconv.Atoi(string(data))
			if err != nil {
				t.Fatal(err)
			}
			return pid
		}
		select {
		case <-deadline:
			select {
			case err := <-errCh:
				t.Fatalf("Unpack finished before helper recorded PID: %v", err)
			default:
				t.Fatal("timed out waiting for unpack helper to start")
			}
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func waitForUnpackResult(t *testing.T, pid int, errCh <-chan error) error {
	t.Helper()
	select {
	case err := <-errCh:
		if pid > 0 {
			if killErr := syscall.Kill(pid, 0); !errors.Is(killErr, syscall.ESRCH) {
				_ = syscall.Kill(pid, syscall.SIGKILL)
				t.Errorf("Unpack returned without reaping helper process %d: %v", pid, killErr)
			}
		}
		return err
	case <-time.After(3 * time.Second):
		if pid > 0 {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
		t.Fatal("Unpack hung")
		return nil
	}
}

func TestUnpackSuccessStreamsOutput(t *testing.T) {
	var out bytes.Buffer
	dir, errCh := startUnpackHelper(t, context.Background(), "success", &out)
	err := waitForUnpackResult(t, 0, errCh)
	if err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}
	if got := out.String(); got != "expected tar stream" {
		t.Fatalf("unexpected output: %q", got)
	}
	leftovers, err := filepath.Glob(filepath.Join(dir, "nydus-converter-*"))
	if err != nil || len(leftovers) != 0 {
		t.Fatalf("workDir not cleaned up: %v, %v", leftovers, err)
	}
}

func TestUnpackPropagatesNonZeroExitAfterEOF(t *testing.T) {
	var out bytes.Buffer
	dir, errCh := startUnpackHelper(t, context.Background(), "eof-then-exit-error", &out)
	pid := waitForHelperPID(t, dir, errCh)
	err := waitForUnpackResult(t, pid, errCh)
	if err == nil {
		t.Fatal("expected error when builder exits non-zero after FIFO EOF, got nil")
	}
	if !strings.Contains(err.Error(), "exit status 23") {
		t.Fatalf("expected builder exit status 23, got %v", err)
	}
}

func TestUnpackPropagatesBuilderFailureBeforeOpeningFIFO(t *testing.T) {
	_, errCh := startUnpackHelper(t, context.Background(), "fail-before-open", io.Discard)
	err := waitForUnpackResult(t, 0, errCh)
	if err == nil {
		t.Fatal("expected builder error, got nil")
	}
	if !strings.Contains(err.Error(), "exit status 17") {
		t.Fatalf("expected builder exit status 17, got %v", err)
	}
}

func TestUnpackCancelsAndReapsBuilderOnContextCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dir, errCh := startUnpackHelper(t, ctx, "block-until-killed", io.Discard)
	pid := waitForHelperPID(t, dir, errCh)
	cancel()

	err := waitForUnpackResult(t, pid, errCh)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	leftovers, err := filepath.Glob(filepath.Join(dir, "nydus-converter-*"))
	if err != nil || len(leftovers) != 0 {
		t.Fatalf("workDir not cleaned up after cancel: %v, %v", leftovers, err)
	}
}

type failingWriter struct{ err error }

func (w failingWriter) Write([]byte) (int, error) { return 0, w.err }

func TestUnpackCancelsAndReapsBuilderOnDestinationError(t *testing.T) {
	destErr := errors.New("destination closed")
	dir, errCh := startUnpackHelper(t, context.Background(), "write-forever", failingWriter{err: destErr})
	pid := waitForHelperPID(t, dir, errCh)

	err := waitForUnpackResult(t, pid, errCh)
	if !errors.Is(err, destErr) {
		t.Fatalf("expected destination error %v, got %v", destErr, err)
	}
}
