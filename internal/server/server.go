package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/scttymn/houston/internal/execstream"
)

var ErrRefused = errors.New("the API token was refused (revoked?); run houston login")

type Config struct {
	URL                string `json:"url"`
	Token              string `json:"token"`
	AccessClientID     string `json:"access_client_id,omitempty"`
	AccessClientSecret string `json:"access_client_secret,omitempty"`
	SSH                string `json:"ssh,omitempty"`
}

func configPath(home string) string { return filepath.Join(home, ".config", "houston", "server.json") }

func Load(getenv func(string) string, home string) (Config, error) {
	var c Config
	url, token := getenv("HOUSTON_SERVER"), getenv("HOUSTON_API_TOKEN")
	switch {
	case url != "" && token != "":
		c = Config{URL: url, Token: token}
	case url != "" || token != "":
		return c, errors.New("set both HOUSTON_SERVER and HOUSTON_API_TOKEN (or neither, and run houston login)")
	default:
		data, err := os.ReadFile(configPath(home))
		if err != nil {
			return c, errors.New("not logged in to a server: run houston login <url>, or set HOUSTON_SERVER and HOUSTON_API_TOKEN")
		}
		if err := json.Unmarshal(data, &c); err != nil {
			return c, fmt.Errorf("%s is unreadable: %v; run houston login again", configPath(home), err)
		}
	}
	if id := getenv("HOUSTON_ACCESS_CLIENT_ID"); id != "" {
		c.AccessClientID, c.AccessClientSecret = id, getenv("HOUSTON_ACCESS_CLIENT_SECRET")
	}
	c.URL = strings.TrimRight(c.URL, "/")
	return c, nil
}

func Save(home string, c Config) error {
	dir := filepath.Dir(configPath(home))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".server-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), configPath(home))
}

func Remove(home string) error {
	err := os.Remove(configPath(home))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

const domainMutationTimeout = 5 * time.Minute

type Client struct {
	c          Config
	http       *http.Client
	domainHTTP *http.Client
}

func New(c Config) *Client {
	return &Client{
		c:          c,
		http:       &http.Client{Timeout: 30 * time.Second},
		domainHTTP: &http.Client{Timeout: domainMutationTimeout},
	}
}

type Me struct {
	Token    string `json:"token"`
	Server   string `json:"server"`
	Version  string `json:"version"`
	Latest   string `json:"latest"`
	Updating string `json:"updating"`
}

func (cl *Client) Me(ctx context.Context) (Me, error) {
	var me Me
	return me, cl.getJSON(ctx, "/api/v1/me", &me)
}

func (cl *Client) getJSON(ctx context.Context, path string, into any) error {
	status, body, err := cl.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("%s", message(body))
	}
	return json.Unmarshal(body, into)
}

func (cl *Client) do(ctx context.Context, method, path string, payload any) (int, []byte, error) {
	return cl.doWith(ctx, cl.http, method, path, payload)
}

func (cl *Client) doWith(ctx context.Context, httpClient *http.Client, method, path string, payload any) (int, []byte, error) {
	var reqBody io.Reader
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return 0, nil, err
		}
		reqBody = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, cl.c.URL+path, reqBody)
	if err != nil {
		return 0, nil, err
	}
	cl.headers(req)
	req.Header.Set("Content-Type", "application/json")
	res, err := httpClient.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("can't reach %s: %w", cl.c.URL, err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 16<<20))
	if err != nil {
		return 0, nil, err
	}
	if res.StatusCode == http.StatusUnauthorized {
		return 0, nil, ErrRefused
	}
	return res.StatusCode, body, nil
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

type DomainState struct {
	State  string `json:"state"`
	Reason string `json:"reason"`
}

type DomainEntry struct {
	Host    string `json:"host"`
	Default bool   `json:"default"`
	State   string `json:"state"`
	Reason  string `json:"reason"`
}

type ProjectDomains struct {
	DefaultSubdomain     bool          `json:"default_subdomain"`
	DefaultHost          string        `json:"default_host"`
	CloudflareAutoConfig bool          `json:"cloudflare_auto_config"`
	CloudflareConnected  bool          `json:"cloudflare_connected"`
	Hosts                []string      `json:"hosts"`
	Domains              []DomainEntry `json:"domains"`
}

