package deploy

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/scttymn/houston/internal/mission"
)

func TestTLA_C1_LostGoReportIsRetried(t *testing.T) {
	h := newHarness(t, shopCompose)
	h.snapshotEvery = time.Millisecond
	var failedOnce atomic.Bool
	h.mission.reportErr = func(p mission.Progress) error {
		if p.Status == "go" && failedOnce.CompareAndSwap(false, true) {
			return errors.New("Post \"https://mc/api/deploys/9\": read: connection reset by peer")
		}
		return nil
	}
	code := h.run()
	if !failedOnce.Load() {
		t.Fatal("the GO report was never sent")
	}
	if final := h.mission.final(); final.Status != "go" {
		t.Errorf("exit %d, kamal deploy succeeded, but Mission Control never got GO (last status it got: %q); "+
			"the row stays in flight, heartbeats have stopped, and the next claim abandons it as NO-GO", code, final.Status)
	}
}

func TestTLA_C2_NoNoGoAfterTrafficSwitched(t *testing.T) {
	h := newHarness(t, shopCompose)
	h.timing = Options{HeartbeatEvery: 5 * time.Millisecond, FenceAfter: 40 * time.Millisecond, Timeout: 2 * time.Second}
	var switched atomic.Bool
	var mu sync.Mutex
	var downFrom time.Time
	const outage = 100 * time.Millisecond
	h.docker.onStream = func(what string, args []string) {
		switch what {
		case "kamal deploy --skip-push --version " + sha:
			switched.Store(true)
		case "post_deploy":
			mu.Lock()
			downFrom = time.Now()
			mu.Unlock()
		}
	}
	h.docker.hold = func(what string) time.Duration {
		if what == "post_deploy" {
			return outage + 20*time.Millisecond
		}
		return 0
	}
	h.mission.reportErr = func(p mission.Progress) error {
		mu.Lock()
		d := downFrom
		mu.Unlock()
		if !d.IsZero() && time.Since(d) < outage {
			return errors.New("can't reach Mission Control: connection refused")
		}
		return nil
	}
	h.run()
	if !switched.Load() {
		t.Fatal("kamal deploy never ran")
	}
	if final := h.mission.final(); final.Status != "go" || !strings.Contains(final.Error, "lost touch") {
		t.Errorf("final status %q (%q); want go after a fence past the switch: kamal deploy had already switched traffic to %s", final.Status, final.Error, sha[:7])
	}
}

func TestTLA_SwitchIsReportedEvenIfGoIsLost(t *testing.T) {
	h := newHarness(t, shopCompose)
	h.timing = Options{StaleAfter: 20 * time.Millisecond}
	h.snapshotEvery = time.Millisecond
	h.mission.reportErr = func(p mission.Progress) error {
		if p.Status == "go" {
			return errors.New("connection reset by peer")
		}
		return nil
	}
	h.run()
	if !h.reported("Clean up") {
		t.Error("kamal deploy switched traffic, but Clean up was never reported")
	}
}

func TestTLA_DeadlineAfterSwitchFinishesGo(t *testing.T) {
	h := newHarness(t, shopCompose)
	h.timing = Options{Timeout: 500 * time.Millisecond, HeartbeatEvery: 5 * time.Millisecond}
	h.docker.block = func(what string) bool { return what == "post_deploy" }
	h.run()
	if !h.reported("Clean up") {
		t.Fatal("kamal deploy never reached the switch")
	}
	if final := h.mission.final(); final.Status != "go" || !strings.Contains(final.Error, "timed out") {
		t.Errorf("final status %q (%q); want go after a deadline past the switch", final.Status, final.Error)
	}
}

func TestTLA_TakenOverAfterSwitchDoesNotReportGo(t *testing.T) {
	h := newHarness(t, shopCompose)
	h.mission.reportErr = func(p mission.Progress) error {
		if p.Step == "Post-deploy" {
			return fmt.Errorf("%w: deploy #4 is no longer in flight (abandoned)", mission.ErrTakenOver)
		}
		return nil
	}
	if code := h.run(); code != 1 {
		t.Errorf("exit %d, want 1", code)
	}
	if !h.reported("Clean up") {
		t.Error("kamal deploy switched traffic, but Clean up was never reported")
	}
	if final := h.mission.final(); final.Status == "go" {
		t.Errorf("reported %q on a deploy that isn't ours anymore", final.Status)
	}
}
