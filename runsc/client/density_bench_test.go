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

package client_test

import (
	"bufio"
	"context"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/test/testutil"
	"gvisor.dev/gvisor/runsc/client"
	"gvisor.dev/gvisor/runsc/config"
	"gvisor.dev/gvisor/runsc/flag"
)

// The density benchmark plays the part of a sandbox worker that manages many
// sandboxes on one host, such as a Substrate ateworker. It boots N sandboxes,
// then has W goroutines pick sandboxes at random and run lifecycle
// operations on them for a fixed time, and reports what that control-plane
// activity costs the whole host. The default mix is half state queries (what
// workers and the shim poll), then mostly suspend/thaw, with a few
// checkpoint/restore cycles and teardowns.
var (
	densitySandboxes = flag.Int("density_sandboxes", 50, "number of sandboxes to manage")
	densityWorkers   = flag.Int("density_workers", 8, "number of concurrent operations")
	densityDuration  = flag.Duration("density_duration", 2*time.Minute, "how long to run the workload")
	densityStatePct  = flag.Int("density_state_percent", 50, "percent of operations that are state queries")
	densityCRPercent = flag.Int("density_cr_percent", 5, "percent of operations that are checkpoint/restore cycles")
	densityTDPercent = flag.Int("density_teardown_percent", 3, "percent of operations that tear down and replace the sandbox")
	densitySeed      = flag.Int64("density_seed", 1, "seed of the operation schedule")
	densityRate      = flag.Float64("density_rate", 0, "operations per second to issue across all workers; 0 issues them as fast as they complete")
)

// hostStat is a snapshot of host-wide counters from /proc/stat.
type hostStat struct {
	busy      time.Duration // user+nice+system+irq+softirq+steal
	forks     uint64        // clones, threads included
	ctxt      uint64
	when      time.Time
	self      syscall.Rusage
	children  syscall.Rusage
	clockTick time.Duration
}

func readHostStat(b *testing.B) hostStat {
	b.Helper()
	f, err := os.Open("/proc/stat")
	if err != nil {
		b.Fatalf("open /proc/stat: %v", err)
	}
	defer f.Close()
	hs := hostStat{when: time.Now(), clockTick: time.Second / 100}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 2 {
			continue
		}
		switch fields[0] {
		case "cpu":
			// user nice system idle iowait irq softirq steal
			var ticks uint64
			for _, idx := range []int{1, 2, 3, 6, 7, 8} {
				if idx < len(fields) {
					v, _ := strconv.ParseUint(fields[idx], 10, 64)
					ticks += v
				}
			}
			hs.busy = time.Duration(ticks) * hs.clockTick
		case "processes":
			hs.forks, _ = strconv.ParseUint(fields[1], 10, 64)
		case "ctxt":
			hs.ctxt, _ = strconv.ParseUint(fields[1], 10, 64)
		}
	}
	syscall.Getrusage(syscall.RUSAGE_SELF, &hs.self)
	syscall.Getrusage(syscall.RUSAGE_CHILDREN, &hs.children)
	return hs
}

// actor is one managed sandbox.
type actor struct {
	mu            sync.Mutex
	id            string
	bundleDir     string
	bundleCleanup func()
	image         string
	// dead is set when an operation on the actor failed; the actor is then
	// left alone.
	dead bool
}

type opKind int

const (
	opState opKind = iota
	opSuspendThaw
	opCheckpointRestore
	opTeardownReplace
	numOpKinds
)

func (k opKind) String() string {
	return [...]string{"state", "suspend_thaw", "checkpoint_restore", "teardown_replace"}[k]
}

// runOp runs one operation on a, through d. The actor is left running.
func runOp(d driver, a *actor, kind opKind) error {
	switch kind {
	case opState:
		return d.State(a.id)
	case opSuspendThaw:
		if err := d.Pause(a.id); err != nil {
			return err
		}
		return d.Resume(a.id)
	case opCheckpointRestore:
		// A checkpoint refuses to overwrite an image.
		os.RemoveAll(a.image)
		if err := d.Checkpoint(a.id, a.image); err != nil {
			return err
		}
		if err := d.Delete(a.id); err != nil {
			return err
		}
		return d.Restore(a.id, a.image, a.bundleDir)
	case opTeardownReplace:
		if err := d.Kill(a.id, unix.SIGKILL); err != nil {
			return err
		}
		if err := d.Delete(a.id); err != nil {
			return err
		}
		a.id = testutil.RandomContainerID()
		if err := d.Create(a.id, a.bundleDir); err != nil {
			return err
		}
		return d.Start(a.id)
	}
	return fmt.Errorf("unknown op %d", kind)
}

// BenchmarkDensity boots many sandboxes and runs a mixed lifecycle workload
// against them for a fixed time. It reports, per operation, the host CPU
// time, forks, and context switches the workload cost, and the operation
// latency under load. Run it with -test.benchtime=1x.
func BenchmarkDensity(b *testing.B) {
	bench(b, func(b *testing.B, conf *config.Config, d driver) {
		for i := 0; i < b.N; i++ {
			runDensity(b, conf, d)
		}
	})
}

