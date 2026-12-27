package dns

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/scttymn/houston/mission_control/app/models"
	"github.com/scttymn/houston/mission_control/app/services/cloudflare"
)

type PointAction string

const (
	PointUnchanged        PointAction = ""
	PointCreated          PointAction = "created"
	PointRepointed        PointAction = "repointed"
	PointUncertainCreate  PointAction = "create_uncertain"
	PointUncertainRepoint PointAction = "repoint_uncertain"
)

type PointResult struct {
	State    models.DomainState
	Action   PointAction
	Previous *cloudflare.Record
}

func (r PointResult) NeedsRollback() bool {
	switch r.Action {
	case PointCreated, PointUncertainCreate:
		return true
	case PointRepointed, PointUncertainRepoint:
		return r.Previous != nil
	default:
		return false
	}
}

func (r PointResult) Rollback(ctx context.Context, prov Provider, p models.Project, domain string) error {
	switch r.Action {
	case PointCreated, PointUncertainCreate:
		_, err := prov.RemoveDomain(ctx, p, domain)
		return err
	case PointRepointed, PointUncertainRepoint:
		if r.Previous == nil {
			return nil
		}
		return prov.RestoreDomain(ctx, p, domain, *r.Previous)
	default:
		return nil
	}
}

type RemoveResult struct {
	Previous *cloudflare.Record
}

func (r RemoveResult) NeedsRollback() bool {
	return r.Previous != nil
}

func (r RemoveResult) Rollback(ctx context.Context, prov Provider, p models.Project, domain string) error {
	if r.Previous == nil {
		return nil
	}
	return prov.RestoreDomain(ctx, p, domain, *r.Previous)
}

type TransferAction string

const (
	TransferUnchanged    TransferAction = ""
	TransferAlreadyOwned TransferAction = "already_owned"
	TransferMissing      TransferAction = "missing"
	TransferNoZone       TransferAction = "no_zone"
	TransferMoved        TransferAction = "moved"
	TransferUncertain    TransferAction = "uncertain"
)

type TransferResult struct {
	Action  TransferAction
	Drifted bool
}

func (r TransferResult) NeedsRollback() bool {
	return r.Action == TransferMoved || r.Action == TransferUncertain
}

func (r TransferResult) Rollback(ctx context.Context, prov Provider, fromProject, toProject, domain string) error {
	if !r.NeedsRollback() {
		return nil
	}
	_, err := prov.TransferDomain(ctx, toProject, fromProject, domain)
	return err
}

type RemovalEvent struct {
	Name    string
	Removed bool
	Reason  string
}

type Provider interface {
	Configured() bool
	Check(ctx context.Context) error
	PointDomain(ctx context.Context, p models.Project, domain string) models.DomainState
	EnsureDomain(ctx context.Context, p models.Project, domain string) PointResult
	RemoveDomain(ctx context.Context, p models.Project, domain string) (RemoveResult, error)
	RestoreDomain(ctx context.Context, p models.Project, domain string, previous cloudflare.Record) error
	TransferDomain(ctx context.Context, fromProject, toProject, domain string) (TransferResult, error)
	RemoveProjectRecords(ctx context.Context, q *models.Queries, p models.Project) ([]RemovalEvent, error)
	PointServiceHost(ctx context.Context, label string) models.DomainState
	PushRoutes(ctx context.Context, q *models.Queries, to Services) error
}

type DNS struct {
	Installation models.Installation
	API          string
}

func (d DNS) Configured() bool {
	return d.Installation.CloudflareConnectedAt.Valid && d.Installation.CloudflareApiToken.Reveal() != "" && d.Installation.TunnelID != ""
}

func (d DNS) Check(ctx context.Context) error {
	var records []cloudflare.Record
	return d.client().Get(ctx, "/zones/"+d.Installation.CloudflareZoneID+"/dns_records", url.Values{"per_page": {"1"}}, &records)
}

func (d DNS) client() cloudflare.Client {
	return cloudflare.Client{Token: d.Installation.CloudflareApiToken.Reveal(), Base: d.API}
}

func comment(p models.Project) string { return projectComment(p.Name) }

func projectComment(name string) string { return cloudflare.Managed + " project:" + name }

var owner = regexp.MustCompile(`^` + regexp.QuoteMeta(cloudflare.Managed) + ` project:(\S+)$`)