type Deploy struct {
	Number     int     `json:"number"`
	Fresh      bool    `json:"fresh"`
	Status     string  `json:"status"`
	SHA        string  `json:"sha"`
	Ref        string  `json:"ref"`
	Step       string  `json:"step"`
	Error      string  `json:"error"`
	Runner     string  `json:"runner"`
	StartedAt  string  `json:"started_at"`
	FinishedAt *string `json:"finished_at"`
	Duration   int     `json:"duration"`
	Steps      []Step  `json:"steps"`
	Log        string  `json:"log"`
	LogSize    int     `json:"log_size"`
	LogNext    int     `json:"log_next"`
}

type Step struct {
	Name  string `json:"name"`
	State string `json:"state"`
}

type SecretSummary struct {
	Name     string `json:"name"`
	Required bool   `json:"required"`
	Set      bool   `json:"set"`
}

type Project struct {
	Name                 string                 `json:"name"`
	Status               string                 `json:"status"`
	RunningSHA           string                 `json:"running_sha"`
	Host                 string                 `json:"host"`
	Hosts                []string               `json:"hosts"`
	DefaultSubdomain     *bool                  `json:"default_subdomain"`
	CloudflareAutoConfig *bool                  `json:"cloudflare_auto_config"`
	Domains              map[string]DomainState `json:"domains"`
	LastDeploy           *Deploy                `json:"last_deploy"`
	Stats                *Stats                 `json:"stats"`
	Deleting             *Deletion              `json:"deleting"`
	CopyProposal         *CopyProposal          `json:"copy_proposal"`
	DeployRule           struct {
		On     string `json:"on"`
		Branch string `json:"branch"`
		Tags   string `json:"tags"`
	} `json:"deploy_rule"`
	Services        []string        `json:"services"`
	RepoURL         string          `json:"repo_url"`
	Branch          string          `json:"branch"`
	WebhookVerified bool            `json:"webhook_verified"`
	Secrets         []SecretSummary `json:"secrets"`
	LastBackup      *Backup         `json:"last_backup"`
	Maintenance     Maintenance     `json:"maintenance"`
	BackupSchedule  string          `json:"backup_schedule"`
	TimeZone        string          `json:"time_zone"`
}

func (p Project) PrimaryHost() string {
	if len(p.Hosts) > 0 {
		return p.Hosts[0]
	}
	return p.Host
}

func (p Project) ActiveHosts() []string {
	if len(p.Hosts) > 0 {
		return p.Hosts
	}
	if p.Host != "" {
		return []string{p.Host}
	}
	return nil
}

type Stats struct {
	CPUCores    float64  `json:"cpu_cores"`
	CPULimit    *float64 `json:"cpu_limit"`
	MemoryBytes int64    `json:"memory_bytes"`
	MemoryLimit *int64   `json:"memory_limit"`
	DiskBytes   int64    `json:"disk_bytes"`
}

type Settings struct {
	BaseDomain string `json:"base_domain"`
	TimeZone   string `json:"time_zone"`
}

type Volume struct {
	Name     string `json:"name"`
	Path     string `json:"path"`
	Location string `json:"location"`
	Placed   bool   `json:"placed"`
}

func (cl *Client) Volumes(ctx context.Context, project string) ([]Volume, error) {
	var body struct {
		Volumes []Volume `json:"volumes"`
	}
	return body.Volumes, cl.getJSON(ctx, "/api/v1/projects/"+url.PathEscape(project)+"/volumes", &body)
}

func (cl *Client) PlaceVolume(ctx context.Context, project, volume, location string) (Volume, error) {
	var v Volume
	var loc any
	if location != "" {
		loc = location
	}
	status, body, err := cl.do(ctx, http.MethodPatch, "/api/v1/projects/"+url.PathEscape(project)+"/volumes/"+url.PathEscape(volume), map[string]any{"location": loc})
	if err != nil {
		return v, err
	}
	if status != http.StatusOK {
		return v, fmt.Errorf("%s", message(body))
	}
	return v, json.Unmarshal(body, &v)
}

