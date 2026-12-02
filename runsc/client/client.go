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

// Package client provides programmatic access to gVisor sandboxes and
// containers without spawning runsc subprocesses.
package client

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"sync"

	specs "github.com/opencontainers/runtime-spec/specs-go"
	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/runsc/config"
	"gvisor.dev/gvisor/runsc/container"
)

// Client provides programmatic access to containers managed in a runsc root directory.
type Client struct {
	conf *config.Config

	// mu protects handles. handles is nil unless the Client is cached.
	mu      sync.Mutex
	handles map[string]*handle
}

// New creates a new Client configured with the specified Config.
// If conf is nil or has an empty RootDir, config.DefaultRootDir() is used.
func New(conf *config.Config) *Client {
	if conf == nil {
		conf = &config.Config{}
	}
	if conf.RootDir == "" {
		conf.RootDir = config.DefaultRootDir()
	}
	return &Client{conf: conf}
}

// NewFromRootDir creates a new Client configured for the specified root directory.
// If rootDir is empty, config.DefaultRootDir() is used.
func NewFromRootDir(rootDir string) *Client {
	return New(&config.Config{RootDir: rootDir})
}

// RootDir returns the root directory associated with this client.
func (c *Client) RootDir() string {
	return c.conf.RootDir
}

// Config returns the configuration associated with this client.
func (c *Client) Config() *config.Config {
	return c.conf
}

// Load loads a container by ID from the root directory. A container loaded
// with LoadOpts.ReadOnly may only be passed to methods that do not change it.
func (c *Client) Load(ctx context.Context, id string, opts container.LoadOpts) (*container.Container, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return container.Load(c.conf.RootDir, container.FullID{ContainerID: id}, opts)
}

// List returns the full IDs of all containers in the root directory.
func (c *Client) List(ctx context.Context) ([]container.FullID, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return container.List(c.conf.RootDir)
}

// State returns the OCI state metadata for the container with the given ID.
// A cached Client refreshes the status of its cached container from the
// sandbox instead of reading the state file.
func (c *Client) State(ctx context.Context, id string) (specs.State, error) {
	if err := ctx.Err(); err != nil {
		return specs.State{}, err
	}
	if c.handles == nil {
		cont, err := c.Load(ctx, id, container.LoadOpts{ReadOnly: true})
		if err != nil {
			return specs.State{}, fmt.Errorf("loading container %q: %w", id, err)
		}
		return cont.State(), nil
	}
	cont, done, err := c.acquire(ctx, id)
	if err != nil {
		return specs.State{}, err
	}
	defer done()
	switch cont.Status {
	case container.Created, container.Running:
		if err := cont.CheckStopped(); err != nil {
			return specs.State{}, fmt.Errorf("checking container %q: %w", id, err)
		}
	}
	return cont.State(), nil
}

// Spec returns the OCI specification for the container with the given ID.
func (c *Client) Spec(ctx context.Context, id string) (*specs.Spec, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cont, err := c.Load(ctx, id, container.LoadOpts{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("loading container %q: %w", id, err)
	}
	return cont.Spec, nil
}

// Pause pauses the container with the given ID.
func (c *Client) Pause(ctx context.Context, id string) error {
	cont, done, err := c.acquire(ctx, id)
	if err != nil {
		return err
	}
	defer done()
	return cont.Pause()
}

// Resume resumes the container with the given ID.
func (c *Client) Resume(ctx context.Context, id string) error {
	cont, done, err := c.acquire(ctx, id)
	if err != nil {
		return err
	}
	defer done()
	return cont.Resume()
}

// KillOpts configures signal delivery to a container.
//
// At most one of All, PID, and PGID may be set. If none is set, the signal is
// delivered to the container's init process.
type KillOpts struct {
	// Signal is the signal to deliver. Signal 0 delivers nothing and only
	// checks that the target exists; for a container in the Created state
	// it reports success without checking anything.
	Signal unix.Signal

	// All delivers the signal to all processes in the container.
	All bool

	// PID delivers the signal to the process with this PID in the sandbox's
	// root PID namespace.
	PID int32

	// PGID delivers the signal to all processes in the process group with
	// this PGID in the sandbox's root PID namespace.
	PGID int32
}

// Validate returns an error if the options cannot be delivered. Kill and
// KillContainer call it before they act on the options.
func (o KillOpts) Validate() error {
	if o.Signal < 0 || o.Signal > linux.SignalMaximum {
		return fmt.Errorf("invalid signal %d", o.Signal)
	}
	if o.PID < 0 {
		return fmt.Errorf("invalid pid %d", o.PID)
	}
	if o.PGID < 0 {
		return fmt.Errorf("invalid pgid %d", o.PGID)
	}
	modes := 0
	if o.All {
		modes++
	}
	if o.PID != 0 {
		modes++
	}
	if o.PGID != 0 {
		modes++
	}
	if modes > 1 {
		return fmt.Errorf("at most one of all, pid, and pgid may be set")
	}
	return nil
}

// Kill delivers a signal to the container with the given ID, or to a process
// or process group in it. ctx is checked before the container is loaded; the
// signal delivery itself does not stop when ctx is canceled.
func (c *Client) Kill(ctx context.Context, id string, opts KillOpts) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := opts.Validate(); err != nil {
		return err
	}
	cont, done, err := c.acquire(ctx, id)
	if err != nil {
		return err
	}
	defer done()
	return c.KillContainer(ctx, cont, opts)
}

