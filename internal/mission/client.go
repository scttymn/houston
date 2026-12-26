package mission

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

var (
	ErrUnauthorized = errors.New("Mission Control refused the runner token")
	ErrTakenOver    = errors.New("the deploy was finished or taken over")
)

type HoldError struct {
	Missing []string
	Message string
}

func (e *HoldError) Error() string { return e.Message }

type BusyError struct {
	Number  int
	Message string
}

func (e *BusyError) Error() string { return e.Message }

type RefusedError struct {
	Message string
}

func (e *RefusedError) Error() string { return e.Message }

const (
	ClientTimeout   = 30 * time.Second
	HandoverTimeout = 5 * time.Minute
)

type Client struct {
	URL          string
	token        string
	http         *http.Client
	handoverHTTP *http.Client
}

func New(baseURL, token string) *Client {
	return &Client{
		URL:          strings.TrimRight(baseURL, "/"),
		token:        token,
		http:         &http.Client{Timeout: ClientTimeout},
		handoverHTTP: &http.Client{Timeout: HandoverTimeout},
	}
}

func FromEnvironment(getenv func(string) string, home string) (*Client, error) {
	base := getenv("HOUSTON_URL")
	if base == "" {
		base = "http://127.0.0.1:3000"
	}
	token := strings.TrimSpace(getenv("HOUSTON_TOKEN"))
	if token == "" {
		data, err := os.ReadFile(filepath.Join(home, ".config", "houston", "runner-token"))
		if err != nil {
			return nil, errors.New("no runner token: set HOUSTON_TOKEN, or put it in ~/.config/houston/runner-token (the installer writes it for the houston user)")
		}
		token = strings.TrimSpace(string(data))
	}
	return New(base, token), nil
}

type Variable struct {
	Name     string `json:"name"`
	Required bool   `json:"required"`
}

type DeployRule struct {
	On     string `json:"on"`
	Branch string `json:"branch"`
	Tags   string `json:"tags"`
}

type SyncRequest struct {
	Name              string     `json:"name"`
	AppService        string     `json:"app_service"`
	Services          []string   `json:"services"`
	Domains           []string   `json:"domains"`
	DefaultSubdomain  *bool      `json:"default_subdomain,omitempty"`
	Variables         []Variable `json:"variables"`
	Health            string     `json:"health"`
	Port              int        `json:"port"`
	DeployRule        DeployRule `json:"deploy_rule"`
	Volumes           []Volume   `json:"volumes,omitempty"`
	Databases         []Database `json:"databases,omitempty"`
	Backups           *Backups   `json:"backups,omitempty"`
	MaintenancePage   string     `json:"maintenance_page,omitempty"`
	RestoreDeploy     int        `json:"restore_deploy,omitempty"`
	DeployToken       string     `json:"-"`
	ClaimedDeploy     int        `json:"claimed_deploy,omitempty"`
	ServingGeneration int        `json:"serving_generation,omitempty"`
	ServingSHA        string     `json:"serving_sha,omitempty"`
	Details           *Details   `json:"details,omitempty"`
}

type Details struct {
	Images  map[string]string `json:"images"`
	CPUs    string            `json:"cpus,omitempty"`
	Memory  string            `json:"memory,omitempty"`
	Console string            `json:"console,omitempty"`
}

type Backups struct {
	Schedule   string `json:"schedule"`
	KeepAuto   int    `json:"keep_auto"`
	KeepDeploy int    `json:"keep_deploy"`
}

type Volume struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

type Database struct {
	Service string `json:"service"`
	Image   string `json:"image"`
}

type SyncResult struct {
	Generation int                    `json:"generation"`
	Project    string                 `json:"project"`
	Host       string                 `json:"host"`
	Hosts      []string               `json:"hosts,omitempty"`
	DNS        string                 `json:"dns"`
	Domains    map[string]DomainState `json:"domains"`
	Warnings   []string               `json:"warnings,omitempty"`
}

type DomainState struct {
	State  string `json:"state"`
	Reason string `json:"reason"`
}

func (c *Client) Sync(ctx context.Context, req SyncRequest) (SyncResult, error) {
	var res SyncResult
	var headers map[string]string
	if req.RestoreDeploy != 0 || req.ClaimedDeploy != 0 {
		headers = map[string]string{"X-Houston-Deploy-Token": req.DeployToken}
	}
	status, body, err := c.do(ctx, http.MethodPost, "/api/projects/sync", headers, req)
	if err != nil {
		return res, err
	}
	if status == http.StatusUnprocessableEntity {
		var hold struct {
			Error   string   `json:"error"`
			Missing []string `json:"missing"`
		}
		if json.Unmarshal(body, &hold) == nil && len(hold.Missing) > 0 {
			return res, &HoldError{Missing: hold.Missing, Message: hold.Error}
		}
	}
	if err := expect(status, body, http.StatusOK); err != nil {
		return res, err
	}
	return res, json.Unmarshal(body, &res)
}

