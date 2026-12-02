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

	specs "github.com/opencontainers/runtime-spec/specs-go"
	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/state/statefile"
	"gvisor.dev/gvisor/runsc/container"
	"gvisor.dev/gvisor/runsc/sandbox"
	"gvisor.dev/gvisor/runsc/specutils"
)

// SetRunscPath sets the runsc binary that the client starts sandbox and gofer
// processes from. It defaults to the running binary, which is only correct
// when the caller is runsc itself.
func SetRunscPath(path string) {
	specutils.ExePath = path
}

// CreateOpts configures container creation.
type CreateOpts struct {
	// BundleDir is the OCI bundle directory. Its config.json is read when
	// Spec is nil.
	BundleDir string
	// Spec is the OCI spec. When nil, it is read from BundleDir.
	Spec *specs.Spec
	// PIDFile, when set, receives the sandbox PID.
	PIDFile string
	// ConsoleSocket, when set, receives the console FD.
	ConsoleSocket string
	// UserLog is the path of the log for the container user.
	UserLog string
	// NoRootContainer creates a sandbox without a root container.
	NoRootContainer bool
	// CheckpointDirPath prepares the container to be restored from this
	// checkpoint instead of started.
	CheckpointDirPath string
}

func (c *Client) args(id string, opts CreateOpts) (container.Args, error) {
	spec := opts.Spec
	if spec == nil {
		var err error
		spec, err = specutils.ReadSpec(opts.BundleDir, specutils.SpecOpts{Conf: c.conf, NoRootContainer: opts.NoRootContainer})
		if err != nil {
			return container.Args{}, fmt.Errorf("reading spec from %q: %w", opts.BundleDir, err)
		}
	}
	return container.Args{
		ID:                id,
		Spec:              spec,
		BundleDir:         opts.BundleDir,
		ConsoleSocket:     opts.ConsoleSocket,
		PIDFile:           opts.PIDFile,
		UserLog:           opts.UserLog,
		NoRootContainer:   opts.NoRootContainer,
		CheckpointDirPath: opts.CheckpointDirPath,
	}, nil
}

// Create creates a container with the given ID. The container is in the
// Created state until Start or Restore.
func (c *Client) Create(ctx context.Context, id string, opts CreateOpts) (*container.Container, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	args, err := c.args(id, opts)
	if err != nil {
		return nil, err
	}
	cont, err := container.New(c.conf, args)
	if err != nil {
		return nil, fmt.Errorf("creating container %q: %w", id, err)
	}
	return cont, nil
}

// Start starts the created container with the given ID.
func (c *Client) Start(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cont, err := c.Load(ctx, id, container.LoadOpts{})
	if err != nil {
		return fmt.Errorf("loading container %q: %w", id, err)
	}
	return c.StartContainer(ctx, cont)
}

// StartContainer is Start for a caller that already holds a loaded
// container.
func (c *Client) StartContainer(ctx context.Context, cont *container.Container) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := cont.Start(c.conf); err != nil {
		return fmt.Errorf("starting container %q: %w", cont.ID, err)
	}
	return nil
}

// Wait waits for the container with the given ID to exit and returns its
// exit status.
func (c *Client) Wait(ctx context.Context, id string) (unix.WaitStatus, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	cont, err := c.Load(ctx, id, container.LoadOpts{})
	if err != nil {
		return 0, fmt.Errorf("loading container %q: %w", id, err)
	}
	return c.WaitContainer(ctx, cont)
}

// WaitContainer is Wait for a caller that already holds a loaded container.
func (c *Client) WaitContainer(ctx context.Context, cont *container.Container) (unix.WaitStatus, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	ws, err := cont.Wait()
	if err != nil {
		return 0, fmt.Errorf("waiting for container %q: %w", cont.ID, err)
	}
	return ws, nil
}

// CheckpointOpts configures a checkpoint.
type CheckpointOpts struct {
	// ImagePath is the directory that receives the checkpoint image. It is
	// created when it does not exist.
	ImagePath string
	// LeaveRunning resumes the container after the checkpoint instead of
	// stopping it.
	LeaveRunning bool
	// Direct writes the image with O_DIRECT.
	Direct bool
	// Compression selects the image compression. The zero value is the
	// default compression.
	Compression statefile.CompressionLevel
}

// Checkpoint saves the container with the given ID to disk.
func (c *Client) Checkpoint(ctx context.Context, id string, opts CheckpointOpts) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cont, err := c.Load(ctx, id, container.LoadOpts{})
	if err != nil {
		return fmt.Errorf("loading container %q: %w", id, err)
	}
	return c.CheckpointContainer(ctx, cont, opts)
}

// CheckpointContainer is Checkpoint for a caller that already holds a loaded
// container.
func (c *Client) CheckpointContainer(ctx context.Context, cont *container.Container, opts CheckpointOpts) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if opts.ImagePath == "" {
		return fmt.Errorf("ImagePath must be set")
	}
	if err := os.MkdirAll(opts.ImagePath, 0755); err != nil {
		return fmt.Errorf("creating image directory %q: %w", opts.ImagePath, err)
	}
	compression := opts.Compression
	if compression == "" {
		compression = statefile.CompressionLevelDefault
	}
	sopts := sandbox.CheckpointOpts{
		Compression:                compression,
		Resume:                     opts.LeaveRunning,
		Direct:                     opts.Direct,
		SaveRestoreExecContainerID: cont.ID,
	}
	if err := cont.Checkpoint(c.conf, opts.ImagePath, sopts); err != nil {
		return fmt.Errorf("checkpointing container %q: %w", cont.ID, err)
	}
	return nil
}

// RestoreOpts configures a restore.
type RestoreOpts struct {
	// ImagePath is the directory that holds the checkpoint image.
	ImagePath string
	// Create configures the container that is created for the restore when
	// no container with the ID exists. Its CheckpointDirPath is set to
	// ImagePath.
	Create CreateOpts
	// Direct reads the image with O_DIRECT.
	Direct bool
}

// Restore restores the container with the given ID from a checkpoint. When no
// container with the ID exists, one is created from opts.Create first. It
// returns the restored container.
func (c *Client) Restore(ctx context.Context, id string, opts RestoreOpts) (*container.Container, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if opts.ImagePath == "" {
		return nil, fmt.Errorf("ImagePath must be set")
	}
	cont, err := c.Load(ctx, id, container.LoadOpts{})
	if err != nil {
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf("loading container %q: %w", id, err)
		}
		copts := opts.Create
		copts.CheckpointDirPath = opts.ImagePath
		if cont, err = c.Create(ctx, id, copts); err != nil {
			return nil, err
		}
	}
	directIO := sandbox.DirectIOAuto
	if opts.Direct {
		directIO = sandbox.DirectIOOn
	}
	if err := cont.Restore(c.conf, opts.ImagePath, directIO, false /* background */, nil /* networkArgs */); err != nil {
		cont.Destroy()
		return nil, fmt.Errorf("restoring container %q: %w", id, err)
	}
	return cont, nil
}