func (d DNS) PointDomain(ctx context.Context, p models.Project, domain string) models.DomainState {
	return d.EnsureDomain(ctx, p, domain).State
}

func (d DNS) EnsureDomain(ctx context.Context, p models.Project, domain string) PointResult {
	res, err := d.ensureDomain(ctx, p, domain)
	var cf *cloudflare.Error
	if errors.As(err, &cf) {
		res.State = models.DomainState{State: "CAN'T CHECK", Reason: "Cloudflare: " + cf.Msg}
		return res
	}
	if err != nil {
		res.State = models.DomainState{State: "CAN'T CHECK", Reason: err.Error()}
		return res
	}
	return res
}

func (d DNS) ensureDomain(ctx context.Context, p models.Project, domain string) (PointResult, error) {
	zone := &cloudflare.Zone{ID: d.Installation.CloudflareZoneID, Status: "active"}
	if d.underBase(domain) {
		if d.Installation.DnsMode != "per_host" {
			return PointResult{State: models.DomainState{State: "WILDCARD"}}, nil
		}
	} else {
		var err error
		if zone, err = d.client().ZoneOf(ctx, domain); err != nil {
			return PointResult{}, err
		}
		if zone == nil {
			labels := strings.Split(domain, ".")
			apex := strings.Join(labels[max(len(labels)-2, 0):], ".")
			return PointResult{State: models.DomainState{State: "ZONE NOT IN CLOUDFLARE YET", Reason: "Add " + apex + " to Cloudflare (adding a zone is manual), then add the domain again or run houston cloudflare repair"}}, nil
		}
	}
	records := cloudflare.Records{Client: d.client(), Zone: zone.ID}
	existing, err := records.Find(ctx, domain)
	if err != nil {
		return PointResult{}, err
	}
	if existing != nil && existing.Comment != comment(p) {
		reason := fmt.Sprintf("%s has a record Houston didn't create for %s; remove it in Cloudflare to move the domain here", domain, p.Name)
		if m := owner.FindStringSubmatch(existing.Comment); m != nil {
			reason = fmt.Sprintf("%s belongs to project %s; if %s is gone or no longer auto-managed, remove the record in Cloudflare", domain, m[1], m[1])
		}
		return PointResult{State: models.DomainState{State: "NO-GO", Reason: reason}}, nil
	}
	zoneState := models.DomainState{State: "DNS OK"}
	if zone.Status != "active" {
		zoneState = models.DomainState{State: "DNS PENDING", Reason: "the zone's nameservers aren't switched to Cloudflare yet"}
	}
	if existing != nil {
		copied := *existing
		previous := &copied
		if !recordDiffers(*existing, d.Installation.TunnelID, comment(p)) {
			return PointResult{State: zoneState, Action: PointUnchanged, Previous: previous}, nil
		}
		if err := records.Point(ctx, domain, d.Installation.TunnelID, existing, comment(p)); err != nil {
			return PointResult{Action: PointUncertainRepoint, Previous: previous}, err
		}
		return PointResult{State: zoneState, Action: PointRepointed, Previous: previous}, nil
	}
	if err := records.Point(ctx, domain, d.Installation.TunnelID, nil, comment(p)); err != nil {
		return PointResult{Action: PointUncertainCreate}, err
	}
	return PointResult{State: zoneState, Action: PointCreated}, nil
}

func recordDiffers(r cloudflare.Record, tunnelID, wantComment string) bool {
	return r.Type != "CNAME" || r.Content != cloudflare.Target(tunnelID) || !r.Proxied || r.Comment != wantComment
}

func (d DNS) zoneID(ctx context.Context, domain string) (string, error) {
	if d.underBase(domain) {
		return d.Installation.CloudflareZoneID, nil
	}
	zone, err := d.client().ZoneOf(ctx, domain)
	if err != nil || zone == nil {
		return "", err
	}
	return zone.ID, nil
}

