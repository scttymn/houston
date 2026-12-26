package deploy

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/scttymn/houston/internal/mission"
)

func TestTLA_C5_FenceBeforeTakeover(t *testing.T) {
	const (
		every   = 15 * time.Millisecond
		fence   = 60 * time.Millisecond
		timeout = 30 * time.Millisecond
		stale   = 120 * time.Millisecond
	)
	h := newHarness(t, shopCompose)
	h.timing = Options{HeartbeatEvery: every, FenceAfter: fence, Timeout: 5 * time.Second}
	var (
		mu        sync.Mutex
		pushed    bool
		committed time.Time
		lastOK    time.Time
		stoppedAt time.Time
	)
	tick := make(chan struct{}, 1)
	h.docker.hold = func(what string) time.Duration {
		if what == "push" {
			for len(tick) > 0 {
				<-tick
			}
			<-tick
			mu.Lock()
			pushed = true
			mu.Unlock()
			return 500 * time.Microsecond
		}
		return 0
	}
	h.docker.onStream = func(what string, args []string) {
		if what == "kamal lock release --version "+sha {
			mu.Lock()
			if stoppedAt.IsZero() {
				stoppedAt = time.Now()
			}
			mu.Unlock()
		}
	}
	h.docker.block = func(what string) bool { return what == "kamal accessory boot all --version "+sha }
	h.mission.reportErr = func(p mission.Progress) error {
		mu.Lock()
		ready, c, ok := pushed, committed, lastOK
		mu.Unlock()
		if p.Step == "" && p.Status == "" {
			select {
			case tick <- struct{}{}:
			default:
			}
		}
		switch {
		case !ready:
			return nil
		case c.IsZero():
			now := time.Now()
			time.Sleep(timeout - time.Millisecond)
			mu.Lock()
			committed, lastOK = now, time.Now()
			mu.Unlock()
			return nil
		case time.Since(ok) < fence:
			return errors.New("connection refused")
		default:
			time.Sleep(timeout)
			return errors.New("context deadline exceeded (Client.Timeout exceeded while awaiting headers)")
		}
	}
	h.run()
	mu.Lock()
	defer mu.Unlock()
	if stoppedAt.IsZero() || committed.IsZero() {
		t.Fatalf("no fence (stopped %v, committed %v)", stoppedAt, committed)
	}
	bound := fence + every + timeout
	if took := stoppedAt.Sub(committed); took > bound {
		t.Errorf("fenced %v after its last heartbeat_at; want at most %v (FenceAfter + HeartbeatEvery + client timeout), under the %v takeover threshold",
			took.Round(time.Millisecond), bound, stale)
	}
}
