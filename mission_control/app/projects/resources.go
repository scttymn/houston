package projects

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/scttymn/gantry/db"
	"github.com/scttymn/gantry/turbo"
	"github.com/scttymn/gantry/web"
	"github.com/scttymn/gantry/ws"

	"github.com/scttymn/houston/mission_control/app/models"
	"github.com/scttymn/houston/mission_control/app/services/appstats"
)

const (
	ResourcesPath        = "/ws/resources"
	resourceRoom         = "flight_board_resources"
	defaultStatsInterval = 30 * time.Second
)

type SessionCheck func(context.Context) (bool, error)

type SessionValidator func(*http.Request) (SessionCheck, error)

type ResourceStream struct {
	DB       *db.DB
	Stats    *appstats.Stats
	Log      *slog.Logger
	Interval time.Duration

	hub          *ws.Hub
	wake         chan struct{}
	closed       chan struct{}
	closeOnce    sync.Once
	mu           sync.Mutex
	isClosed     bool
	sessions     map[*ws.Client]SessionCheck
	joined       bool
	cancelSample context.CancelFunc
}

func NewResourceStream(d *db.DB, stats *appstats.Stats, log *slog.Logger) *ResourceStream {
	return &ResourceStream{
		DB:       d,
		Stats:    stats,
		Log:      log,
		Interval: defaultStatsInterval,
		hub:      ws.New(ws.Options{ClientIP: web.ClientIP, MaxClientsPerIP: 64, DropOldest: true, Workers: 2}),
		wake:     make(chan struct{}, 1),
		closed:   make(chan struct{}),
		sessions: map[*ws.Client]SessionCheck{},
	}
}

func (s *ResourceStream) Serve(w http.ResponseWriter, r *http.Request, validate SessionValidator) error {
	check, err := validate(r)
	if err != nil {
		if r.Context().Err() == nil && s.Log != nil {
			s.Log.Warn("couldn't verify session for resource stats", "err", err)
		}
		http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
		return nil
	}
	if check == nil {
		http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
		return nil
	}
	_ = s.hub.Accept(w, r, resourceRoom, "", ws.Handler{
		OnJoin:  func(c *ws.Client) { s.onJoin(c, check) },
		OnLeave: s.onLeave,
	})
	return nil
}

func (s *ResourceStream) Close() {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.isClosed = true
		cancel := s.cancelSample
		s.cancelSample = nil
		s.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		close(s.closed)
		s.hub.Close()
	})
}

func (s *ResourceStream) Clients() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sessions)
}

func (s *ResourceStream) onJoin(c *ws.Client, check SessionCheck) {
	s.mu.Lock()
	s.sessions[c] = check
	s.joined = true
	s.mu.Unlock()
	s.signal()
}

func (s *ResourceStream) onLeave(c *ws.Client) {
	var cancel context.CancelFunc
	s.mu.Lock()
	delete(s.sessions, c)
	if len(s.sessions) == 0 {
		s.joined = false
		cancel = s.cancelSample
		s.cancelSample = nil
	}
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.signal()
}

func (s *ResourceStream) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *ResourceStream) interval() time.Duration {
	if s.Interval > 0 {
		return s.Interval
	}
	return defaultStatsInterval
}

func (s *ResourceStream) freshFor() time.Duration {
	return min(appstats.FreshFor, s.interval())
}

func (s *ResourceStream) Run(ctx context.Context) {
	var ticker *time.Ticker
	var tickC <-chan time.Time
	stopTicker := func() {
		if ticker != nil {
			ticker.Stop()
			ticker = nil
			tickC = nil
		}
	}
	defer stopTicker()

	for {
		select {
		case <-ctx.Done():
			return
		case <-s.closed:
			return
		case <-s.wake:
			needsPush, sampleCtx, cancel := s.beginStep(ctx)
			if sampleCtx == nil {
				stopTicker()
				continue
			}
			if ticker == nil {
				ticker = time.NewTicker(s.interval())
				tickC = ticker.C
			}
			if needsPush {
				if s.push(sampleCtx, false) {
					ticker.Reset(s.interval())
				}
			}
			s.endStep(cancel)
		case <-tickC:
			_, sampleCtx, cancel := s.beginStep(ctx)
			if sampleCtx == nil {
				stopTicker()
				continue
			}
			s.push(sampleCtx, true)
			s.endStep(cancel)
		}
	}
}

