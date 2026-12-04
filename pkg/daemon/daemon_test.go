/*
 * Copyright (c) 2026. Nydus Developers. All rights reserved.
 *
 * SPDX-License-Identifier: Apache-2.0
 */

package daemon

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/containerd/nydus-snapshotter/config"
	"github.com/containerd/nydus-snapshotter/config/daemonconfig"
	"github.com/containerd/nydus-snapshotter/pkg/auth"
	"github.com/containerd/nydus-snapshotter/pkg/metrics/tool"
	"github.com/containerd/nydus-snapshotter/pkg/rafs"
)

func TestMain(m *testing.M) {
	// Initialize global config so DumpFile does not panic.
	cfg := &config.SnapshotterConfig{}
	cfg.Root = os.TempDir()
	_ = config.ProcessConfigurations(cfg)
	os.Exit(m.Run())
}

// minimalFuseConfig returns the minimal valid FuseDaemonConfig JSON for tests.
func minimalFuseConfig() []byte {
	cfg := daemonconfig.FuseDaemonConfig{
		Device: &daemonconfig.DeviceConfig{},
		Mode:   "direct",
	}
	cfg.Device.Backend.BackendType = "registry"
	b, _ := json.Marshal(cfg)
	return b
}

func TestUpdateAuthConfig(t *testing.T) {
	tests := []struct {
		name         string
		shared       bool
		snapshotID   string
		kc           *auth.PassKeyChain
		wantAPICall  bool
		wantAPIID    string
		wantDiskAuth string // expected Auth field on disk after update
	}{
		{
			name:         "shared daemon with basic auth",
			shared:       true,
			snapshotID:   "snap-1",
			kc:           &auth.PassKeyChain{Username: "user", Password: "pass"},
			wantAPICall:  true,
			wantAPIID:    "/snap-1",
			wantDiskAuth: "dXNlcjpwYXNz", // base64("user:pass")
		},
		{
			name:         "dedicated daemon with basic auth",
			shared:       false,
			snapshotID:   "",
			kc:           &auth.PassKeyChain{Username: "user", Password: "pass"},
			wantAPICall:  true,
			wantAPIID:    "/",
			wantDiskAuth: "dXNlcjpwYXNz",
		},
		{
			name:        "bearer token skips API call",
			shared:      false,
			snapshotID:  "",
			kc:          &auth.PassKeyChain{Username: "", Password: "mytoken"},
			wantAPICall: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()

			// Write minimal fuse config to the expected path.
			var configFile string
			if tt.shared && tt.snapshotID != "" {
				configFile = filepath.Join(dir, tt.snapshotID, "config.json")
			} else {
				configFile = filepath.Join(dir, "config.json")
			}
			require.NoError(t, os.MkdirAll(filepath.Dir(configFile), 0o755))
			require.NoError(t, os.WriteFile(configFile, minimalFuseConfig(), 0o644))

			// Set up mock API server.
			var apiCalled bool
			var gotID string
			var gotBody map[string]string

			sock := filepath.Join(dir, "api.sock")
			ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				apiCalled = true
				gotID = r.URL.Query().Get("id")
				_ = json.NewDecoder(r.Body).Decode(&gotBody)
				w.WriteHeader(http.StatusNoContent)
			}))
			listener, err := net.Listen("unix", sock)
			require.NoError(t, err)
			ts.Listener = listener
			ts.Start()
			defer ts.Close()

			// Build a daemon with the right state.
			var daemonMode config.DaemonMode
			if tt.shared {
				daemonMode = config.DaemonModeShared
			} else {
				daemonMode = config.DaemonModeDedicated
			}

			d := &Daemon{
				States: ConfigState{
					ConfigDir:  dir,
					FsDriver:   config.FsDriverFusedev,
					DaemonMode: daemonMode,
					APISocket:  sock,
				},
			}
			// Pre-create client to avoid WaitUntilSocketExisted.
			client, err := NewNydusClient(sock)
			require.NoError(t, err)
			d.client = client

			err = d.UpdateAuthConfig(tt.snapshotID, tt.kc)
			require.NoError(t, err)

			assert.Equal(t, tt.wantAPICall, apiCalled)
			if tt.wantAPICall {
				assert.Equal(t, tt.wantAPIID, gotID)
				assert.Equal(t, tt.kc.ToBase64(), gotBody["registry_auth"])
			}

			// Verify config file was updated on disk.
			if tt.wantDiskAuth != "" {
				cfg, err := daemonconfig.LoadFuseConfig(configFile)
				require.NoError(t, err)
				assert.Equal(t, tt.wantDiskAuth, cfg.Device.Backend.Config.Auth)
			}
		})
	}
}