func runDensity(b *testing.B, conf *config.Config, d driver) {
	b.Helper()
	n, w := *densitySandboxes, *densityWorkers

	// Boot the fleet through the plain client, outside the measurement, a
	// few sandboxes at a time.
	actors := make([]*actor, n)
	var boot sync.WaitGroup
	bootErrs := make(chan error, n)
	sem := make(chan struct{}, 4)
	for i := range actors {
		boot.Add(1)
		go func(i int) {
			defer boot.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			var s *sleeper
			var err error
			for attempt := 0; attempt < 2 && s == nil; attempt++ {
				s, err = tryStartSleeper(conf)
			}
			if err != nil {
				bootErrs <- err
				return
			}
			actors[i] = &actor{id: s.id, bundleDir: s.bundleDir, bundleCleanup: s.cleanup, image: filepath.Join(b.TempDir(), "image")}
		}(i)
	}
	boot.Wait()
	close(bootErrs)
	// Tear the fleet down before the root directory goes away. Actors may
	// have been replaced, so delete by their current ID.
	defer func() {
		cl := client.New(conf)
		for _, a := range actors {
			if a == nil {
				continue
			}
			cl.Delete(context.Background(), a.id, client.DeleteOpts{Force: true})
			a.bundleCleanup()
		}
	}()
	for err := range bootErrs {
		b.Fatalf("boot: %v", err)
	}

	// Let the host settle after booting.
	time.Sleep(5 * time.Second)

	type sample struct {
		kind opKind
		wall time.Duration
	}
	var (
		mu      sync.Mutex
		samples []sample
		opErrs  int
	)
	rng := rand.New(rand.NewSource(*densitySeed))
	deadline := time.Now().Add(*densityDuration)

	// tokens paces the workload when a rate is set.
	var tokens <-chan time.Time
	if *densityRate > 0 {
		ticker := time.NewTicker(time.Duration(float64(time.Second) / *densityRate))
		defer ticker.Stop()
		tokens = ticker.C
	}
	var execsBefore int64
	if cli, ok := d.(*cliDriver); ok {
		execsBefore = cli.Execs()
	}
	before := readHostStat(b)

	var wg sync.WaitGroup
	for i := 0; i < w; i++ {
		wg.Add(1)
		// Each worker gets its own stream so the schedule does not depend
		// on goroutine timing.
		wr := rand.New(rand.NewSource(rng.Int63()))
		go func() {
			defer wg.Done()
			for time.Now().Before(deadline) {
				if tokens != nil {
					select {
					case <-tokens:
					case <-time.After(time.Until(deadline)):
						return
					}
				}
				a := actors[wr.Intn(n)]
				if !a.mu.TryLock() {
					continue
				}
				if a.dead {
					a.mu.Unlock()
					continue
				}
				p := wr.Intn(100)
				kind := opSuspendThaw
				switch {
				case p < *densityStatePct:
					kind = opState
				case p < *densityStatePct+*densityCRPercent:
					kind = opCheckpointRestore
				case p < *densityStatePct+*densityCRPercent+*densityTDPercent:
					kind = opTeardownReplace
				}
				start := time.Now()
				err := runOp(d, a, kind)
				wall := time.Since(start)
				if err != nil {
					a.dead = true
				}
				a.mu.Unlock()
				mu.Lock()
				if err != nil {
					opErrs++
					if opErrs <= 3 {
						b.Logf("%s on %s: %v", kind, a.id, err)
					}
				} else {
					samples = append(samples, sample{kind, wall})
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	after := readHostStat(b)

	// A few failed operations under heavy load are tolerated and reported;
	// their actors drop out of the workload.
	b.ReportMetric(float64(opErrs), "failed-ops")
	if opErrs > n/10 {
		b.Errorf("%d operations failed", opErrs)
	}
	ops := len(samples)
	if ops == 0 {
		b.Fatalf("no operations completed")
	}
	elapsed := after.when.Sub(before.when)
	hostCPU := after.busy - before.busy
	selfCPU := rusageCPU(&after.self) - rusageCPU(&before.self)
	childCPU := rusageCPU(&after.children) - rusageCPU(&before.children)

	b.ReportMetric(float64(n), "sandboxes")
	b.ReportMetric(float64(ops)/elapsed.Seconds(), "ops/s")
	b.ReportMetric(float64(hostCPU.Milliseconds())/float64(ops), "host-cpu-ms/op")
	b.ReportMetric(hostCPU.Seconds()/elapsed.Seconds(), "host-cpus")
	b.ReportMetric(float64(selfCPU.Milliseconds())/float64(ops), "self-cpu-ms/op")
	b.ReportMetric(float64(childCPU.Milliseconds())/float64(ops), "children-cpu-ms/op")
	// /proc/stat counts every clone, threads included; execs are counted
	// exactly by the CLI driver and are zero for the others.
	b.ReportMetric(float64(after.forks-before.forks)/float64(ops), "clones/op")
	var execs int64
	if cli, ok := d.(*cliDriver); ok {
		execs = cli.Execs() - execsBefore
	}
	b.ReportMetric(float64(execs)/float64(ops), "execs/op")
	b.ReportMetric(float64(after.ctxt-before.ctxt)/float64(ops), "ctxt/op")

	for k := opKind(0); k < numOpKinds; k++ {
		var walls []time.Duration
		for _, s := range samples {
			if s.kind == k {
				walls = append(walls, s.wall)
			}
		}
		if len(walls) == 0 {
			continue
		}
		slices.Sort(walls)
		b.ReportMetric(float64(len(walls)), k.String()+".count")
		b.ReportMetric(float64(walls[(len(walls)-1)*50/100].Microseconds()), k.String()+".p50-us")
		b.ReportMetric(float64(walls[(len(walls)-1)*99/100].Microseconds()), k.String()+".p99-us")
	}
}
