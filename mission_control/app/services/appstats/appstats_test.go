package appstats

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/scttymn/houston/mission_control/app/models"
	"github.com/scttymn/houston/mission_control/app/services/dockercmd"
	"github.com/scttymn/houston/mission_control/app/services/dockercmd/dockercmdtest"
)

const (
	gib = 1 << 30
	mib = 1 << 20
)

var stats = func() string {
	var lines []string
	for _, r := range [][4]string{
		{"w1", "equip-web-" + strings.Repeat("a", 40), "12.50%", "300MiB / 1GiB"},
		{"d1", "equip-db", "2.00%", "100MiB / 512MiB"},
		{"d2", "equip-db-g2", "1.00%", "50MiB / 125.7GiB"},
		{"c1", "cart-web-" + strings.Repeat("b", 40), "3.00%", "12MiB / 125.7GiB"},
		{"m1", "houston-mission-control-1", "50.00%", "900MiB / 125.7GiB"},
		{"k1", "kamal-proxy", "1.00%", "20MiB / 125.7GiB"},
		{"x1", "equip-web-web-" + strings.Repeat("c", 40), "9.00%", "9MiB / 125.7GiB"},
		{"x2", "equip-redis", "9.00%", "9MiB / 125.7GiB"},
	} {
		b, _ := json.Marshal(map[string]string{"ID": r[0], "Name": r[1], "CPUPerc": r[2], "MemUsage": r[3]})
		lines = append(lines, string(b))
	}
	return strings.Join(lines, "\n")
}()

const df = `[{"Name":"equip_storage","Size":"48.2MB"},{"Name":"equip.g2_pgdata","Size":"1.5GB"},{"Name":"equipment_x","Size":"9GB"},{"Name":"cart_data","Size":"0B"}]`

var projects = []models.Project{
	{Name: "equip", AppService: "app", Services: models.Names{V: []string{"app", "db"}}},
	{Name: "cart", AppService: "web", Services: models.Names{V: []string{"web"}}},
	{Name: "idle", AppService: "web", Services: models.Names{V: []string{"web"}}},
}

func docker(limits map[string][2]int64, answers map[string]dockercmd.Result) *dockercmdtest.Fake {
	fake := &dockercmdtest.Fake{}
	for cmd, r := range answers {
		fake.On(r, cmd)
	}
	var inspect []string
	for _, id := range []string{"w1", "d1", "d2", "c1", "m1", "k1", "x1", "x2"} {
		inspect = append(inspect, fmt.Sprintf("%s %d %d", id, limits[id][0], limits[id][1]))
	}
	fake.On(dockercmdtest.OK(stats), "stats")
	fake.On(dockercmdtest.OK(strings.Join(inspect, "\n")), "inspect")
	fake.On(dockercmdtest.OK(df), "system")
	fake.On(dockercmdtest.OK(fmt.Sprintf("8 %d", 16*gib)), "info")
	return fake
}

func newStats(disk int64) (*Stats, *bytes.Buffer) {
	logs := &bytes.Buffer{}
	return &Stats{DiskSize: func() int64 { return disk }, Log: slog.New(slog.NewTextHandler(logs, nil))}, logs
}

func sample(s *Stats, fake *dockercmdtest.Fake, now time.Time) int {
	s.Docker = fake
	s.Sample(context.Background(), projects, now)
	systems := 0
	for _, c := range fake.Calls() {
		if c.Args[0] == "system" {
			systems++
		}
	}
	return systems
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-4 }

func TestContainersAddUp(t *testing.T) {
	s, _ := newStats(100 * gib)
	sample(s, docker(nil, nil), time.Now())
	equip := s.For("equip")
	if !near(equip.CPUCores, 0.155) || equip.MemoryBytes != 450*mib {
		t.Errorf("equip %+v", equip)
	}
	if cart := s.For("cart"); !near(cart.CPUCores, 0.03) || cart.MemoryBytes != 12*mib {
		t.Errorf("cart %+v", cart)
	}
	if s.For("idle") != nil {
		t.Error("idle read")
	}
}