func (s *ResourceStream) beginStep(ctx context.Context) (bool, context.Context, context.CancelFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.isClosed || len(s.sessions) == 0 || ctx.Err() != nil {
		return false, nil, nil
	}
	needsPush := s.joined
	s.joined = false
	sampleCtx, cancel := context.WithCancel(ctx)
	s.cancelSample = cancel
	return needsPush, sampleCtx, cancel
}

func (s *ResourceStream) endStep(cancel context.CancelFunc) {
	s.mu.Lock()
	s.cancelSample = nil
	s.mu.Unlock()
	cancel()
}

type clientCheck struct {
	client *ws.Client
	valid  SessionCheck
}

func (s *ResourceStream) pruneSessions(ctx context.Context) bool {
	s.mu.Lock()
	checks := make([]clientCheck, 0, len(s.sessions))
	for c, valid := range s.sessions {
		checks = append(checks, clientCheck{client: c, valid: valid})
	}
	s.mu.Unlock()

	var expired []*ws.Client
	checkFailed := false
	for _, item := range checks {
		ok, err := item.valid(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return false
			}
			if !checkFailed && s.Log != nil {
				s.Log.Warn("couldn't verify session for resource stats", "err", err)
			}
			checkFailed = true
			continue
		}
		if !ok {
			expired = append(expired, item.client)
		}
	}
	if len(expired) == 0 {
		return len(checks) > 0 && !checkFailed
	}
	s.mu.Lock()
	for _, c := range expired {
		delete(s.sessions, c)
	}
	remaining := len(s.sessions)
	if remaining == 0 {
		s.joined = false
	}
	s.mu.Unlock()
	for _, c := range expired {
		c.Close(ws.StatusPolicyViolation, "session ended")
	}
	if remaining == 0 {
		s.signal()
	}
	return remaining > 0 && !checkFailed
}

func (s *ResourceStream) push(ctx context.Context, force bool) bool {
	if !s.pruneSessions(ctx) {
		return false
	}
	projects, err := models.New(s.DB.Read).Projects(ctx)
	if err != nil {
		if ctx.Err() == nil && s.Log != nil {
			s.Log.Warn("couldn't list projects for resource stats", "err", err)
		}
		return false
	}
	if len(projects) == 0 {
		return false
	}
	maxAge := s.freshFor()
	if force {
		maxAge = 0
	}
	sampled := s.Stats.Refresh(ctx, projects, time.Now(), maxAge)
	if ctx.Err() != nil {
		return false
	}
	if sampled && !s.pruneSessions(ctx) {
		return sampled
	}
	now := time.Now()
	var buf bytes.Buffer
	for _, p := range projects {
		action := turbo.Action{
			Name:    "update",
			Targets: "[data-resources='" + p.Name + "']",
			Content: Resources(s.Stats.For(p.Name), now),
		}
		if err := action.Render(ctx, &buf); err != nil {
			if ctx.Err() == nil && s.Log != nil {
				s.Log.Warn("couldn't render the apps' stats", "err", err)
			}
			return sampled
		}
	}
	s.hub.BroadcastFrame(resourceRoom, ws.NewTextFrame(buf.Bytes()), "")
	return sampled
}

func resourceSocketURL(r *http.Request) string {
	scheme := "ws"
	if web.Scheme(r) == "https" {
		scheme = "wss"
	}
	return (&url.URL{Scheme: scheme, Host: r.Host, Path: ResourcesPath}).String()
}