type Maintenance struct {
	On      bool       `json:"on"`
	Since   *time.Time `json:"since"`
	By      string     `json:"by"`
	Message string     `json:"message"`
}

func (cl *Client) SetMaintenance(ctx context.Context, project string, on bool, text string) (Maintenance, error) {
	body := map[string]any{"on": on}
	if on && text != "" {
		body["message"] = text
	}
	var m Maintenance
	status, resp, err := cl.do(ctx, http.MethodPut, "/api/v1/projects/"+url.PathEscape(project)+"/maintenance", body)
	if err != nil {
		return m, err
	}
	if status != http.StatusOK {
		return m, fmt.Errorf("%s", message(resp))
	}
	return m, json.Unmarshal(resp, &m)
}

type Location struct {
	Name       string `json:"name"`
	Kind       string `json:"kind"`
	Where      string `json:"where"`
	Live       bool   `json:"live"`
	Default    bool   `json:"default"`
	Confirmed  bool   `json:"confirmed"`
	UsedBy     int    `json:"used_by"`
	PruneError string `json:"prune_error"`
}

func (cl *Client) Storage(ctx context.Context) ([]Location, error) {
	var body struct {
		Locations []Location `json:"locations"`
	}
	return body.Locations, cl.getJSON(ctx, "/api/v1/storage", &body)
}

func (cl *Client) MakeDefault(ctx context.Context, name string) error {
	return cl.patch(ctx, "/api/v1/storage/"+url.PathEscape(name), map[string]any{"default": true}, &struct{}{})
}

func (cl *Client) UseStorage(ctx context.Context, project, location string) (string, error) {
	var loc any
	if location != "" {
		loc = location
	}
	var body struct {
		BackupLocation string `json:"backup_location"`
	}
	err := cl.patch(ctx, "/api/v1/projects/"+url.PathEscape(project)+"/backup_target", map[string]any{"location": loc}, &body)
	return body.BackupLocation, err
}

func (cl *Client) patch(ctx context.Context, path string, payload, into any) error {
	status, body, err := cl.do(ctx, http.MethodPatch, path, payload)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("%s", message(body))
	}
	return json.Unmarshal(body, into)
}

func (cl *Client) Settings(ctx context.Context) (Settings, error) {
	var s Settings
	return s, cl.getJSON(ctx, "/api/v1/settings", &s)
}

func (cl *Client) SetTimeZone(ctx context.Context, zone string) (Settings, error) {
	var s Settings
	status, body, err := cl.do(ctx, http.MethodPatch, "/api/v1/settings", map[string]string{"time_zone": zone})
	if err != nil {
		return s, err
	}
	if status != http.StatusOK {
		return s, fmt.Errorf("%s", message(body))
	}
	return s, json.Unmarshal(body, &s)
}

type Snapshot struct {
	ID      string    `json:"id"`
	ShortID string    `json:"short_id"`
	Time    time.Time `json:"time"`
	Kind    string    `json:"kind"`
	Reason  string    `json:"reason"`
	Deploy  int       `json:"deploy"`
	SHA     string    `json:"sha"`
	Bytes   int64     `json:"bytes"`
}

type Backup struct {
	ID         int        `json:"id"`
	Status     string     `json:"status"`
	Kind       string     `json:"kind"`
	Reason     string     `json:"reason"`
	SnapshotID string     `json:"snapshot_id"`
	Bytes      int64      `json:"bytes"`
	Error      string     `json:"error"`
	FinishedAt *time.Time `json:"finished_at"`
}

func (cl *Client) Snapshots(ctx context.Context, project string) ([]Snapshot, error) {
	var body struct {
		Snapshots []Snapshot `json:"snapshots"`
	}
	return body.Snapshots, cl.getJSON(ctx, "/api/v1/projects/"+url.PathEscape(project)+"/snapshots", &body)
}