// KillContainer is Kill for a caller that already holds a loaded container.
// cont must not have been loaded with LoadOpts.ReadOnly. ctx is checked on
// entry; the signal delivery itself does not stop when ctx is canceled.
func (c *Client) KillContainer(ctx context.Context, cont *container.Container, opts KillOpts) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if cont == nil {
		return fmt.Errorf("container is nil")
	}
	if err := opts.Validate(); err != nil {
		return err
	}
	switch {
	case opts.PID != 0:
		if err := cont.SignalProcess(opts.Signal, opts.PID); err != nil {
			return fmt.Errorf("signaling pid %d in container %q: %w", opts.PID, cont.ID, err)
		}
	case opts.PGID != 0:
		if err := cont.SignalProcessGroup(opts.Signal, opts.PGID); err != nil {
			return fmt.Errorf("signaling process group %d in container %q: %w", opts.PGID, cont.ID, err)
		}
	default:
		if err := cont.SignalContainer(opts.Signal, opts.All); err != nil {
			return fmt.Errorf("signaling container %q: %w", cont.ID, err)
		}
	}
	return nil
}

// DeleteOpts configures container deletion.
type DeleteOpts struct {
	// Force deletes the container even if it is running, and ignores a
	// container that does not exist.
	Force bool
}

// Delete destroys the container with the given ID and the resources it holds.
func (c *Client) Delete(ctx context.Context, id string, opts DeleteOpts) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cont, done, err := c.acquire(ctx, id)
	if err != nil {
		c.forgetIfGone(id, err)
		if errors.Is(err, fs.ErrNotExist) && opts.Force {
			return nil
		}
		return err
	}
	defer done()
	err = c.DeleteContainer(ctx, cont, opts)
	if err == nil {
		c.forget(id)
	}
	return err
}

// DeleteContainer is Delete for a caller that already holds a loaded
// container. cont must not have been loaded with LoadOpts.ReadOnly.
func (c *Client) DeleteContainer(ctx context.Context, cont *container.Container, opts DeleteOpts) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if cont == nil {
		return fmt.Errorf("container is nil")
	}
	if !opts.Force && cont.Status != container.Created && cont.Status != container.Stopped {
		if err := c.requireForce(cont); err != nil {
			return err
		}
	}
	if err := cont.Destroy(); err != nil {
		return fmt.Errorf("destroying container %q: %w", cont.ID, err)
	}
	return nil
}

// requireForce returns an error unless the target is a sandbox with no root
// container and no containers running.
func (c *Client) requireForce(cont *container.Container) error {
	if cont.Sandbox == nil || !cont.Sandbox.NoRootContainer || !cont.Sandbox.IsRootContainer(cont.ID) {
		return fmt.Errorf("cannot delete container %q that is not stopped without force", cont.ID)
	}
	containers, err := container.LoadSandbox(c.conf.RootDir, cont.Sandbox.ID, container.LoadOpts{ReadOnly: true})
	if err != nil {
		return fmt.Errorf("loading containers of sandbox %q: %w", cont.Sandbox.ID, err)
	}
	for _, sc := range containers {
		if sc.ID == cont.ID {
			continue
		}
		// LoadSandbox does not refresh the status.
		if sc.Status == container.Running {
			if err := sc.CheckStopped(); err != nil {
				return fmt.Errorf("checking status of container %q: %w", sc.ID, err)
			}
		}
		if sc.Status == container.Running || sc.Status == container.Paused {
			return fmt.Errorf("cannot delete sandbox %q while container %q is running without force", cont.Sandbox.ID, sc.ID)
		}
	}
	return nil
}
