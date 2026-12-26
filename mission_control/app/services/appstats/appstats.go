package appstats

import (
	"context"
	"encoding/json"
	"log/slog"
	"math"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/scttymn/houston/mission_control/app/models"
	"github.com/scttymn/houston/mission_control/app/services/dockercmd"
)

const (
	StaleAfter = 2 * time.Minute
	FreshFor   = 25 * time.Second
	diskEvery  = 5 * time.Minute
	timeout    = 20 * time.Second
)

type Reading struct {
	CPUCores    float64
	CPULimit    *float64
	MemoryBytes int64
	MemoryLimit *int64
	DiskBytes   int64
	SampledAt   time.Time
	Host        map[string]int64
}

func (r Reading) MarshalJSON() ([]byte, error) {
	return json.Marshal(map[string]any{"cpu_cores": math.Round(r.CPUCores*1e4) / 1e4, "cpu_limit": r.CPULimit, "memory_bytes": r.MemoryBytes,
		"memory_limit": r.MemoryLimit, "disk_bytes": r.DiskBytes, "sampled_at": r.SampledAt})
}

func (r Reading) Stale(now time.Time) bool { return r.SampledAt.Before(now.Add(-StaleAfter)) }

func (r Reading) host(key string) float64 {
	if v := r.Host[key]; v > 0 {
		return float64(v)
	}
	return 0
}

func (r Reading) CPUWhole() float64 {
	if r.CPULimit != nil && *r.CPULimit > 0 {
		return *r.CPULimit
	}
	return r.host("cpus")
}

func (r Reading) MemoryWhole() float64 {
	if r.MemoryLimit != nil && *r.MemoryLimit > 0 {
		return float64(*r.MemoryLimit)
	}
	return r.host("memory")
}

func (r Reading) DiskWhole() float64 { return r.host("disk") }

func (r Reading) CPUOfHost() bool {
	return !(r.CPULimit != nil && *r.CPULimit > 0) && r.CPUWhole() > 0
}

func (r Reading) MemoryOfHost() bool {
	return !(r.MemoryLimit != nil && *r.MemoryLimit > 0) && r.MemoryWhole() > 0
}

func (r Reading) CPUPercent() (float64, bool) { return percent(r.CPUCores, r.CPUWhole()) }
func (r Reading) MemoryPercent() (float64, bool) {
	return percent(float64(r.MemoryBytes), r.MemoryWhole())
}
func (r Reading) DiskPercent() (float64, bool) { return percent(float64(r.DiskBytes), r.DiskWhole()) }

func percent(part, whole float64) (float64, bool) {
	if whole <= 0 {
		return 0, false
	}
	return 100 * part / whole, true
}

type kept struct {
	sampledAt time.Time
	projects  map[string]Reading
	disk      map[string]int64
	diskAt    time.Time
	host      map[string]int64
}

type Stats struct {
	Docker   dockercmd.Runner
	DiskSize func() int64
	Log      *slog.Logger

	mu       sync.Mutex
	inFlight chan struct{}
	gen      uint64
	kept     *kept
}

func (s *Stats) For(name string) *Reading {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.kept == nil {
		return nil
	}
	r, ok := s.kept.projects[name]
	if !ok {
		return nil
	}
	return &r
}

func (s *Stats) isFreshLocked(now time.Time, maxAge time.Duration) bool {
	return maxAge > 0 && s.kept != nil && s.kept.sampledAt.After(now.Add(-maxAge))
}

func (s *Stats) Fresh(ctx context.Context, projects []models.Project, now time.Time) {
	s.mu.Lock()
	if s.isFreshLocked(now, FreshFor) || s.inFlight != nil {
		s.mu.Unlock()
		return
	}
	done := make(chan struct{})
	s.inFlight = done
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.inFlight = nil
		close(done)
		s.mu.Unlock()
	}()
	s.Sample(ctx, projects, now)
}