func (cl *Client) BackupNow(ctx context.Context, project string) (Backup, error) {
	var b Backup
	return b, cl.postJSON(ctx, "/api/v1/projects/"+url.PathEscape(project)+"/backups", nil, &b)
}

func (cl *Client) Backup(ctx context.Context, project, id string) (Backup, error) {
	var b Backup
	return b, cl.getJSON(ctx, "/api/v1/projects/"+url.PathEscape(project)+"/backups/"+url.PathEscape(id), &b)
}

func (cl *Client) Projects(ctx context.Context) ([]Project, error) {
	var body struct {
		Projects []Project `json:"projects"`
	}
	return body.Projects, cl.getJSON(ctx, "/api/v1/projects", &body)
}

func (cl *Client) Project(ctx context.Context, name string) (Project, error) {
	var p Project
	return p, cl.getJSON(ctx, "/api/v1/projects/"+url.PathEscape(name), &p)
}

func domainsPath(project string) string {
	return "/api/v1/projects/" + url.PathEscape(project) + "/domains"
}

func (cl *Client) Domains(ctx context.Context, project string) (ProjectDomains, error) {
	var d ProjectDomains
	return d, cl.getJSON(ctx, domainsPath(project), &d)
}

func (cl *Client) doDomainJSON(ctx context.Context, method, path string, payload any) (ProjectDomains, error) {
	var d ProjectDomains
	status, body, err := cl.doWith(ctx, cl.domainHTTP, method, path, payload)
	if err != nil {
		return d, err
	}
	if status < 200 || status > 299 {
		return d, fmt.Errorf("%s", message(body))
	}
	return d, json.Unmarshal(body, &d)
}

func (cl *Client) AddDomain(ctx context.Context, project, domain string) (ProjectDomains, error) {
	return cl.doDomainJSON(ctx, http.MethodPost, domainsPath(project), map[string]string{"domain": domain})
}

func (cl *Client) RemoveDomain(ctx context.Context, project, domain string) (ProjectDomains, error) {
	return cl.doDomainJSON(ctx, http.MethodDelete, domainsPath(project)+"/"+url.PathEscape(domain), nil)
}

func (cl *Client) SetDefaultSubdomain(ctx context.Context, project string, enabled bool) (ProjectDomains, error) {
	return cl.doDomainJSON(ctx, http.MethodPatch, domainsPath(project), map[string]bool{"default_subdomain": enabled})
}

func (cl *Client) SetCloudflareAutoConfig(ctx context.Context, project string, enabled bool) (ProjectDomains, error) {
	return cl.doDomainJSON(ctx, http.MethodPatch, domainsPath(project), map[string]bool{"cloudflare_auto_config": enabled})
}

func (cl *Client) Deploys(ctx context.Context, project string, page int) ([]Deploy, error) {
	var body struct {
		Deploys []Deploy `json:"deploys"`
	}
	return body.Deploys, cl.getJSON(ctx, fmt.Sprintf("/api/v1/projects/%s/deploys?page=%d", url.PathEscape(project), page), &body)
}

func (cl *Client) Deploy(ctx context.Context, project, number string, from int) (Deploy, error) {
	var d Deploy
	return d, cl.getJSON(ctx, fmt.Sprintf("/api/v1/projects/%s/deploys/%s?log_from=%d", url.PathEscape(project), url.PathEscape(number), from), &d)
}

func (cl *Client) Raw(ctx context.Context, path string) ([]byte, error) {
	status, body, err := cl.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("%s", message(body))
	}
	return body, nil
}

func (cl *Client) Secrets(ctx context.Context, project string) ([]SecretSummary, error) {
	var body struct {
		Secrets []SecretSummary `json:"secrets"`
	}
	return body.Secrets, cl.getJSON(ctx, "/api/v1/projects/"+url.PathEscape(project)+"/secrets", &body)
}

func (cl *Client) SetSecret(ctx context.Context, project, key, value string) error {
	return cl.send(ctx, http.MethodPut, secretPath(project, key), map[string]string{"value": value})
}

func (cl *Client) UnsetSecret(ctx context.Context, project, key string) error {
	return cl.send(ctx, http.MethodDelete, secretPath(project, key), nil)
}