func TestLimits(t *testing.T) {
	s, _ := newStats(100 * gib)
	some := map[string][2]int64{"w1": {gib, 2_000_000_000}, "d1": {512 * mib, 1_000_000_000}}
	sample(s, docker(some, nil), time.Now())
	if r := s.For("equip"); r.MemoryLimit != nil || r.CPULimit != nil {
		t.Errorf("some: %+v", r)
	}
	sample(s, docker(map[string][2]int64{"d2": {gib, 2_000_000_000}}, nil), time.Now())
	if r := s.For("equip"); r.MemoryLimit != nil || r.CPULimit != nil {
		t.Errorf("the last only: %+v", r)
	}
	some["d2"] = [2]int64{256 * mib, 500_000_000}
	sample(s, docker(some, nil), time.Now())
	if r := s.For("equip"); r.MemoryLimit == nil || *r.MemoryLimit != gib+768*mib || r.CPULimit == nil || !near(*r.CPULimit, 3.5) {
		t.Errorf("all: %+v", r)
	}
	if r := s.For("cart"); r.MemoryLimit != nil {
		t.Errorf("cart %+v", r)
	}
}

func TestShares(t *testing.T) {
	s, _ := newStats(100 * gib)
	now := time.Now()
	sample(s, docker(map[string][2]int64{"c1": {64 * mib, 500_000_000}}, nil), now)
	equip := s.For("equip")
	cpu, _ := equip.CPUPercent()
	memory, _ := equip.MemoryPercent()
	disk, _ := equip.DiskPercent()
	if !equip.CPUOfHost() || equip.CPUWhole() != 8 || !near(cpu, 100*0.155/8) || !equip.MemoryOfHost() ||
		!near(memory, 100.0*450*mib/(16*gib)) || !near(disk, 100.0*(48_200_000+1_500_000_000)/(100*gib)) {
		t.Errorf("equip %+v", equip)
	}
	cart := s.For("cart")
	cpu, _ = cart.CPUPercent()
	memory, _ = cart.MemoryPercent()
	if cart.CPUOfHost() || cart.MemoryOfHost() || !near(cpu, 100*0.03/0.5) || !near(memory, 100.0*12/64) {
		t.Errorf("cart %+v", cart)
	}

	sample(s, docker(nil, map[string]dockercmd.Result{"info": dockercmdtest.OK(fmt.Sprintf("16 %d", 32*gib))}), now.Add(30*time.Second))
	if w := s.For("equip").CPUWhole(); w != 16 {
		t.Errorf("each sample: %v", w)
	}
	sample(s, docker(nil, map[string]dockercmd.Result{"info": dockercmdtest.Fail(1, "no")}), now.Add(time.Minute))
	if w := s.For("equip").CPUWhole(); w != 16 {
		t.Errorf("kept: %v", w)
	}
	s.kept = nil
	sample(s, docker(nil, map[string]dockercmd.Result{"info": dockercmdtest.Fail(1, "no")}), now.Add(2*time.Minute))
	if _, ok := s.For("equip").CPUPercent(); ok {
		t.Error("a share of nothing")
	}
}

func TestHostDisk(t *testing.T) {
	s, _ := newStats(100 * gib)
	now := time.Now()
	sample(s, docker(nil, nil), now)
	s.kept.host = map[string]int64{}
	s.DiskSize = func() int64 { return 200 * gib }
	if n := sample(s, docker(nil, nil), now.Add(time.Second)); n != 0 {
		t.Errorf("the volumes read: %d", n)
	}
	if w := s.For("equip").DiskWhole(); w != 200*gib {
		t.Errorf("= %v", w)
	}
	s.DiskSize = func() int64 { return 300 * gib }
	sample(s, docker(nil, nil), now.Add(time.Minute))
	if w := s.For("equip").DiskWhole(); w != 200*gib {
		t.Errorf("= %v", w)
	}
	sample(s, docker(nil, nil), now.Add(6*time.Minute))
	if w := s.For("equip").DiskWhole(); w != 300*gib {
		t.Errorf("= %v", w)
	}
}