func (c *Client) Secret(ctx context.Context, project, key string) (string, bool, error) {
	status, body, err := c.do(ctx, http.MethodGet, "/api/projects/"+url.PathEscape(project)+"/secrets/"+url.PathEscape(key), nil, nil)
	if err != nil {
		return "", false, err
	}
	if status == http.StatusNotFound {
		return "", false, nil
	}
	if err := expect(status, body, http.StatusOK); err != nil {
		return "", false, err
	}
	return string(body), true, nil
}

type Deploy struct {
	ID                  int      `json:"id"`
	Number              int      `json:"number"`
	Token               string   `json:"token"`
	TookOver            int      `json:"took_over"`
	Host                string   `json:"host,omitempty"`
	Hosts               []string `json:"hosts,omitempty"`
	Fresh               bool     `json:"fresh"`
	Kind                string   `json:"kind"`
	Generation          int      `json:"generation"`
	PreviousGeneration  int      `json:"previous_generation"`
	PreviousAccessories []string `json:"previous_accessories"`
	PreviousVolumes     []string `json:"previous_volumes"`
	PreviousDatabases   []string `json:"previous_databases"`
	Copy                *CopyJob `json:"copy"`
}

type CopyJob struct {
	From         string   `json:"from"`
	Placeholder  string   `json:"placeholder"`
	ExcludeHosts []string `json:"exclude_hosts"`
}

func (d Deploy) IsCopy() bool { return d.Kind == "copy" && d.Copy != nil }

func (d Deploy) Restore() bool { return d.Kind == "restore" }

func (c *Client) StartDeploy(ctx context.Context, project, sha, ref string) (Deploy, error) {
	var d Deploy
	status, body, err := c.do(ctx, http.MethodPost, "/api/projects/"+url.PathEscape(project)+"/deploys", nil, map[string]string{"sha": sha, "ref": ref})
	if err != nil {
		return d, err
	}
	if status == http.StatusConflict {
		var busy struct {
			Error  string `json:"error"`
			Number int    `json:"number"`
		}
		json.Unmarshal(body, &busy)
		return d, &BusyError{Number: busy.Number, Message: busy.Error}
	}
	if err := expect(status, body, http.StatusCreated); err != nil {
		return d, err
	}
	return d, json.Unmarshal(body, &d)
}

type Progress struct {
	Step         string `json:"step,omitempty"`
	Log          string `json:"log,omitempty"`
	Status       string `json:"status,omitempty"`
	Error        string `json:"error,omitempty"`
	ProposedName string `json:"proposed_name,omitempty"`
}

func (c *Client) Report(ctx context.Context, d Deploy, p Progress) error {
	status, body, err := c.do(ctx, http.MethodPatch, "/api/deploys/"+strconv.Itoa(d.ID), map[string]string{"X-Houston-Deploy-Token": d.Token}, p)
	if err != nil {
		return err
	}
	if status == http.StatusConflict {
		return fmt.Errorf("%w: %s", ErrTakenOver, message(body))
	}
	return expect(status, body, http.StatusOK)
}

func (c *Client) do(ctx context.Context, method, path string, headers map[string]string, payload any) (int, []byte, error) {
	return c.doWith(ctx, c.http, method, path, headers, payload)
}

func (c *Client) doWith(ctx context.Context, client *http.Client, method, path string, headers map[string]string, payload any) (int, []byte, error) {
	if client == nil {
		client = c.http
	}
	var reqBody io.Reader
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return 0, nil, err
		}
		reqBody = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.URL+path, reqBody)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, err := client.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("can't reach Mission Control at %s: %w", c.URL, err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if err != nil {
		return 0, nil, err
	}
	if res.StatusCode == http.StatusUnauthorized {
		return 0, nil, ErrUnauthorized
	}
	return res.StatusCode, body, nil
}

func expect(status int, body []byte, want int) error {
	if status == want {
		return nil
	}
	return fmt.Errorf("Mission Control answered %d: %s", status, message(body))
}

func message(body []byte) string {
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(body, &e) == nil && e.Error != "" {
		return e.Error
	}
	return strings.TrimSpace(string(body))
}

type Snapshot struct {
	ID         int    `json:"id"`
	Status     string `json:"status"`
	SnapshotID string `json:"snapshot_id"`
	SHA        string `json:"sha"`
	Bytes      int64  `json:"bytes"`
	Error      string `json:"error"`
}

func (c *Client) Snapshot(ctx context.Context, d Deploy) (Snapshot, error) {
	return c.snapshot(ctx, http.MethodPost, d)
}