func (cl *Client) GenerateSecret(ctx context.Context, project, key string) error {
	return cl.send(ctx, http.MethodPost, secretPath(project, key)+"/generate", nil)
}

func secretPath(project, key string) string {
	return "/api/v1/projects/" + url.PathEscape(project) + "/secrets/" + url.PathEscape(key)
}

func (cl *Client) send(ctx context.Context, method, path string, payload any) error {
	status, body, err := cl.do(ctx, method, path, payload)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("%s", message(body))
	}
	return nil
}

func (cl *Client) Restore(ctx context.Context, project, snapshot, location, confirm string) (Deploy, error) {
	body := map[string]string{"snapshot": snapshot, "confirm": confirm}
	if location != "" {
		body["location"] = location
	}
	var d Deploy
	return d, cl.postJSON(ctx, "/api/v1/projects/"+url.PathEscape(project)+"/restores", body, &d)
}

type Deletion struct {
	ID               int    `json:"id"`
	Name             string `json:"name"`
	Status           string `json:"status"`
	Step             string `json:"step"`
	Error            string `json:"error"`
	DeleteBackups    bool   `json:"delete_backups"`
	SnapshotID       string `json:"snapshot_id"`
	SnapshotLocation string `json:"snapshot_location"`
	RepoURL          string `json:"repo_url"`
}

func (cl *Client) Delete(ctx context.Context, project, confirm string, deleteBackups bool) (Deletion, error) {
	var body struct {
		Deletion Deletion `json:"deletion"`
	}
	status, raw, err := cl.do(ctx, http.MethodDelete, "/api/v1/projects/"+url.PathEscape(project), map[string]any{"confirm": confirm, "delete_backups": deleteBackups})
	if err != nil {
		return Deletion{}, err
	}
	if status < 200 || status > 299 {
		return Deletion{}, fmt.Errorf("%s", message(raw))
	}
	err = json.Unmarshal(raw, &body)
	return body.Deletion, err
}

type Copy struct {
	ID     int    `json:"id"`
	From   string `json:"from"`
	To     string `json:"to"`
	Status string `json:"status"`
	Deploy int    `json:"deploy"`
	SHA    string `json:"sha"`
	Error  string `json:"error"`
}

type CopyProposal struct {
	Name    string `json:"name"`
	SHA     string `json:"sha"`
	Deploy  int    `json:"deploy"`
	Refusal string `json:"refusal"`
}

func (cl *Client) StartCopy(ctx context.Context, project, confirm string) (Copy, error) {
	var body struct {
		Copy Copy `json:"copy"`
	}
	err := cl.postJSON(ctx, "/api/v1/projects/"+url.PathEscape(project)+"/copy", map[string]string{"confirm": confirm}, &body)
	return body.Copy, err
}

func (cl *Client) CancelCopy(ctx context.Context, project string) (Copy, error) {
	var body struct {
		Copy Copy `json:"copy"`
	}
	err := cl.postJSON(ctx, "/api/v1/projects/"+url.PathEscape(project)+"/copy/cancel", nil, &body)
	return body.Copy, err
}

func (cl *Client) UndoCopy(ctx context.Context, project, confirm string) (Copy, Deletion, error) {
	var body struct {
		Copy     Copy     `json:"copy"`
		Deletion Deletion `json:"deletion"`
	}
	err := cl.postJSONWith(ctx, cl.domainHTTP, "/api/v1/projects/"+url.PathEscape(project)+"/copy/undo", map[string]string{"confirm": confirm}, &body)
	return body.Copy, body.Deletion, err
}

func (cl *Client) SetRepo(ctx context.Context, project, repoURL string) (string, error) {
	status, body, err := cl.do(ctx, http.MethodPut, "/api/v1/projects/"+url.PathEscape(project)+"/repo", map[string]string{"repo_url": repoURL})
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("%s", message(body))
	}
	var set struct {
		RepoURL string `json:"repo_url"`
	}
	return set.RepoURL, json.Unmarshal(body, &set)
}