func TestDisk(t *testing.T) {
	s, _ := newStats(100 * gib)
	now := time.Now()
	if n := sample(s, docker(nil, nil), now); n != 1 || s.For("equip").DiskBytes != 48_200_000+1_500_000_000 || s.For("cart").DiskBytes != 0 {
		t.Errorf("%d reads: %+v", n, s.For("equip"))
	}
	empty := map[string]dockercmd.Result{"system": dockercmdtest.OK("[]")}
	if n := sample(s, docker(nil, empty), now.Add(4*time.Minute)); n != 0 || s.For("equip").DiskBytes != 48_200_000+1_500_000_000 {
		t.Errorf("within 5 minutes: %d reads, %+v", n, s.For("equip"))
	}
	if n := sample(s, docker(nil, empty), now.Add(6*time.Minute)); n != 1 || s.For("equip").DiskBytes != 0 {
		t.Errorf("after: %d reads, %+v", n, s.For("equip"))
	}
}

func TestFailedSample(t *testing.T) {
	s, logs := newStats(100 * gib)
	now := time.Now()
	sample(s, docker(nil, nil), now)
	sample(s, docker(nil, map[string]dockercmd.Result{"stats": dockercmdtest.Fail(1, "Cannot connect to the Docker daemon"), "system": dockercmdtest.Fail(1, "no")}),
		now.Add(time.Minute))
	if r := s.For("equip"); r.MemoryBytes != 450*mib || r.Stale(now.Add(time.Minute)) || !strings.Contains(logs.String(), "couldn't read the apps' stats (docker stats)") {
		t.Errorf("%+v %s", r, logs)
	}
	sample(s, docker(nil, map[string]dockercmd.Result{"system": dockercmdtest.Fail(1, "timed out")}), now.Add(6*time.Minute))
	if r := s.For("equip"); r.DiskBytes != 48_200_000+1_500_000_000 || !r.Stale(now.Add(9*time.Minute)) {
		t.Errorf("%+v", r)
	}
}

func TestFresh(t *testing.T) {
	s, _ := newStats(100 * gib)
	now := time.Now()
	reads := func(at time.Time) int {
		fake := docker(nil, nil)
		s.Docker = fake
		s.Fresh(context.Background(), projects, at)
		n := 0
		for _, c := range fake.Calls() {
			if c.Args[0] == "stats" {
				n++
			}
		}
		return n
	}
	if n := reads(now); n != 1 {
		t.Errorf("nothing read yet: %d", n)
	}
	if n := reads(now.Add(20 * time.Second)); n != 0 {
		t.Errorf("within 25 seconds: %d", n)
	}
	if n := reads(now.Add(30 * time.Second)); n != 1 {
		t.Errorf("after: %d", n)
	}
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	base := docker(nil, nil)
	var statsCalls atomic.Int32
	s.Docker = funcRunner{run: func(ctx context.Context, args []string, o dockercmd.Opts) dockercmd.Result {
		if len(args) > 0 && args[0] == "stats" {
			statsCalls.Add(1)
			select {
			case started <- struct{}{}:
			default:
			}
			<-release
		}
		return base.Run(ctx, args, o)
	}}
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.Fresh(context.Background(), projects, now.Add(time.Minute))
	}()
	<-started
	s.Fresh(context.Background(), projects, now.Add(time.Minute))
	close(release)
	<-done
	if n := statsCalls.Load(); n != 1 {
		t.Errorf("while another reads: %d", n)
	}
}