// TestRemoveRafsInstanceRefcount checks that a duplicate Umount for an
// already-removed snapshot does not decrement the daemon refcount a second
// time. AddRafsInstance only IncRef()s when it adds, so RemoveRafsInstance
// must only DecRef() when the instance was really cached.
func TestRemoveRafsInstanceRefcount(t *testing.T) {
	d := &Daemon{
		States:    ConfigState{ID: "daemon-1"},
		RafsCache: rafs.NewRafsCache(),
	}

	r := &rafs.Rafs{SnapshotID: "snap-1", ImageID: "example.com/foo:latest"}
	d.AddRafsInstance(r)
	assert.Equal(t, int32(1), d.GetRef())
	assert.Equal(t, 1, d.RafsCache.Len())

	// First Umount: instance is cached, so it drops the reference.
	d.RemoveRafsInstance(r.SnapshotID)
	assert.Equal(t, int32(0), d.GetRef())
	assert.Equal(t, 0, d.RafsCache.Len())

	// Duplicate Umount for the same snapshot must be a no-op on the refcount.
	d.RemoveRafsInstance(r.SnapshotID)
	assert.Equal(t, int32(0), d.GetRef())
	assert.Equal(t, 0, d.RafsCache.Len())
}

func TestCleanupOrphanedRafsConfigs(t *testing.T) {
	configDir := t.TempDir()
	d := &Daemon{
		States: ConfigState{
			ConfigDir:  configDir,
			DaemonMode: config.DaemonModeShared,
		},
		RafsCache: rafs.NewRafsCache(),
	}
	d.RafsCache.Add(&rafs.Rafs{SnapshotID: "active"})

	for _, id := range []string{"active", "orphan"} {
		dir := filepath.Join(configDir, id)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "config.json"), []byte("{}"), 0o644))
	}
	otherDir := filepath.Join(configDir, "not-a-rafs-config")
	require.NoError(t, os.MkdirAll(otherDir, 0o755))

	require.NoError(t, d.CleanupOrphanedRafsConfigs())
	assert.DirExists(t, filepath.Join(configDir, "active"))
	assert.NoDirExists(t, filepath.Join(configDir, "orphan"))
	assert.DirExists(t, otherDir)
}

func TestTerminateOnlySignalsTheRecordedProcess(t *testing.T) {
	startVictim := func(t *testing.T) *exec.Cmd {
		cmd := exec.Command("sleep", "60")
		require.NoError(t, cmd.Start())
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		})
		return cmd
	}
	alive := func(pid int) bool {
		state, err := tool.GetProcessRunningState(pid)
		return err == nil && state != "Z"
	}

	t.Run("mismatched start time is not signaled", func(t *testing.T) {
		cmd := startVictim(t)
		d := &Daemon{States: ConfigState{ID: "d1"}}
		d.RecordProcess(cmd.Process.Pid)
		require.NotZero(t, d.States.ProcessStartTime)
		// A record whose PID has been recycled by another process: same PID,
		// different start time.
		d.States.ProcessStartTime++

		require.NoError(t, d.Terminate())
		assert.True(t, alive(cmd.Process.Pid))
	})

	t.Run("record without start time keeps the pre-check behavior", func(t *testing.T) {
		cmd := startVictim(t)
		d := &Daemon{States: ConfigState{
			ID:        "d2",
			ProcessID: cmd.Process.Pid,
		}}

		require.NoError(t, d.Terminate())
		_, err := cmd.Process.Wait()
		require.NoError(t, err)
		assert.False(t, alive(cmd.Process.Pid))
	})

	t.Run("recorded process is signaled", func(t *testing.T) {
		cmd := startVictim(t)
		d := &Daemon{States: ConfigState{ID: "d3"}}
		d.RecordProcess(cmd.Process.Pid)

		require.NoError(t, d.Terminate())
		_, err := cmd.Process.Wait()
		require.NoError(t, err)
		assert.False(t, alive(cmd.Process.Pid))
	})
}