func (cl *Client) Deletion(ctx context.Context, id int) (Deletion, error) {
	var d Deletion
	return d, cl.getJSON(ctx, "/api/v1/deletions/"+fmt.Sprint(id), &d)
}

func (cl *Client) DeployNow(ctx context.Context, project string, fresh bool) (Deploy, error) {
	var d Deploy
	var body any
	if fresh {
		body = map[string]bool{"fresh": true}
	}
	return d, cl.postJSON(ctx, "/api/v1/projects/"+url.PathEscape(project)+"/deploys", body, &d)
}

type Access struct {
	OK      bool   `json:"ok"`
	Message string `json:"message"`
}

type Link struct {
	ID        int    `json:"id"`
	DeployKey string `json:"deploy_key"`
	Access    Access `json:"access"`
}

type LinkRead struct {
	OK    bool `json:"ok"`
	Found struct {
		Name      string   `json:"name"`
		SHA       string   `json:"sha"`
		Branch    string   `json:"branch"`
		Domains   []string `json:"domains"`
		Variables []struct {
			Name     string `json:"name"`
			Required bool   `json:"required"`
		} `json:"variables"`
	} `json:"found"`
	Problems string `json:"problems"`
}

type Webhook struct {
	URL      string  `json:"url"`
	Verified bool    `json:"verified"`
	Secret   *string `json:"secret"`
}

type LinkSaved struct {
	Project       string  `json:"project"`
	WebhookURL    string  `json:"webhook_url"`
	WebhookSecret *string `json:"webhook_secret"`
}

func (cl *Client) CreateLink(ctx context.Context, repoURL string) (Link, error) {
	var l Link
	return l, cl.postJSON(ctx, "/api/v1/links", map[string]string{"repo_url": repoURL}, &l)
}

func (cl *Client) LinkAccess(ctx context.Context, id int) (Access, error) {
	var a Access
	return a, cl.postJSON(ctx, fmt.Sprintf("/api/v1/links/%d/access", id), nil, &a)
}

func (cl *Client) LinkRead(ctx context.Context, id int, branch, composePath string) (LinkRead, error) {
	var r LinkRead
	return r, cl.postJSON(ctx, fmt.Sprintf("/api/v1/links/%d/read", id), map[string]string{"branch": branch, "compose_path": composePath}, &r)
}

func (cl *Client) LinkSave(ctx context.Context, id int) (LinkSaved, error) {
	var l LinkSaved
	return l, cl.postJSON(ctx, fmt.Sprintf("/api/v1/links/%d/save", id), nil, &l)
}

func (cl *Client) Webhook(ctx context.Context, project string, rotate bool) (Webhook, error) {
	var w Webhook
	path := "/api/v1/projects/" + url.PathEscape(project) + "/webhook"
	if rotate {
		return w, cl.postJSON(ctx, path+"/rotate", nil, &w)
	}
	return w, cl.getJSON(ctx, path, &w)
}

func (cl *Client) postJSON(ctx context.Context, path string, payload, into any) error {
	return cl.postJSONWith(ctx, cl.http, path, payload, into)
}

func (cl *Client) postJSONWith(ctx context.Context, httpClient *http.Client, path string, payload, into any) error {
	status, body, err := cl.doWith(ctx, httpClient, http.MethodPost, path, payload)
	if err != nil {
		return err
	}
	if status < 200 || status > 299 {
		return fmt.Errorf("%s", message(body))
	}
	return json.Unmarshal(body, into)
}