func (c *Client) SnapshotStatus(ctx context.Context, d Deploy) (Snapshot, error) {
	return c.snapshot(ctx, http.MethodGet, d)
}

func (c *Client) CopyData(ctx context.Context, d Deploy) (Snapshot, error) {
	return c.deployRun(ctx, http.MethodPost, d, "copy_data")
}

func (c *Client) CopyDataStatus(ctx context.Context, d Deploy) (Snapshot, error) {
	return c.deployRun(ctx, http.MethodGet, d, "copy_data")
}

type HandoverStatus struct {
	HandedOver   []string   `json:"handed_over"`
	HandedOverAt *time.Time `json:"handed_over_at"`
}

func (c *Client) Handover(ctx context.Context, d Deploy) ([]string, error) {
	status, body, err := c.doWith(ctx, c.handoverHTTP, http.MethodPost, "/api/deploys/"+strconv.Itoa(d.ID)+"/handover", map[string]string{"X-Houston-Deploy-Token": d.Token}, nil)
	if err != nil {
		return nil, err
	}
	if status == http.StatusConflict {
		return nil, fmt.Errorf("%w: %s", ErrTakenOver, message(body))
	}
	if status == http.StatusUnprocessableEntity {
		return nil, &RefusedError{Message: message(body)}
	}
	if status != http.StatusOK {
		return nil, errors.New(message(body))
	}
	var moved struct {
		HandedOver []string `json:"handed_over"`
	}
	return moved.HandedOver, json.Unmarshal(body, &moved)
}

func (c *Client) HandoverStatus(ctx context.Context, d Deploy) (HandoverStatus, error) {
	var out HandoverStatus
	status, body, err := c.doWith(ctx, c.handoverHTTP, http.MethodGet, "/api/deploys/"+strconv.Itoa(d.ID)+"/handover", map[string]string{"X-Houston-Deploy-Token": d.Token}, nil)
	if err != nil {
		return out, err
	}
	if status == http.StatusConflict {
		return out, fmt.Errorf("%w: %s", ErrTakenOver, message(body))
	}
	if status != http.StatusOK {
		return out, errors.New(message(body))
	}
	return out, json.Unmarshal(body, &out)
}

func (c *Client) RestoreData(ctx context.Context, d Deploy) (Snapshot, error) {
	return c.deployRun(ctx, http.MethodPost, d, "restore_data")
}

func (c *Client) RestoreDataStatus(ctx context.Context, d Deploy) (Snapshot, error) {
	return c.deployRun(ctx, http.MethodGet, d, "restore_data")
}

func (c *Client) snapshot(ctx context.Context, method string, d Deploy) (Snapshot, error) {
	return c.deployRun(ctx, method, d, "snapshot")
}

func (c *Client) deployRun(ctx context.Context, method string, d Deploy, what string) (Snapshot, error) {
	var s Snapshot
	status, body, err := c.do(ctx, method, "/api/deploys/"+strconv.Itoa(d.ID)+"/"+what, map[string]string{"X-Houston-Deploy-Token": d.Token}, nil)
	if err != nil {
		return s, err
	}
	if status == http.StatusConflict {
		return s, fmt.Errorf("%w: %s", ErrTakenOver, message(body))
	}
	if status != http.StatusOK && status != http.StatusAccepted {
		return s, errors.New(message(body))
	}
	return s, json.Unmarshal(body, &s)
}

type JobProject struct {
	Name        string `json:"name"`
	RepoURL     string `json:"repo_url"`
	Branch      string `json:"branch"`
	ComposePath string `json:"compose_path"`
	DeployKey   string `json:"deploy_key"`
}

type Job struct {
	Deploy     Deploy
	SHA        string
	Ref        string
	Project    JobProject
	KnownHosts []string
}

func (c *Client) Claim(ctx context.Context, runner string, wait int) (Job, bool, error) {
	status, body, err := c.do(ctx, http.MethodPost, "/api/runner/jobs/claim", nil, map[string]any{"runner": runner, "wait": wait})
	if err != nil {
		return Job{}, false, err
	}
	if status == http.StatusNoContent {
		return Job{}, false, nil
	}
	if err := expect(status, body, http.StatusOK); err != nil {
		return Job{}, false, err
	}
	var raw struct {
		Deploy struct {
			Deploy
			SHA string `json:"sha"`
			Ref string `json:"ref"`
		} `json:"deploy"`
		Project    JobProject `json:"project"`
		KnownHosts []string   `json:"known_hosts"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return Job{}, false, err
	}
	return Job{Deploy: raw.Deploy.Deploy, SHA: raw.Deploy.SHA, Ref: raw.Deploy.Ref, Project: raw.Project, KnownHosts: raw.KnownHosts}, true, nil
}
