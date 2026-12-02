// Copyright 2026 The gVisor Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package client

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/runsc/config"
	"gvisor.dev/gvisor/runsc/container"
	"gvisor.dev/gvisor/runsc/sandbox"
)

func TestClientNew(t *testing.T) {
	// Test New with nil config
	cNil := New(nil)
	if got, want := cNil.RootDir(), config.DefaultRootDir(); got != want {
		t.Errorf("New(nil).RootDir() = %q, want %q", got, want)
	}

	// Test New with empty RootDir
	cEmpty := New(&config.Config{})
	if got, want := cEmpty.RootDir(), config.DefaultRootDir(); got != want {
		t.Errorf("New(&Config{}).RootDir() = %q, want %q", got, want)
	}

	// Test New with config
	conf := &config.Config{
		RootDir: "/tmp/runsc-test",
		Debug:   true,
	}
	c := New(conf)
	if got := c.RootDir(); got != "/tmp/runsc-test" {
		t.Errorf("RootDir() = %q, want %q", got, "/tmp/runsc-test")
	}
	if got := c.Config(); got != conf {
		t.Errorf("Config() = %v, want %v", got, conf)
	}
	if !c.Config().Debug {
		t.Errorf("Config().Debug = false, want true")
	}

	// Test NewFromRootDir
	cRoot := NewFromRootDir("/tmp/custom-root")
	if got := cRoot.RootDir(); got != "/tmp/custom-root" {
		t.Errorf("NewFromRootDir().RootDir() = %q, want %q", got, "/tmp/custom-root")
	}
}

