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

// Package client_test benchmarks container lifecycle operations issued three
// ways: by running the runsc CLI (as the containerd shim and other callers do
// today), through the client library, and through a cached client. The
// benchmarks report the wall time of each operation and the CPU time the
// caller spends on it.
package client_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/log"
	"gvisor.dev/gvisor/pkg/test/testutil"
	"gvisor.dev/gvisor/runsc/client"
	"gvisor.dev/gvisor/runsc/config"
	"gvisor.dev/gvisor/runsc/container"
	"gvisor.dev/gvisor/runsc/flag"
	"gvisor.dev/gvisor/runsc/specutils"
)

var testPlatforms = flag.String("test_platforms", "systrap", "Platforms to test with.")

func TestMain(m *testing.M) {
	config.RegisterFlags(flag.CommandLine)
	log.SetLevel(log.Warning)
	if err := specutils.MaybeRunAsRoot(); err != nil {
		fmt.Fprintf(os.Stderr, "Error running as root: %v\n", err)
		os.Exit(123)
	}
	os.Exit(m.Run())
}

// benchmarkConfigs returns one configuration per platform. The operations
// under test do not run application code, so the platform and the overlay
// make little difference; the default is systrap alone.
func benchmarkConfigs(b *testing.B) []testutil.PlatformConfig {
	if err := testutil.ConfigureExePath(); err != nil {
		b.Fatalf("ConfigureExePath: %v", err)
	}
	var confs []testutil.PlatformConfig
	newConf := func() *config.Config {
		conf := testutil.ConfigForBenchmark(b)
		// The operations under test do not depend on host tuning, and
		// enforcing it needs root.
		conf.HostSettings = config.HostSettingsIgnore
		return conf
	}
	for _, pc := range testutil.PlatformConfigs(b, *testPlatforms, newConf) {
		if strings.HasSuffix(pc.Name, "_overlay") {
			continue
		}
		confs = append(confs, pc)
	}
	return confs
}

// driver issues lifecycle operations one way.
type driver interface {
	Name() string
	Create(id, bundleDir string) error
	Start(id string) error
	State(id string) error
	// Version does no work on any container; for the CLI it is the cost
	// of starting a runsc process, for the others it is nothing.
	Version() error
	Pause(id string) error
	Resume(id string) error
	Kill(id string, sig unix.Signal) error
	Wait(id string) error
	Delete(id string) error
	Checkpoint(id, imagePath string) error
	Restore(id, imagePath, bundleDir string) error
}

// cliDriver runs the runsc binary for each operation.
type cliDriver struct {
	conf *config.Config
	// last is the rusage of the last runsc process, protected by mu.
	mu   sync.Mutex
	last syscall.Rusage
	// execs counts runsc processes started.
	execs atomic.Int64
}

func (d *cliDriver) Name() string { return "cli" }

// Execs returns the number of runsc processes d has started.
func (d *cliDriver) Execs() int64 { return d.execs.Load() }

func (d *cliDriver) run(args ...string) error {
	cmd := exec.Command(specutils.ExePath, append(d.conf.ToFlags(), args...)...)
	// Commands that start a sandbox leave it holding the command's stdio,
	// so a pipe would keep Run from returning until the sandbox exits.
	// Capture output in a file instead.
	outFile, err := os.CreateTemp("", "runsc-out-")
	if err != nil {
		return err
	}
	defer os.Remove(outFile.Name())
	defer outFile.Close()
	cmd.Stdout = outFile
	cmd.Stderr = outFile
	d.execs.Add(1)
	err = cmd.Run()
	if cmd.ProcessState != nil {
		if ru, ok := cmd.ProcessState.SysUsage().(*syscall.Rusage); ok {
			d.mu.Lock()
			d.last = *ru
			d.mu.Unlock()
		}
	}
	if err != nil {
		out, _ := os.ReadFile(outFile.Name())
		return fmt.Errorf("runsc %v: %v\n%s", args, err, out)
	}
	return nil
}