func TestRefresh(t *testing.T) {
	s, _ := newStats(100 * gib)
	now := time.Now()
	refresh := func(at time.Time, maxAge time.Duration) (bool, int) {
		fake := docker(nil, nil)
		s.Docker = fake
		sampled := s.Refresh(context.Background(), projects, at, maxAge)
		n := 0
		for _, c := range fake.Calls() {
			if c.Args[0] == "stats" {
				n++
			}
		}
		return sampled, n
	}
	if sampled, n := refresh(now, 10*time.Second); !sampled || n != 1 {
		t.Errorf("empty cache: sampled=%v reads=%d", sampled, n)
	}
	if sampled, n := refresh(now.Add(5*time.Second), 10*time.Second); sampled || n != 0 {
		t.Errorf("within custom maxAge: sampled=%v reads=%d", sampled, n)
	}
	if sampled, n := refresh(now.Add(15*time.Second), 10*time.Second); !sampled || n != 1 {
		t.Errorf("past custom maxAge: sampled=%v reads=%d", sampled, n)
	}
	if sampled, n := refresh(now.Add(16*time.Second), 0); !sampled || n != 1 {
		t.Errorf("maxAge 0 bypasses freshness: sampled=%v reads=%d", sampled, n)
	}
}

type funcRunner struct {
	run func(ctx context.Context, args []string, o dockercmd.Opts) dockercmd.Result
}

func (f funcRunner) Run(ctx context.Context, args []string, o dockercmd.Opts) dockercmd.Result {
	return f.run(ctx, args, o)
}

func (f funcRunner) Pipe(ctx context.Context, from, to []string, o dockercmd.Opts) dockercmd.Result {
	return dockercmd.Result{OK: true}
}

func TestCancelledSampleNotCached(t *testing.T) {
	t.Run("cold cache during system df", func(t *testing.T) {
		s, logs := newStats(100 * gib)
		now := time.Now()
		ctx, cancel := context.WithCancel(context.Background())
		base := docker(nil, nil)
		s.Docker = funcRunner{run: func(rctx context.Context, args []string, o dockercmd.Opts) dockercmd.Result {
			if len(args) > 0 && args[0] == "system" {
				cancel()
				return dockercmdtest.Fail(1, "cancelled")
			}
			return base.Run(rctx, args, o)
		}}
		s.Sample(ctx, projects, now)
		if r := s.For("equip"); r != nil {
			t.Fatalf("cancelled sample was cached: %+v", r)
		}
		if logs.Len() != 0 {
			t.Errorf("unexpected warning on cancelled sample: %s", logs.String())
		}
		s.Docker = docker(nil, nil)
		if !s.Refresh(context.Background(), projects, now.Add(time.Second), FreshFor) {
			t.Fatal("Refresh treated cancelled sample as fresh")
		}
		if r := s.For("equip"); r == nil || r.DiskBytes != 48_200_000+1_500_000_000 {
			t.Fatalf("after follow-up Refresh: %+v", r)
		}
	})

	t.Run("warm cache during system df", func(t *testing.T) {
		s, logs := newStats(100 * gib)
		now := time.Now()
		sample(s, docker(nil, nil), now)
		ctx, cancel := context.WithCancel(context.Background())
		base := docker(nil, nil)
		s.Docker = funcRunner{run: func(rctx context.Context, args []string, o dockercmd.Opts) dockercmd.Result {
			if len(args) > 0 && args[0] == "system" {
				cancel()
				return dockercmdtest.Fail(1, "cancelled")
			}
			return base.Run(rctx, args, o)
		}}
		s.Sample(ctx, projects, now.Add(6*time.Minute))
		if r := s.For("equip"); r == nil || !r.SampledAt.Equal(now) {
			t.Fatalf("cancelled sample overwrote cached timestamp: %+v", r)
		}
		if logs.Len() != 0 {
			t.Errorf("unexpected warning on cancelled sample: %s", logs.String())
		}
		s.Docker = docker(nil, nil)
		if !s.Refresh(context.Background(), projects, now.Add(6*time.Minute+time.Second), FreshFor) {
			t.Fatal("Refresh treated warm cache as updated by cancelled sample")
		}
	})
}