func TestClientLoadNonExistent(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "runsc-client-test-")
	if err != nil {
		t.Fatalf("MkdirTemp failed: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	c := NewFromRootDir(tmpDir)
	_, err = c.Load(context.Background(), "nonexistent-container-id", container.LoadOpts{})
	if err == nil {
		t.Fatalf("Load() expected error for nonexistent container, got nil")
	}
}

func TestClientPauseResumeStateNonExistent(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "runsc-client-test-")
	if err != nil {
		t.Fatalf("MkdirTemp failed: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	c := NewFromRootDir(tmpDir)
	ctx := context.Background()

	if err := c.Pause(ctx, "nonexistent"); err == nil {
		t.Errorf("Pause() expected error for nonexistent container, got nil")
	}
	if err := c.Resume(ctx, "nonexistent"); err == nil {
		t.Errorf("Resume() expected error for nonexistent container, got nil")
	}
	if _, err := c.State(ctx, "nonexistent"); err == nil {
		t.Errorf("State() expected error for nonexistent container, got nil")
	}
	if _, err := c.Spec(ctx, "nonexistent"); err == nil {
		t.Errorf("Spec() expected error for nonexistent container, got nil")
	}
	if err := c.Kill(ctx, "nonexistent", KillOpts{}); err == nil || !strings.Contains(err.Error(), `loading container "nonexistent"`) {
		t.Errorf("Kill() expected loading error for nonexistent container, got %v", err)
	}
}

func TestClientListEmpty(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "runsc-client-test-")
	if err != nil {
		t.Fatalf("MkdirTemp failed: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	c := NewFromRootDir(tmpDir)
	list, err := c.List(context.Background())
	if err != nil {
		t.Fatalf("List() unexpected error: %v", err)
	}
	if len(list) != 0 {
		t.Errorf("List() returned %d items, want 0", len(list))
	}
}

func TestClientContextCancellation(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "runsc-client-test-")
	if err != nil {
		t.Fatalf("MkdirTemp failed: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	c := NewFromRootDir(tmpDir)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err = c.Load(ctx, "any-id", container.LoadOpts{})
	if err != context.Canceled {
		t.Errorf("Load() with canceled context: got %v, want %v", err, context.Canceled)
	}

	_, err = c.List(ctx)
	if err != context.Canceled {
		t.Errorf("List() with canceled context: got %v, want %v", err, context.Canceled)
	}

	if err := c.Kill(ctx, "any-id", KillOpts{}); err != context.Canceled {
		t.Errorf("Kill() with canceled context: got %v, want %v", err, context.Canceled)
	}
	if err := c.KillContainer(ctx, &container.Container{ID: "any-id"}, KillOpts{}); err != context.Canceled {
		t.Errorf("KillContainer() with canceled context: got %v, want %v", err, context.Canceled)
	}
}

func TestClientKillOptsValidation(t *testing.T) {
	ctx := context.Background()
	c := New(nil)
	// A container that was never started: signal delivery to it fails with
	// a status error, which is distinct from every validation error.
	cont := &container.Container{ID: "fake"}

	for _, tc := range []struct {
		name    string
		opts    KillOpts
		wantErr string
	}{
		{name: "all+pid", opts: KillOpts{All: true, PID: 1}, wantErr: "at most one of"},
		{name: "all+pgid", opts: KillOpts{All: true, PGID: 1}, wantErr: "at most one of"},
		{name: "pid+pgid", opts: KillOpts{PID: 1, PGID: 1}, wantErr: "at most one of"},
		{name: "negative pid", opts: KillOpts{PID: -1}, wantErr: "invalid pid"},
		{name: "negative pgid", opts: KillOpts{PGID: -1}, wantErr: "invalid pgid"},
		{name: "negative signal", opts: KillOpts{Signal: -1}, wantErr: "invalid signal"},
		{name: "signal too large", opts: KillOpts{Signal: unix.Signal(linux.SignalMaximum + 1)}, wantErr: "invalid signal"},
		// Valid options reach signal delivery, which fails on the status
		// with a message that names the targeted kind of process.
		{name: "init", opts: KillOpts{Signal: unix.SIGTERM}, wantErr: "cannot signal container"},
		{name: "signal 0", opts: KillOpts{}, wantErr: "cannot signal container"},
		{name: "all", opts: KillOpts{All: true, Signal: unix.SIGKILL}, wantErr: "cannot signal container"},
		{name: "pid", opts: KillOpts{PID: 1, Signal: unix.SIGKILL}, wantErr: "cannot signal a process inside"},
		{name: "pgid", opts: KillOpts{PGID: 1, Signal: unix.SIGKILL}, wantErr: "cannot signal a process group inside"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := c.KillContainer(ctx, cont, tc.opts)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("KillContainer(%+v) = %v, want error containing %q", tc.opts, err, tc.wantErr)
			}
			// Kill validates before it loads the container, so invalid
			// options fail the same way for an ID that does not exist.
			if strings.HasPrefix(tc.wantErr, "cannot signal") {
				return
			}
			err = c.Kill(ctx, "nonexistent", tc.opts)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("Kill(%+v) = %v, want error containing %q", tc.opts, err, tc.wantErr)
			}
		})
	}

	if err := c.KillContainer(ctx, nil, KillOpts{}); err == nil {
		t.Errorf("KillContainer(nil) = nil, want error")
	}
}

func writeStateFile(t *testing.T, rootDir, sbID, cid string, status container.Status) {
	t.Helper()
	path := filepath.Join(rootDir, fmt.Sprintf("%s_sandbox:%s.state", cid, sbID))
	state := fmt.Sprintf(`{"id":%q,"status":%q,"sandbox":{"id":%q,"noRootContainer":true}}`, cid, status, sbID)
	if err := os.WriteFile(path, []byte(state), 0644); err != nil {
		t.Fatalf("error writing state file %q: %v", path, err)
	}
}

// TestClientDeleteRunningRequiresForce checks that deleting a running
// container needs Force, except for a sandbox with no containers running.
func TestClientDeleteRunningRequiresForce(t *testing.T) {
	for _, tc := range []struct {
		name            string
		noRootContainer bool
		// subcontainers holds the status of each container in the sandbox.
		subcontainers []container.Status
		wantErr       bool
	}{
		{name: "regular container", wantErr: true},
		{name: "empty sandbox", noRootContainer: true},
		{name: "created container", noRootContainer: true, subcontainers: []container.Status{container.Created}},
		{name: "stopped container", noRootContainer: true, subcontainers: []container.Status{container.Stopped}},
		{name: "paused container", noRootContainer: true, subcontainers: []container.Status{container.Stopped, container.Paused}, wantErr: true},
		// No sandbox process backs these state files, so the refresh marks the
		// container stopped.
		{name: "stale running container", noRootContainer: true, subcontainers: []container.Status{container.Running}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rootDir := t.TempDir()
			const sbID = "sandbox"
			writeStateFile(t, rootDir, sbID, sbID, container.Running)
			for i, status := range tc.subcontainers {
				writeStateFile(t, rootDir, sbID, fmt.Sprintf("cont%d", i), status)
			}

			c := &container.Container{
				ID:     sbID,
				Status: container.Running,
				Sandbox: &sandbox.Sandbox{
					ID:              sbID,
					NoRootContainer: tc.noRootContainer,
				},
			}
			err := NewFromRootDir(rootDir).requireForce(c)
			if gotErr := err != nil; gotErr != tc.wantErr {
				t.Errorf("requireForce() = %v, wantErr: %t", err, tc.wantErr)
			}
		})
	}
}

func TestClientDeleteNonExistent(t *testing.T) {
	c := NewFromRootDir(t.TempDir())
	ctx := context.Background()
	if err := c.Delete(ctx, "nonexistent", DeleteOpts{}); err == nil {
		t.Errorf("Delete() without Force: want error, got nil")
	}
	if err := c.Delete(ctx, "nonexistent", DeleteOpts{Force: true}); err != nil {
		t.Errorf("Delete() with Force: got %v, want nil", err)
	}
}