func (d *cliDriver) Create(id, bundleDir string) error {
	return d.run("create", "--bundle="+bundleDir, id)
}
func (d *cliDriver) Start(id string) error  { return d.run("start", id) }
func (d *cliDriver) State(id string) error  { return d.run("state", id) }
func (d *cliDriver) Version() error         { return d.run("--version") }
func (d *cliDriver) Pause(id string) error  { return d.run("pause", id) }
func (d *cliDriver) Resume(id string) error { return d.run("resume", id) }
func (d *cliDriver) Kill(id string, sig unix.Signal) error {
	return d.run("kill", id, fmt.Sprint(int(sig)))
}
func (d *cliDriver) Wait(id string) error   { return d.run("wait", id) }
func (d *cliDriver) Delete(id string) error { return d.run("delete", "--force", id) }
func (d *cliDriver) Checkpoint(id, imagePath string) error {
	return d.run("checkpoint", "--image-path="+imagePath, id)
}
func (d *cliDriver) Restore(id, imagePath, bundleDir string) error {
	return d.run("restore", "--image-path="+imagePath, "--bundle="+bundleDir, "--detach", id)
}

// apiDriver calls the client library.
type apiDriver struct {
	name string
	cl   *client.Client
}

func (d *apiDriver) Name() string { return d.name }

func (d *apiDriver) Create(id, bundleDir string) error {
	_, err := d.cl.Create(context.Background(), id, client.CreateOpts{BundleDir: bundleDir})
	return err
}
func (d *apiDriver) Start(id string) error { return d.cl.Start(context.Background(), id) }
func (d *apiDriver) Version() error        { return nil }
func (d *apiDriver) State(id string) error {
	_, err := d.cl.State(context.Background(), id)
	return err
}
func (d *apiDriver) Pause(id string) error  { return d.cl.Pause(context.Background(), id) }
func (d *apiDriver) Resume(id string) error { return d.cl.Resume(context.Background(), id) }
func (d *apiDriver) Kill(id string, sig unix.Signal) error {
	return d.cl.Kill(context.Background(), id, client.KillOpts{Signal: sig})
}
func (d *apiDriver) Wait(id string) error {
	_, err := d.cl.Wait(context.Background(), id)
	return err
}
func (d *apiDriver) Delete(id string) error {
	return d.cl.Delete(context.Background(), id, client.DeleteOpts{Force: true})
}
func (d *apiDriver) Checkpoint(id, imagePath string) error {
	return d.cl.Checkpoint(context.Background(), id, client.CheckpointOpts{ImagePath: imagePath})
}
func (d *apiDriver) Restore(id, imagePath, bundleDir string) error {
	_, err := d.cl.Restore(context.Background(), id, client.RestoreOpts{
		ImagePath: imagePath,
		Create:    client.CreateOpts{BundleDir: bundleDir},
	})
	return err
}

func drivers(conf *config.Config) []driver {
	return []driver{
		&cliDriver{conf: conf},
		&apiDriver{name: "api", cl: client.New(conf)},
		&apiDriver{name: "cached", cl: client.NewCached(conf)},
	}
}

// measurement is the cost of one operation to the caller.
type measurement struct {
	wall time.Duration
	cpu  time.Duration
}

func rusageCPU(ru *syscall.Rusage) time.Duration {
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}

// measure runs fn and returns its wall time and the CPU time the caller spent
// on it: for the CLI driver, the CPU time of the runsc process; for the
// others, the CPU time of this process while fn ran.
func measure(b *testing.B, d driver, fn func() error) measurement {
	b.Helper()
	cli, isCLI := d.(*cliDriver)
	var before syscall.Rusage
	if !isCLI {
		syscall.Getrusage(syscall.RUSAGE_SELF, &before)
	}
	var err error
	wall := testutil.Measure(b, func() { err = fn() })
	if err != nil {
		b.Fatalf("%s: %v", d.Name(), err)
	}
	var cpu time.Duration
	if isCLI {
		cli.mu.Lock()
		cpu = rusageCPU(&cli.last)
		cli.mu.Unlock()
	} else {
		var after syscall.Rusage
		syscall.Getrusage(syscall.RUSAGE_SELF, &after)
		cpu = rusageCPU(&after) - rusageCPU(&before)
	}
	return measurement{wall: wall, cpu: cpu}
}

