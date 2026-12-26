package port

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/scttymn/gantry/db"

	"github.com/scttymn/houston/mission_control/app/models"
	"github.com/scttymn/houston/mission_control/app/services/dockercmd"
	"github.com/scttymn/houston/mission_control/app/services/owncontainer"
)

const Helper = "houston-port-3000"

type Refused string

func (r Refused) Error() string { return string(r) }

type Port struct {
	DB          *db.DB
	Own         owncontainer.Own
	RunnerImage string

	mu      sync.Mutex
	address string
	readAt  time.Time
}

func (p *Port) Address(ctx context.Context) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.address != "" && time.Since(p.readAt) < time.Hour {
		return p.address
	}
	p.address, p.readAt = p.Own.PortAddress(ctx), time.Now()
	return p.address
}

func (p *Port) Set(ctx context.Context, open bool) error {
	file, dir := p.Own.ComposeFile(ctx)
	if file == "" || dir == "" {
		return Refused("can't change it from here: this Mission Control wasn't started by Houston's installer")
	}
	if p.RunnerImage == "" {
		return Refused("can't change it from here yet: run the installer once more (it tells Mission Control the runner image to do it with)")
	}
	bind := "127.0.0.1"
	if open {
		bind = "0.0.0.0"
	}
	ran := p.Own.Docker.Run(ctx, []string{"run", "-d", "--rm", "--name", Helper, "--user", "0", "-e", "HOUSTON_BIND=" + bind,
		"-v", "/var/run/docker.sock:/var/run/docker.sock", "-v", dir + ":" + dir + ":ro",
		"--entrypoint", "sh", p.RunnerImage, "-c", "sleep 5 && exec docker compose -f " + file + " up -d --no-deps mission-control"},
		dockercmd.Opts{Timeout: 30 * time.Second})
	if !ran.OK {
		return Refused("can't change it right now: " + lastLine(ran.Output))
	}
	return models.New(p.DB.Write).SetPortOpen(ctx, models.SetPortOpenParams{PortOpen: open, UpdatedAt: time.Now()})
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}