func (d DNS) RemoveDomain(ctx context.Context, p models.Project, domain string) (RemoveResult, error) {
	zone, err := d.zoneID(ctx, domain)
	if err != nil || zone == "" {
		return RemoveResult{}, err
	}
	records := cloudflare.Records{Client: d.client(), Zone: zone}
	existing, err := records.Find(ctx, domain)
	if err != nil || existing == nil || existing.Comment != comment(p) || existing.Content != cloudflare.Target(d.Installation.TunnelID) {
		return RemoveResult{}, err
	}
	copied := *existing
	if err := records.Delete(ctx, copied); err != nil {
		return RemoveResult{Previous: &copied}, err
	}
	return RemoveResult{Previous: &copied}, nil
}

func (d DNS) RestoreDomain(ctx context.Context, p models.Project, domain string, previous cloudflare.Record) error {
	zone, err := d.zoneID(ctx, domain)
	if err != nil || zone == "" {
		return err
	}
	records := cloudflare.Records{Client: d.client(), Zone: zone}
	current, err := records.Find(ctx, domain)
	if err != nil {
		return err
	}
	name := previous.Name
	if name == "" {
		name = domain
	}
	rec := cloudflare.Record{
		Type:    previous.Type,
		Name:    name,
		Content: previous.Content,
		Proxied: previous.Proxied,
		Comment: previous.Comment,
	}
	if current != nil {
		if current.Comment != comment(p) && current.Comment != previous.Comment {
			return nil
		}
		if current.Type == rec.Type && current.Content == rec.Content && current.Proxied == rec.Proxied && current.Comment == rec.Comment {
			return nil
		}
		return d.client().Patch(ctx, "/zones/"+zone+"/dns_records/"+current.ID, rec, nil)
	}
	return d.client().Post(ctx, "/zones/"+zone+"/dns_records", rec, nil)
}

func (d DNS) TransferDomain(ctx context.Context, fromProject, toProject, domain string) (TransferResult, error) {
	zone, err := d.zoneID(ctx, domain)
	if err != nil {
		return TransferResult{Action: TransferUnchanged}, err
	}
	if zone == "" {
		return TransferResult{Action: TransferNoZone}, nil
	}
	records := cloudflare.Records{Client: d.client(), Zone: zone}
	existing, err := records.Find(ctx, domain)
	if err != nil {
		return TransferResult{Action: TransferUnchanged}, err
	}
	if existing == nil {
		return TransferResult{Action: TransferMissing}, nil
	}
	drifted := recordDiffers(*existing, d.Installation.TunnelID, existing.Comment)
	if existing.Comment == projectComment(toProject) {
		return TransferResult{Action: TransferAlreadyOwned, Drifted: drifted}, nil
	}
	if existing.Comment != projectComment(fromProject) {
		return TransferResult{Action: TransferUnchanged}, nil
	}
	if err := d.client().Patch(ctx, "/zones/"+zone+"/dns_records/"+existing.ID, map[string]string{"comment": projectComment(toProject)}, nil); err != nil {
		return TransferResult{Action: TransferUncertain}, err
	}
	return TransferResult{Action: TransferMoved, Drifted: drifted}, nil
}

func (d DNS) RemoveProjectRecords(ctx context.Context, q *models.Queries, p models.Project) ([]RemovalEvent, error) {
	owners, err := models.HostOwnersExcludingPendingCopies(ctx, q, d.Installation.BaseDomain, p.ID)
	if err != nil {
		return nil, err
	}
	zones, err := d.projectZones(ctx, q, p)
	if err != nil {
		return nil, err
	}
	mine := comment(p)
	target := cloudflare.Target(d.Installation.TunnelID)
	var events []RemovalEvent
	for _, zone := range zones {
		var records []cloudflare.Record
		if err := d.client().Get(ctx, "/zones/"+zone+"/dns_records", url.Values{"comment.exact": {mine}, "per_page": {"5000"}}, &records); err != nil {
			return events, err
		}
		for _, rec := range records {
			if rec.Comment != mine {
				continue
			}
			if rec.Content != target {
				events = append(events, RemovalEvent{Name: rec.Name, Removed: false, Reason: "it points at another server's tunnel"})
				continue
			}
			if owner, ok := owners[strings.ToLower(rec.Name)]; ok {
				reason := "it belongs to project " + owner
				if err := d.client().Patch(ctx, "/zones/"+zone+"/dns_records/"+rec.ID, map[string]string{"comment": projectComment(owner)}, nil); err != nil {
					reason += " (couldn't update comment: " + err.Error() + ")"
				}
				events = append(events, RemovalEvent{Name: rec.Name, Removed: false, Reason: reason})
				continue
			}
			if err := d.client().Delete(ctx, "/zones/"+zone+"/dns_records/"+rec.ID); err != nil {
				return events, err
			}
			events = append(events, RemovalEvent{Name: rec.Name, Removed: true})
		}
	}
	return events, nil
}