func report(b *testing.B, ms []measurement) {
	walls := make([]time.Duration, len(ms))
	var cpu time.Duration
	for i, m := range ms {
		walls[i] = m.wall
		cpu += m.cpu
	}
	testutil.ReportPercentiles(b, walls)
	if len(ms) > 0 {
		b.ReportMetric(float64(cpu.Microseconds())/float64(len(ms)), "cpu-us/op")
	}
}

// bench runs one sub-benchmark per platform and driver, each with its own
// runsc root directory.
func bench(b *testing.B, fn func(b *testing.B, conf *config.Config, d driver)) {
	for _, bc := range benchmarkConfigs(b) {
		b.Run(bc.Name, func(b *testing.B) {
			for _, d := range drivers(bc.Conf) {
				b.Run(d.Name(), func(b *testing.B) {
					rootDir, cleanup, err := testutil.SetupRootDir()
					if err != nil {
						b.Fatalf("SetupRootDir: %v", err)
					}
					defer cleanup()
					bc.Conf.RootDir = rootDir
					b.StopTimer()
					b.ResetTimer()
					fn(b, bc.Conf, d)
				})
			}
		})
	}
}

// sleeper is a running container that sleeps.
type sleeper struct {
	id        string
	bundleDir string
	cont      *container.Container
	cleanup   func()
}

// startSleeper creates and starts a sleeping container through the plain
// client, so that creation costs the same for every driver. The cached driver
// still has to load it on first use, as a worker that did not create the
// sandbox would.
func startSleeper(b *testing.B, conf *config.Config) *sleeper {
	b.Helper()
	s, err := tryStartSleeper(conf)
	if err != nil {
		b.Fatal(err)
	}
	return s
}

// tryStartSleeper is startSleeper for callers that are not on the benchmark
// goroutine.
func tryStartSleeper(conf *config.Config) (*sleeper, error) {
	spec := testutil.NewSpecWithArgs("sleep", "1000")
	bundleDir, cleanup, err := testutil.SetupBundleDir(spec)
	if err != nil {
		return nil, fmt.Errorf("SetupBundleDir: %w", err)
	}
	cl := client.New(conf)
	ctx := context.Background()
	id := testutil.RandomContainerID()
	cont, err := cl.Create(ctx, id, client.CreateOpts{BundleDir: bundleDir, Spec: spec})
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("Create: %w", err)
	}
	if err := cl.StartContainer(ctx, cont); err != nil {
		cont.Destroy()
		cleanup()
		return nil, fmt.Errorf("Start: %w", err)
	}
	return &sleeper{id: id, bundleDir: bundleDir, cont: cont, cleanup: func() {
		client.New(conf).Delete(ctx, id, client.DeleteOpts{Force: true})
		cleanup()
	}}, nil
}

// BenchmarkExec measures starting a runsc process that does no work, the
// fixed cost that every CLI operation pays. The other drivers do nothing.
func BenchmarkExec(b *testing.B) {
	bench(b, func(b *testing.B, conf *config.Config, d driver) {
		var ms []measurement
		for i := 0; i < b.N; i++ {
			ms = append(ms, measure(b, d, d.Version))
		}
		report(b, ms)
	})
}

// BenchmarkState measures querying the state of a running container: what
// the shim and workers poll periodically.
func BenchmarkState(b *testing.B) {
	bench(b, func(b *testing.B, conf *config.Config, d driver) {
		s := startSleeper(b, conf)
		defer s.cleanup()
		var ms []measurement
		for i := 0; i < b.N; i++ {
			ms = append(ms, measure(b, d, func() error { return d.State(s.id) }))
		}
		report(b, ms)
	})
}

// BenchmarkPause measures pausing a running container. The container is
// resumed between iterations.
func BenchmarkPause(b *testing.B) {
	bench(b, func(b *testing.B, conf *config.Config, d driver) {
		s := startSleeper(b, conf)
		defer s.cleanup()
		var ms []measurement
		for i := 0; i < b.N; i++ {
			ms = append(ms, measure(b, d, func() error { return d.Pause(s.id) }))
			if err := d.Resume(s.id); err != nil {
				b.Fatalf("Resume: %v", err)
			}
		}
		report(b, ms)
	})
}