func (s *Stats) Refresh(ctx context.Context, projects []models.Project, now time.Time, maxAge time.Duration) bool {
	waited := false
	var before uint64
	for {
		s.mu.Lock()
		if s.isFreshLocked(now, maxAge) {
			s.mu.Unlock()
			return waited
		}
		if waited && s.gen != before {
			s.mu.Unlock()
			return true
		}
		if s.inFlight != nil {
			if !waited {
				before = s.gen
			}
			wait := s.inFlight
			s.mu.Unlock()
			select {
			case <-wait:
				waited = true
				continue
			case <-ctx.Done():
				return false
			}
		}
		done := make(chan struct{})
		s.inFlight = done
		s.mu.Unlock()
		defer func() {
			s.mu.Lock()
			s.inFlight = nil
			close(done)
			s.mu.Unlock()
		}()
		return s.Sample(ctx, projects, now)
	}
}

func (s *Stats) Sample(ctx context.Context, projects []models.Project, now time.Time) bool {
	s.mu.Lock()
	last := s.kept
	s.mu.Unlock()
	if last == nil {
		last = &kept{}
	}
	running, ok := s.readContainers(ctx)
	if !ok || ctx.Err() != nil {
		return false
	}
	disk, diskAt, host := last.disk, last.diskAt, map[string]int64{}
	for k, v := range last.host {
		host[k] = v
	}
	if machine, ok := s.readMachine(ctx); ok {
		host["cpus"], host["memory"] = machine[0], machine[1]
	}
	if ctx.Err() != nil {
		return false
	}
	if disk == nil || diskAt.Before(now.Add(-diskEvery)) {
		if fresh, ok := s.readVolumes(ctx); ok {
			disk, diskAt = fresh, now
		}
		if size := s.diskSize(); size > 0 {
			host["disk"] = size
		}
	}
	if host["disk"] == 0 {
		if size := s.diskSize(); size > 0 {
			host["disk"] = size
		}
	}
	rows := map[string]Reading{}
	for _, p := range projects {
		var mine []container
		pattern := containers(p)
		for _, c := range running {
			if pattern.MatchString(c.name) {
				mine = append(mine, c)
			}
		}
		if len(mine) == 0 {
			continue
		}
		r := Reading{SampledAt: now, Host: host}
		cpuLimits, memoryLimits := true, true
		var nanoCPUs, memoryLimit int64
		for _, c := range mine {
			r.CPUCores += c.cpu
			r.MemoryBytes += c.memory
			nanoCPUs += c.nanoCPUs
			memoryLimit += c.memoryLimit
			cpuLimits = cpuLimits && c.nanoCPUs > 0
			memoryLimits = memoryLimits && c.memoryLimit > 0
		}
		if cpuLimits {
			cores := float64(nanoCPUs) / 1e9
			r.CPULimit = &cores
		}
		if memoryLimits {
			r.MemoryLimit = &memoryLimit
		}
		volume := regexp.MustCompile(`^` + regexp.QuoteMeta(p.Name) + `(\.g\d+)?_.`)
		for name, bytes := range disk {
			if volume.MatchString(name) {
				r.DiskBytes += bytes
			}
		}
		rows[p.Name] = r
	}
	if ctx.Err() != nil {
		return false
	}
	s.mu.Lock()
	s.kept = &kept{sampledAt: now, projects: rows, disk: disk, diskAt: diskAt, host: host}
	s.gen++
	s.mu.Unlock()
	return true
}

func (s *Stats) diskSize() int64 {
	if s.DiskSize != nil {
		return s.DiskSize()
	}
	return RootDisk()
}

func RootDisk() int64 {
	var fs syscall.Statfs_t
	if syscall.Statfs("/", &fs) != nil {
		return 0
	}
	return int64(fs.Blocks) * fs.Bsize
}

func containers(p models.Project) *regexp.Regexp {
	names := []string{regexp.QuoteMeta(p.Name) + `-web-[0-9a-fA-F]{7,}`}
	for _, service := range p.Accessories() {
		names = append(names, regexp.QuoteMeta(p.Name+"-"+service)+`(-g\d+)?`)
	}
	return regexp.MustCompile(`^(` + strings.Join(names, "|") + `)$`)
}

type container struct {
	name                string
	cpu                 float64
	memory, memoryLimit int64
	nanoCPUs            int64
}