func (cl *Client) Logs(ctx context.Context, project string, follow bool, tail int, w io.Writer) error {
	q := url.Values{"tail": {fmt.Sprint(tail)}}
	if follow {
		q.Set("follow", "1")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cl.c.URL+"/api/v1/projects/"+url.PathEscape(project)+"/logs?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	cl.headers(req)
	res, err := (&http.Client{}).Do(req)
	if err != nil {
		return fmt.Errorf("can't reach %s: %w", cl.c.URL, err)
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusUnauthorized {
		return ErrRefused
	}
	if res.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
		return fmt.Errorf("%s", message(body))
	}
	_, err = io.Copy(w, res.Body)
	return err
}

var ErrNoExec = errors.New("this server's Houston doesn't have exec --server yet; update it: houston update")

func (cl *Client) Exec(ctx context.Context, project string, command []string, stdout, stderr io.Writer) (int, error) {
	data, err := json.Marshal(map[string]any{"command": command})
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cl.c.URL+"/api/v1/projects/"+url.PathEscape(project)+"/exec", bytes.NewReader(data))
	if err != nil {
		return 0, err
	}
	cl.headers(req)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", execstream.ContentType+", application/json")
	res, err := (&http.Client{}).Do(req)
	if err != nil {
		return 0, fmt.Errorf("can't reach %s: %w", cl.c.URL, err)
	}
	defer res.Body.Close()
	ours := res.Header.Get(execstream.Header) != ""
	switch {
	case res.StatusCode == http.StatusUnauthorized:
		return 0, ErrRefused
	case !ours && (res.StatusCode == http.StatusNotFound || res.StatusCode == http.StatusMethodNotAllowed):
		return 0, ErrNoExec
	case res.StatusCode != http.StatusOK:
		body, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
		return 0, fmt.Errorf("%s", message(body))
	case !ours || res.Header.Get("Content-Type") != execstream.ContentType:
		return 0, fmt.Errorf("%s didn't answer as Mission Control's exec route (a proxy's page, or Cloudflare Access?)", cl.c.URL)
	}
	return execstream.Read(res.Body, stdout, stderr)
}

type SnapshotDownload struct {
	Filename string
	Body     io.ReadCloser
}

func (cl *Client) DownloadSnapshot(ctx context.Context, project, snapshot, location string) (SnapshotDownload, error) {
	path := cl.c.URL + "/api/v1/projects/" + url.PathEscape(project) + "/snapshots/" + url.PathEscape(snapshot) + "/download"
	if location != "" {
		path += "?" + url.Values{"location": {location}}.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, path, nil)
	if err != nil {
		return SnapshotDownload{}, err
	}
	cl.headers(req)
	res, err := (&http.Client{}).Do(req)
	if err != nil {
		return SnapshotDownload{}, fmt.Errorf("can't reach %s: %w", cl.c.URL, err)
	}
	if res.StatusCode != http.StatusOK {
		defer res.Body.Close()
		if res.StatusCode == http.StatusUnauthorized {
			return SnapshotDownload{}, ErrRefused
		}
		body, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
		return SnapshotDownload{}, fmt.Errorf("%s", message(body))
	}
	name := project + "-" + snapshot + ".zip"
	if _, params, err := mime.ParseMediaType(res.Header.Get("Content-Disposition")); err == nil {
		if base := filepath.Base(filepath.FromSlash(params["filename"])); params["filename"] != "" && base != "." && base != ".." && base != string(filepath.Separator) {
			name = base
		}
	}
	return SnapshotDownload{Filename: name, Body: res.Body}, nil
}

func (cl *Client) headers(req *http.Request) {
	req.Header.Set("Authorization", "Bearer "+cl.c.Token)
	if cl.c.AccessClientID != "" {
		req.Header.Set("CF-Access-Client-Id", cl.c.AccessClientID)
		req.Header.Set("CF-Access-Client-Secret", cl.c.AccessClientSecret)
	}
}

func (cl *Client) SSHTarget(getenv func(string) string) string {
	if t := getenv("HOUSTON_SSH"); t != "" {
		return t
	}
	return cl.c.SSH
}

type CloudflareView struct {
	Tunnel *struct {
		ID     string `json:"id"`
		Name   string `json:"name"`
		Status string `json:"status"`
	} `json:"tunnel"`
	Connections []struct {
		Colo    string `json:"colo"`
		Version string `json:"version"`
		Origin  string `json:"origin"`
		Since   string `json:"since"`
	} `json:"connections"`
	Routes        []CloudflareRoute `json:"routes"`
	MissingRoutes []CloudflareRoute `json:"missing_routes"`
	Drift         bool              `json:"drift"`
	Records       []struct {
		Zone    string `json:"zone"`
		Name    string `json:"name"`
		Project string `json:"project"`
		Proxied bool   `json:"proxied"`
		Here    bool   `json:"here"`
	} `json:"records"`
	Problems []string `json:"problems"`
}

