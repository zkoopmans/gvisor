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
	"errors"
	"fmt"
	"io/fs"
	"sync"

	"gvisor.dev/gvisor/runsc/config"
	"gvisor.dev/gvisor/runsc/container"
)

// handle is a container that a cached Client has loaded once and keeps.
// Its mutex serializes operations on the container.
type handle struct {
	mu   sync.Mutex
	cont *container.Container
}

// NewCached creates a Client that loads each container once and reuses the
// loaded container for later operations on the same ID. Operations on one
// container run one at a time. The cached container is dropped when it is
// deleted through this Client or when an operation finds that it no longer
// exists on disk.
//
// Before each operation, a cached container picks up the changes that other
// runsc processes saved to its state file, so that several processes can
// share a root directory as they do with the runsc CLI.
func NewCached(conf *config.Config) *Client {
	c := New(conf)
	c.handles = make(map[string]*handle)
	return c
}

// Cached returns true if the Client reuses loaded containers.
func (c *Client) Cached() bool {
	return c.handles != nil
}

// acquire returns the container with the given ID and a function that must
// be called when the operation on it is done. For a Client that is not
// cached, it loads the container and done is a no-op. For a cached Client,
// it loads the container on first use and holds the container's handle
// until done is called.
func (c *Client) acquire(ctx context.Context, id string) (cont *container.Container, done func(), err error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if c.handles == nil {
		cont, err := container.Load(c.conf.RootDir, container.FullID{ContainerID: id}, container.LoadOpts{})
		if err != nil {
			return nil, nil, fmt.Errorf("loading container %q: %w", id, err)
		}
		return cont, func() {}, nil
	}

	c.mu.Lock()
	h, ok := c.handles[id]
	if !ok {
		h = &handle{}
		c.handles[id] = h
	}
	c.mu.Unlock()

	h.mu.Lock()
	if h.cont == nil {
		cont, err := container.Load(c.conf.RootDir, container.FullID{ContainerID: id}, container.LoadOpts{})
		if err != nil {
			h.mu.Unlock()
			return nil, nil, fmt.Errorf("loading container %q: %w", id, err)
		}
		h.cont = cont
		return h.cont, h.mu.Unlock, nil
	}
	// Other processes may have changed the container since the last
	// operation on this handle. Pick up their changes before acting, as a
	// fresh load would.
	if err := h.cont.Refresh(); err != nil {
		h.mu.Unlock()
		if errors.Is(err, fs.ErrNotExist) {
			c.forget(id)
		}
		return nil, nil, fmt.Errorf("refreshing container %q: %w", id, err)
	}
	return h.cont, h.mu.Unlock, nil
}

// adopt caches a container that this Client created, so that later operations
// on its ID do not load it.
func (c *Client) adopt(cont *container.Container) {
	if c.handles == nil {
		return
	}
	c.mu.Lock()
	h, ok := c.handles[cont.ID]
	if !ok {
		h = &handle{}
		c.handles[cont.ID] = h
	}
	c.mu.Unlock()
	h.mu.Lock()
	h.cont = cont
	h.mu.Unlock()
}

// forget drops the cached container with the given ID, if any. The caller
// must hold the handle, that is, call forget before done.
func (c *Client) forget(id string) {
	if c.handles == nil {
		return
	}
	c.mu.Lock()
	if h, ok := c.handles[id]; ok {
		h.cont = nil
		delete(c.handles, id)
	}
	c.mu.Unlock()
}

// forgetIfGone drops the cached container with the given ID when err says
// that it no longer exists.
func (c *Client) forgetIfGone(id string, err error) {
	if err != nil && errors.Is(err, fs.ErrNotExist) {
		c.forget(id)
	}
}