// BenchmarkResume measures resuming a paused container.
func BenchmarkResume(b *testing.B) {
	bench(b, func(b *testing.B, conf *config.Config, d driver) {
		s := startSleeper(b, conf)
		defer s.cleanup()
		var ms []measurement
		for i := 0; i < b.N; i++ {
			if err := d.Pause(s.id); err != nil {
				b.Fatalf("Pause: %v", err)
			}
			ms = append(ms, measure(b, d, func() error { return d.Resume(s.id) }))
		}
		report(b, ms)
	})
}

// BenchmarkSuspendThaw measures a pause followed by a resume, the suspend and
// thaw of an idle actor.
func BenchmarkSuspendThaw(b *testing.B) {
	bench(b, func(b *testing.B, conf *config.Config, d driver) {
		s := startSleeper(b, conf)
		defer s.cleanup()
		var ms []measurement
		for i := 0; i < b.N; i++ {
			ms = append(ms, measure(b, d, func() error {
				if err := d.Pause(s.id); err != nil {
					return err
				}
				return d.Resume(s.id)
			}))
		}
		report(b, ms)
	})
}

// BenchmarkKill measures delivering SIGKILL to a running container. It does
// not wait for the container to exit.
func BenchmarkKill(b *testing.B) {
	bench(b, func(b *testing.B, conf *config.Config, d driver) {
		var ms []measurement
		for i := 0; i < b.N; i++ {
			s := startSleeper(b, conf)
			ms = append(ms, measure(b, d, func() error { return d.Kill(s.id, unix.SIGKILL) }))
			s.cont.Wait()
			s.cleanup()
		}
		report(b, ms)
	})
}

// BenchmarkTeardown measures kill and delete of a running container: what a
// worker does to retire an actor. Delete waits for the sandbox to stop.
func BenchmarkTeardown(b *testing.B) {
	bench(b, func(b *testing.B, conf *config.Config, d driver) {
		var ms []measurement
		for i := 0; i < b.N; i++ {
			s := startSleeper(b, conf)
			ms = append(ms, measure(b, d, func() error {
				if err := d.Kill(s.id, unix.SIGKILL); err != nil {
					return err
				}
				return d.Delete(s.id)
			}))
			s.cleanup()
		}
		report(b, ms)
	})
}

// BenchmarkCheckpoint measures checkpointing a running container to disk.
// The container stops after the checkpoint.
func BenchmarkCheckpoint(b *testing.B) {
	bench(b, func(b *testing.B, conf *config.Config, d driver) {
		var ms []measurement
		for i := 0; i < b.N; i++ {
			s := startSleeper(b, conf)
			image := filepath.Join(b.TempDir(), "image")
			ms = append(ms, measure(b, d, func() error { return d.Checkpoint(s.id, image) }))
			s.cont.Wait()
			s.cleanup()
		}
		report(b, ms)
	})
}

// BenchmarkRestore measures restoring a container from a checkpoint on disk
// until the sandbox is running again.
func BenchmarkRestore(b *testing.B) {
	bench(b, func(b *testing.B, conf *config.Config, d driver) {
		var ms []measurement
		for i := 0; i < b.N; i++ {
			s := startSleeper(b, conf)
			image := filepath.Join(b.TempDir(), "image")
			if err := d.Checkpoint(s.id, image); err != nil {
				b.Fatalf("Checkpoint: %v", err)
			}
			s.cont.Wait()
			if err := d.Delete(s.id); err != nil {
				b.Fatalf("Delete: %v", err)
			}
			ms = append(ms, measure(b, d, func() error { return d.Restore(s.id, image, s.bundleDir) }))
			s.cleanup()
		}
		report(b, ms)
	})
}

// BenchmarkCheckpointRestore measures a full checkpoint, delete, restore
// cycle: the suspend and resume of an actor whose memory leaves the host.
func BenchmarkCheckpointRestore(b *testing.B) {
	bench(b, func(b *testing.B, conf *config.Config, d driver) {
		var ms []measurement
		for i := 0; i < b.N; i++ {
			s := startSleeper(b, conf)
			image := filepath.Join(b.TempDir(), "image")
			ms = append(ms, measure(b, d, func() error {
				if err := d.Checkpoint(s.id, image); err != nil {
					return err
				}
				if err := d.Delete(s.id); err != nil {
					return err
				}
				return d.Restore(s.id, image, s.bundleDir)
			}))
			s.cleanup()
		}
		report(b, ms)
	})
}