func (s *Stats) readContainers(ctx context.Context) ([]container, bool) {
	stats := s.Docker.Run(ctx, []string{"stats", "--no-stream", "--format", "{{json .}}"}, dockercmd.Opts{Timeout: timeout})
	if !stats.OK {
		s.warn(ctx, "docker stats", stats)
		return nil, false
	}
	type row struct{ ID, Name, CPUPerc, MemUsage string }
	var rows []row
	for _, line := range strings.Split(stats.Output, "\n") {
		var r row
		if json.Unmarshal([]byte(line), &r) == nil {
			rows = append(rows, r)
		}
	}
	if len(rows) == 0 {
		return nil, true
	}
	args := []string{"inspect", "--format", "{{slice .Id 0 12}} {{.HostConfig.Memory}} {{.HostConfig.NanoCpus}}"}
	for _, r := range rows {
		args = append(args, r.ID)
	}
	inspected := s.Docker.Run(ctx, args, dockercmd.Opts{Timeout: timeout})
	if !inspected.OK {
		s.warn(ctx, "docker inspect", inspected)
		return nil, false
	}
	limits := map[string][2]int64{}
	for _, line := range strings.Split(inspected.Output, "\n") {
		f := strings.Fields(line)
		if len(f) == 3 {
			memory, _ := strconv.ParseInt(f[1], 10, 64)
			cpus, _ := strconv.ParseInt(f[2], 10, 64)
			limits[f[0]] = [2]int64{memory, cpus}
		}
	}
	out := make([]container, 0, len(rows))
	for _, r := range rows {
		limit := limits[r.ID[:min(12, len(r.ID))]]
		cpu, _ := strconv.ParseFloat(strings.TrimSuffix(r.CPUPerc, "%"), 64)
		used, _, _ := strings.Cut(r.MemUsage, "/")
		out = append(out, container{name: r.Name, cpu: cpu / 100, memory: Bytes(used), memoryLimit: limit[0], nanoCPUs: limit[1]})
	}
	return out, true
}

func (s *Stats) readVolumes(ctx context.Context) (map[string]int64, bool) {
	df := s.Docker.Run(ctx, []string{"system", "df", "-v", "--format", "{{json .Volumes}}"}, dockercmd.Opts{Timeout: timeout})
	if !df.OK {
		s.warn(ctx, "docker system df", df)
		return nil, false
	}
	var volumes []struct{ Name, Size string }
	if err := json.Unmarshal([]byte(df.Output), &volumes); err != nil {
		s.warn(ctx, "docker system df", dockercmd.Result{Output: err.Error()})
		return nil, false
	}
	out := map[string]int64{}
	for _, v := range volumes {
		out[v.Name] = Bytes(v.Size)
	}
	return out, true
}

func (s *Stats) readMachine(ctx context.Context) ([2]int64, bool) {
	info := s.Docker.Run(ctx, []string{"info", "--format", "{{.NCPU}} {{.MemTotal}}"}, dockercmd.Opts{Timeout: timeout})
	if !info.OK {
		s.warn(ctx, "docker info", info)
		return [2]int64{}, false
	}
	var out [2]int64
	for i, f := range strings.Fields(info.Output) {
		if i < 2 {
			out[i], _ = strconv.ParseInt(f, 10, 64)
		}
	}
	return out, true
}

func (s *Stats) warn(ctx context.Context, what string, r dockercmd.Result) {
	if ctx.Err() != nil || s.Log == nil {
		return
	}
	lines := strings.Split(strings.TrimSpace(r.Output), "\n")
	s.Log.Warn("couldn't read the apps' stats ("+what+")", "err", lines[len(lines)-1])
}

var units = map[string]float64{"B": 1, "kB": 1e3, "KB": 1e3, "MB": 1e6, "GB": 1e9, "TB": 1e12,
	"KiB": 1024, "MiB": 1 << 20, "GiB": 1 << 30, "TiB": 1 << 40}

var size = regexp.MustCompile(`^([\d.]+)\s*([A-Za-z]+)$`)

func Bytes(text string) int64 {
	m := size.FindStringSubmatch(strings.TrimSpace(text))
	if m == nil {
		return 0
	}
	n, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return 0
	}
	return int64(math.Round(n * units[m[2]]))
}