type CloudflareRoute struct {
	Hostname *string `json:"hostname"`
	Path     *string `json:"path"`
	Service  string  `json:"service"`
	Drift    bool    `json:"drift"`
}

type CloudflareTokenResult struct {
	Replaced bool `json:"replaced"`
	Checks   []struct {
		OK    bool   `json:"ok"`
		Label string `json:"label"`
	} `json:"checks"`
}

type CloudflareRepairResult struct {
	Item   string `json:"item"`
	State  string `json:"state"`
	Reason string `json:"reason"`
}

func (cl *Client) Cloudflare(ctx context.Context) (CloudflareView, error) {
	var v CloudflareView
	return v, cl.getJSON(ctx, "/api/v1/cloudflare", &v)
}

func (cl *Client) ReplaceCloudflareToken(ctx context.Context, token string) (CloudflareTokenResult, error) {
	var res CloudflareTokenResult
	status, body, err := cl.do(ctx, http.MethodPut, "/api/v1/cloudflare/token", map[string]string{"token": token})
	if err != nil {
		return res, err
	}
	if status != http.StatusOK && status != http.StatusUnprocessableEntity {
		return res, fmt.Errorf("%s", message(body))
	}
	return res, json.Unmarshal(body, &res)
}

func (cl *Client) RepairCloudflare(ctx context.Context) ([]CloudflareRepairResult, error) {
	var res struct {
		Results []CloudflareRepairResult `json:"results"`
	}
	return res.Results, cl.postJSON(ctx, "/api/v1/cloudflare/repair", nil, &res)
}

type PortView struct {
	Open    bool   `json:"open"`
	Address string `json:"address"`
	Saved   string `json:"saved"`
	Message string `json:"message"`
}

func (cl *Client) Port(ctx context.Context) (PortView, error) {
	var v PortView
	return v, cl.getJSON(ctx, "/api/v1/port", &v)
}

func (cl *Client) SetPort(ctx context.Context, open bool) (PortView, error) {
	var v PortView
	status, body, err := cl.do(ctx, http.MethodPut, "/api/v1/port", map[string]bool{"open": open})
	if err != nil {
		return v, err
	}
	if status != http.StatusAccepted {
		return v, fmt.Errorf("%s", message(body))
	}
	return v, json.Unmarshal(body, &v)
}

type UpdateView struct {
	Version string        `json:"version"`
	Latest  string        `json:"latest"`
	Update  *ServerUpdate `json:"update"`
	Message string        `json:"message"`
}

type ServerUpdate struct {
	ID     int    `json:"id"`
	To     string `json:"to"`
	From   string `json:"from"`
	Status string `json:"status"`
	Step   string `json:"step"`
	Log    string `json:"log"`
}

func (cl *Client) Update(ctx context.Context) (UpdateView, error) {
	var v UpdateView
	return v, cl.getJSON(ctx, "/api/v1/update", &v)
}

func (cl *Client) CheckUpdate(ctx context.Context) (UpdateView, error) {
	var v UpdateView
	status, body, err := cl.do(ctx, http.MethodPost, "/api/v1/update/check", nil)
	if err != nil {
		return v, err
	}
	if status != http.StatusOK {
		return v, fmt.Errorf("%s", message(body))
	}
	return v, json.Unmarshal(body, &v)
}

func (cl *Client) StartUpdate(ctx context.Context, version string) (UpdateView, error) {
	var v UpdateView
	payload := map[string]string{}
	if version != "" {
		payload["version"] = version
	}
	status, body, err := cl.do(ctx, http.MethodPost, "/api/v1/update", payload)
	if err != nil {
		return v, err
	}
	if status != http.StatusAccepted {
		return v, fmt.Errorf("%s", message(body))
	}
	if err := json.Unmarshal(body, &v); err != nil {
		return v, err
	}
	if v.Update == nil {
		return v, fmt.Errorf("the server didn't say which update it started")
	}
	return v, nil
}