func TestRefreshWaitsForInFlight(t *testing.T) {
	t.Run("uses completed in-flight sample", func(t *testing.T) {
		s, _ := newStats(100 * gib)
		now := time.Now()
		base := docker(nil, nil)
		started := make(chan struct{}, 1)
		release := make(chan struct{})
		var statsCalls atomic.Int32
		s.Docker = funcRunner{run: func(ctx context.Context, args []string, o dockercmd.Opts) dockercmd.Result {
			if len(args) > 0 && args[0] == "stats" {
				statsCalls.Add(1)
				select {
				case started <- struct{}{}:
				default:
				}
				<-release
			}
			return base.Run(ctx, args, o)
		}}

		freshDone := make(chan struct{})
		go func() {
			defer close(freshDone)
			s.Fresh(context.Background(), projects, now)
		}()
		<-started

		refreshRes := make(chan bool, 1)
		go func() {
			refreshRes <- s.Refresh(context.Background(), projects, now, FreshFor)
		}()

		select {
		case got := <-refreshRes:
			close(release)
			<-freshDone
			t.Fatalf("Refresh returned %v while in-flight sample was still running", got)
		case <-time.After(40 * time.Millisecond):
		}

		close(release)
		<-freshDone

		select {
		case got := <-refreshRes:
			if !got {
				t.Error("Refresh = false after waiting for in-flight sample, want true")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Refresh did not unblock after in-flight sample finished")
		}
		if r := s.For("equip"); r == nil || !near(r.CPUCores, 0.155) {
			t.Fatalf("equip after Refresh = %+v", r)
		}
		if n := statsCalls.Load(); n != 1 {
			t.Errorf("stats calls = %d, want 1", n)
		}
	})

	t.Run("samples itself when in-flight sample is cancelled", func(t *testing.T) {
		s, _ := newStats(100 * gib)
		now := time.Now()
		base := docker(nil, nil)
		started := make(chan struct{}, 1)
		var statsCalls atomic.Int32
		s.Docker = funcRunner{run: func(ctx context.Context, args []string, o dockercmd.Opts) dockercmd.Result {
			if len(args) > 0 && args[0] == "stats" {
				if statsCalls.Add(1) == 1 {
					select {
					case started <- struct{}{}:
					default:
					}
					<-ctx.Done()
					return dockercmdtest.Fail(1, "cancelled")
				}
			}
			return base.Run(ctx, args, o)
		}}

		inFlightCtx, cancelInFlight := context.WithCancel(context.Background())
		freshDone := make(chan struct{})
		go func() {
			defer close(freshDone)
			s.Fresh(inFlightCtx, projects, now)
		}()
		<-started

		refreshRes := make(chan bool, 1)
		go func() {
			refreshRes <- s.Refresh(context.Background(), projects, now, FreshFor)
		}()
		time.Sleep(25 * time.Millisecond)
		cancelInFlight()
		<-freshDone

		select {
		case got := <-refreshRes:
			if !got {
				t.Error("Refresh = false after cancelled in-flight sample, want true")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Refresh did not complete after cancelled in-flight sample")
		}
		if r := s.For("equip"); r == nil || !near(r.CPUCores, 0.155) {
			t.Fatalf("equip after fallback sample = %+v", r)
		}
		if n := statsCalls.Load(); n != 2 {
			t.Errorf("stats calls = %d, want 2", n)
		}
	})

	t.Run("respects caller cancellation while waiting", func(t *testing.T) {
		s, _ := newStats(100 * gib)
		now := time.Now()
		base := docker(nil, nil)
		started := make(chan struct{}, 1)
		release := make(chan struct{})
		s.Docker = funcRunner{run: func(ctx context.Context, args []string, o dockercmd.Opts) dockercmd.Result {
			if len(args) > 0 && args[0] == "stats" {
				select {
				case started <- struct{}{}:
				default:
				}
				<-release
			}
			return base.Run(ctx, args, o)
		}}

		freshDone := make(chan struct{})
		go func() {
			defer close(freshDone)
			s.Fresh(context.Background(), projects, now)
		}()
		<-started

		waitCtx, cancelWait := context.WithCancel(context.Background())
		refreshRes := make(chan bool, 1)
		go func() {
			refreshRes <- s.Refresh(waitCtx, projects, now, FreshFor)
		}()
		time.Sleep(25 * time.Millisecond)
		cancelWait()

		select {
		case got := <-refreshRes:
			if got {
				t.Error("Refresh = true on cancelled caller, want false")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Refresh ignored caller cancellation while waiting")
		}
		close(release)
		<-freshDone
	})

	t.Run("periodic refresh uses completed in-flight sample", func(t *testing.T) {
		s, _ := newStats(100 * gib)
		now := time.Now()
		sample(s, docker(nil, nil), now)
		updated := strings.Replace(stats, `"12.50%"`, `"50.00%"`, 1)
		base := docker(nil, map[string]dockercmd.Result{"stats": dockercmdtest.OK(updated)})
		started := make(chan struct{}, 1)
		release := make(chan struct{})
		var statsCalls atomic.Int32
		s.Docker = funcRunner{run: func(ctx context.Context, args []string, o dockercmd.Opts) dockercmd.Result {
			if len(args) > 0 && args[0] == "stats" {
				statsCalls.Add(1)
				select {
				case started <- struct{}{}:
				default:
				}
				<-release
			}
			return base.Run(ctx, args, o)
		}}

		freshDone := make(chan struct{})
		go func() {
			defer close(freshDone)
			s.Fresh(context.Background(), projects, now.Add(time.Minute))
		}()
		<-started

		refreshRes := make(chan bool, 1)
		go func() {
			refreshRes <- s.Refresh(context.Background(), projects, now.Add(time.Minute), 0)
		}()
		time.Sleep(25 * time.Millisecond)
		close(release)
		<-freshDone

		select {
		case got := <-refreshRes:
			if !got {
				t.Error("periodic Refresh = false after waiting for in-flight sample, want true")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("periodic Refresh did not unblock")
		}
		if r := s.For("equip"); r == nil || !near(r.CPUCores, 0.53) {
			t.Fatalf("equip after periodic Refresh = %+v", r)
		}
		if n := statsCalls.Load(); n != 1 {
			t.Errorf("stats calls = %d, want 1", n)
		}
	})
}

func TestCancelledContextSkipsWarn(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	now := time.Now()
	for _, tc := range []struct {
		name    string
		answers map[string]dockercmd.Result
	}{
		{"stats", map[string]dockercmd.Result{"stats": dockercmdtest.Fail(1, "cancelled")}},
		{"inspect", map[string]dockercmd.Result{"inspect": dockercmdtest.Fail(1, "cancelled")}},
		{"machine_and_volumes", map[string]dockercmd.Result{
			"info":   dockercmdtest.Fail(1, "cancelled"),
			"system": dockercmdtest.Fail(1, "cancelled"),
		}},
		{"volumes_json", map[string]dockercmd.Result{"system": dockercmdtest.OK("not json")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, logs := newStats(100 * gib)
			s.Docker = docker(nil, tc.answers)
			s.Sample(ctx, projects, now)
			if logs.Len() != 0 {
				t.Errorf("unexpected warning on cancelled context: %s", logs.String())
			}
		})
	}
}

func TestBytes(t *testing.T) {
	for text, want := range map[string]int64{"310.2MiB": 325268275, "48.2MB": 48_200_000, "0B": 0, " 1GiB ": gib, "12 kB": 12_000, "nope": 0, "1.5XB": 0} {
		if got := Bytes(text); got != want {
			t.Errorf("%q = %d", text, got)
		}
	}
}

func TestReadingJSON(t *testing.T) {
	limit := int64(64 * mib)
	b, _ := json.Marshal(Reading{CPUCores: 0.123456, MemoryBytes: 12, MemoryLimit: &limit, DiskBytes: 3, SampledAt: time.Date(2026, 9, 30, 10, 0, 0, 0, time.UTC)})
	if string(b) != `{"cpu_cores":0.1235,"cpu_limit":null,"disk_bytes":3,"memory_bytes":12,"memory_limit":67108864,"sampled_at":"2026-09-30T10:00:00Z"}` {
		t.Errorf("= %s", b)
	}
}