func TestRecordProcessResetsStaleStartTime(t *testing.T) {
	cmd := exec.Command("sleep", "60")
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})

	d := &Daemon{States: ConfigState{ID: "d4"}}
	d.RecordProcess(cmd.Process.Pid)
	require.NotZero(t, d.States.ProcessStartTime)

	// Restart/failover reuses the same Daemon: recording a process whose
	// start time cannot be read must clear the previously recorded start
	// time, or IsRecordedProcess would compare the new PID against the
	// stale value and Terminate would permanently skip this daemon.
	gone := exec.Command("true")
	require.NoError(t, gone.Start())
	require.NoError(t, gone.Wait())
	d.RecordProcess(gone.Process.Pid)

	assert.Equal(t, gone.Process.Pid, d.States.ProcessID)
	assert.Zero(t, d.States.ProcessStartTime)
	pid, ok := d.VerifiedPid()
	assert.True(t, ok)
	assert.Equal(t, gone.Process.Pid, pid)
}

func TestWaitForExitOnlyWaitsForRecordedProcess(t *testing.T) {
	t.Run("mismatched start time is not waited on", func(t *testing.T) {
		cmd := exec.Command("sleep", "60")
		require.NoError(t, cmd.Start())
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		})

		d := &Daemon{States: ConfigState{ID: "d5"}}
		d.RecordProcess(cmd.Process.Pid)
		require.NotZero(t, d.States.ProcessStartTime)
		d.States.ProcessStartTime++

		done := make(chan error, 1)
		go func() {
			done <- d.WaitForExit()
		}()

		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(2 * time.Second):
			t.Fatal("WaitForExit blocked on a child process with mismatched start time")
		}

		state, err := tool.GetProcessRunningState(cmd.Process.Pid)
		require.NoError(t, err)
		assert.NotEqual(t, "Z", state)
	})

	t.Run("unreaped zombie of recorded process is reaped", func(t *testing.T) {
		cmd := exec.Command("sleep", "60")
		require.NoError(t, cmd.Start())
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		})

		d := &Daemon{States: ConfigState{ID: "d6"}}
		d.RecordProcess(cmd.Process.Pid)
		require.NotZero(t, d.States.ProcessStartTime)

		require.NoError(t, cmd.Process.Kill())
		require.Eventually(t, func() bool {
			zombie, err := tool.IsZombieProcess(cmd.Process.Pid)
			return err == nil && zombie
		}, 2*time.Second, 10*time.Millisecond)

		require.NoError(t, d.WaitForExit())

		// The child was already reaped by WaitForExit, so Wait returns ECHILD.
		_, err := cmd.Process.Wait()
		assert.Error(t, err)
	})
}

func TestVerifiedPidConcurrentWithRecordProcess(t *testing.T) {
	d := &Daemon{States: ConfigState{ID: "d7"}}
	selfPid := os.Getpid()
	d.RecordProcess(selfPid)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			d.Lock()
			d.RecordProcess(selfPid)
			d.Unlock()
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			pid, ok := d.VerifiedPid()
			assert.True(t, ok)
			assert.Equal(t, selfPid, pid)
		}
	}()
	wg.Wait()
}