func (d DNS) projectZones(ctx context.Context, q *models.Queries, p models.Project) ([]string, error) {
	zones := []string{}
	if d.Installation.CloudflareZoneID != "" {
		zones = append(zones, d.Installation.CloudflareZoneID)
	}
	domains := p.Hostnames(d.Installation.BaseDomain)
	for name := range p.DomainStates.V {
		domains = append(domains, name)
	}
	if q != nil {
		if cp, err := q.CopyOf(ctx, sql.NullInt64{Int64: p.ID, Valid: true}); err == nil && cp.FromProjectID.Valid {
			if from, err := q.ProjectByID(ctx, cp.FromProjectID.Int64); err == nil {
				domains = append(domains, from.Hostnames(d.Installation.BaseDomain)...)
			} else if !errors.Is(err, sql.ErrNoRows) {
				return nil, err
			}
		} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	slices.Sort(domains)
	for _, name := range slices.Compact(domains) {
		if d.underBase(name) {
			continue
		}
		zone, err := d.client().ZoneOf(ctx, name)
		if err != nil {
			return nil, err
		}
		if zone != nil && !slices.Contains(zones, zone.ID) {
			zones = append(zones, zone.ID)
		}
	}
	return zones, nil
}

func (d DNS) PointServiceHost(ctx context.Context, label string) models.DomainState {
	records := cloudflare.Records{Client: d.client(), Zone: d.Installation.CloudflareZoneID}
	name := label + "." + d.Installation.BaseDomain
	existing, err := records.Find(ctx, name)
	switch {
	case err != nil:
	case existing != nil && !existing.IsManaged():
		return models.DomainState{State: "NO-GO", Reason: name + " has a record Houston didn't create; remove it in Cloudflare, then repair again"}
	default:
		err = records.Point(ctx, name, d.Installation.TunnelID, existing, cloudflare.Managed)
	}
	if err != nil {
		var cf *cloudflare.Error
		msg := err.Error()
		if errors.As(err, &cf) {
			msg = cf.Msg
		}
		return models.DomainState{State: "CAN'T CHECK", Reason: "Cloudflare: " + msg}
	}
	return models.DomainState{State: "DNS OK"}
}

func (d DNS) underBase(domain string) bool {
	return d.Installation.BaseDomain != "" && strings.HasSuffix(domain, "."+d.Installation.BaseDomain)
}

type Rule struct {
	Hostname string `json:"hostname,omitempty"`
	Path     string `json:"path,omitempty"`
	Service  string `json:"service"`
}

type Services struct {
	MissionControl string
	Apps           string
}

func Rules(ctx context.Context, q *models.Queries, base string, to Services) ([]Rule, error) {
	projects, err := q.ProjectsInMaintenance(ctx)
	if err != nil {
		return nil, err
	}
	rules := []Rule{
		{Hostname: "admin." + base, Service: to.MissionControl},
		{Hostname: "hooks." + base, Path: "^/[a-z0-9-]+$", Service: to.MissionControl},
		{Hostname: "hooks." + base, Service: "http_status:404"},
	}
	seen := map[string]bool{}
	for _, p := range projects {
		for _, host := range p.Hostnames(base) {
			if !seen[host] {
				seen[host] = true
				rules = append(rules, Rule{Hostname: host, Service: to.MissionControl})
			}
		}
	}
	return append(rules, Rule{Service: to.Apps}), nil
}

var routesMu sync.Mutex

func (d DNS) PushRoutes(ctx context.Context, q *models.Queries, to Services) error {
	routesMu.Lock()
	defer routesMu.Unlock()
	rules, err := Rules(ctx, q, d.Installation.BaseDomain, to)
	if err != nil {
		return err
	}
	path := "/accounts/" + d.Installation.CloudflareAccountID + "/cfd_tunnel/" + d.Installation.TunnelID + "/configurations"
	return d.client().Put(ctx, path, map[string]any{"config": map[string]any{"ingress": rules}}, nil)
}
