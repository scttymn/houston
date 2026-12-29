package projects

import (
	"database/sql"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/scttymn/gantry/text"
	"github.com/scttymn/gantry/web"

	"github.com/scttymn/houston/mission_control/app/models"
	"github.com/scttymn/houston/mission_control/app/services/backup"
	"github.com/scttymn/houston/mission_control/app/services/domains"
	"github.com/scttymn/houston/mission_control/app/services/removal"
	"github.com/scttymn/houston/mission_control/app/shared/layout"
)

var stateLabels = map[string]string{"queued": "QUEUED", "in_flight": "IN FLIGHT", "no_go": "NO-GO", "go": "GO", "standby": "STANDBY", "hold": "HOLD"}

func StateLabel(status string) string { return stateLabels[status] }

func Dasherize(s string) string { return strings.ReplaceAll(s, "_", "-") }

var notWord = regexp.MustCompile(`[^a-z0-9]+`)

func Parameterize(s string) string {
	return strings.Trim(notWord.ReplaceAllString(strings.ToLower(s), "-"), "-")
}

func DurationWords(d time.Duration) string {
	s := int(d.Seconds())
	if s < 60 {
		return fmt.Sprintf("%ds", s)
	}
	return fmt.Sprintf("%dm %02ds", s/60, s%60)
}

func MissionElapsed(d time.Duration) string {
	s := int(d.Seconds())
	return fmt.Sprintf("T+%02d:%02d", s/60, s%60)
}

func ServicesWords(p models.Project) string {
	var parts []string
	for _, s := range p.Accessories() {
		if image := p.ServiceImage(s); image != "" {
			s += " · " + image
		}
		parts = append(parts, s)
	}
	if len(parts) == 0 {
		return "no services"
	}
	return strings.Join(parts, ", ")
}

func RefName(ref string) string {
	return strings.TrimPrefix(strings.TrimPrefix(ref, "refs/heads/"), "refs/tags/")
}

func ShortTime(t time.Time) string { return t.Format("02 Jan 15:04") }

var trailingZeros = regexp.MustCompile(`\.?0+$`)

func CoresWords(cores float64) string {
	format := "%.2f"
	if cores > 0 && cores < 0.01 {
		format = "%.3f"
	}
	n := trailingZeros.ReplaceAllString(fmt.Sprintf(format, cores), "")
	if n == "" {
		n = "0"
	}
	if n == "0" && cores > 0 {
		return "<0.001 cores"
	}
	if n == "1" {
		return "1 core"
	}
	return n + " cores"
}

func SizeWords(bytes int64) string {
	s := text.ByteSize(bytes)
	s = strings.TrimSuffix(strings.TrimSuffix(s, " Bytes"), " Byte")
	if !strings.Contains(s, " ") {
		s += " B"
	}
	return s
}

func PercentWords(percent float64, ok bool) string {
	switch {
	case !ok:
		return "—"
	case percent > 0 && percent < 0.5:
		return "<1%"
	}
	return fmt.Sprintf("%d%%", int(math.Round(percent)))
}

func Ticks(percent float64, ok bool) int {
	if !ok || percent <= 0 {
		return 0
	}
	return max(1, min(10, int(math.Round(percent/10))))
}

const near = 85

func UsageTitle(label, amount, limit string, percent float64, ok, ofHost bool) string {
	switch {
	case limit == "":
		return label + " " + amount + " · no limit set"
	case ofHost:
		return label + " " + amount + " of the host's " + limit + " (" + PercentWords(percent, ok) + ") · no limit set"
	}
	return label + " " + amount + " of " + limit + " (" + PercentWords(percent, ok) + ")"
}

func Ago(t, now time.Time) string { return text.TimeAgo(t, now) }

func ruleShort(p models.Project) string {
	return strings.TrimPrefix(strings.ToLower(p.DeployRuleWords()), "every commit to ")
}

func chipState(state string) string {
	if s := Parameterize(state); s != "" {
		return s
	}
	return "ok"
}

func finished(d *models.Deploy) time.Time {
	if d.FinishedAt.Valid {
		return d.FinishedAt.Time
	}
	return d.CreatedAt
}

func wholeWords(whole float64, words func(float64) string) string {
	if whole <= 0 {
		return ""
	}
	return words(whole)
}

func sizeOf(bytes float64) string { return SizeWords(int64(bytes)) }

func connectionsWords(n int) string { return text.Count(n, "connection") + " to Cloudflare" }

func adminGo(onLAN bool) string {
	if onLAN {
		return "Reaches this Mission Control through Cloudflare"
	}
	return "You're using it now"
}

func upcaseFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func backupWords(b models.BackupRun) string {
	if b.Bytes.Valid {
		return b.Kind + " · " + SizeWords(b.Bytes.Int64)
	}
	return b.Kind
}

const manualAutoConfigReason = "Cloudflare auto-config is off; manage DNS yourself"

func entryReason(entry domains.Entry) string {
	if entry.Reason == nil {
		return ""
	}
	return *entry.Reason
}

func rowHostState(p models.Project, host string) models.DomainState {
	if st := p.DomainStates.V[host]; st.State == models.DomainStateNotLive {
		return st
	}
	if !p.CloudflareAutoConfig {
		return models.DomainState{State: "MANUAL", Reason: manualAutoConfigReason}
	}
	return p.DomainStates.V[host]
}

func domainRemoveTitle(last bool) string {
	if last {
		return "Add another domain or turn default subdomain on before removing the last domain"
	}
	return ""
}

func orUnknown(s string) string { return orWords(s, "unknown") }

func orWords(s, words string) string {
	if s == "" {
		return words
	}
	return s
}

func sections(s Show) [][2]string {
	var out [][2]string
	if s.P.RepoUrl != "" {
		out = append(out, [2]string{"Connect pushes", "webhook"})
	}
	out = append(out, [2]string{"Deploy history", "history"}, [2]string{"Domains", "domains"})
	if !s.P.MaintenanceSince.Valid {
		out = append(out, [2]string{"Maintenance page", "maintenance"})
	}
	out = append(out, [2]string{"Secrets", "secrets"}, [2]string{"Snapshots", "snapshots"})
	if len(s.P.Volumes.V) > 0 {
		out = append(out, [2]string{"Volumes", "volumes"})
	}
	return append(out, [2]string{"Danger zone", "danger"})
}

func maintenanceWords(p models.Project, page layout.Page) string {
	since := p.MaintenanceSince.Time
	words := p.Name + " shows a maintenance page since " + ShortTime(since.In(zoneOf(page))) + " (" + p.MaintenanceBy + ")"
	if p.MaintenanceMessage != "" {
		words += ": “" + p.MaintenanceMessage + "”"
	}
	return words + ". It stays up until you turn it off."
}

func deletionStep(d *models.ProjectDeletion) string {
	words := removal.StepWords[d.Step]
	if words == "" {
		return ""
	}
	return " (" + strings.ToLower(words[:1]) + words[1:] + ")"
}

func servesWords(c *models.ProjectCopy) string {
	if len(c.HandedOver.V) == 0 {
		return ""
	}
	return ", which serves " + web.Sentence(c.HandedOver.V) + " now"
}

func runningWords(d *models.Deploy) string {
	if d == nil {
		return "what it served"
	}
	return d.ShortSha()
}

func lastLines(s string, n int) string {
	lines := strings.SplitAfter(s, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return strings.Join(lines[max(0, len(lines)-n):], "")
}

func countWords(n int, word string) string { return text.Count(n, word) }

func historyWhat(d models.Deploy) string {
	what := RefName(d.Ref)
	if d.Restore() {
		what = "Restore"
	}
	if d.Fresh {
		what += " · Rebuild"
	}
	return what
}

func historyNote(d models.Deploy, now time.Time, page layout.Page) string {
	if d.Error != "" {
		return d.Error
	}
	return Ago(d.CreatedAt, now) + " ago · " + ShortTime(d.CreatedAt.In(zoneOf(page)))
}

func historyTime(d models.Deploy, now time.Time) string {
	switch d.Status {
	case "queued":
		return "—"
	case "in_flight":
		return MissionElapsed(d.Duration(now))
	}
	return DurationWords(d.Duration(now))
}

func missingWords(missing []string) string {
	verb := "have"
	if len(missing) == 1 {
		verb = "has"
	}
	return "The next deploy will stop until " + web.Sentence(missing) + " " + verb + " a value."
}

func removeWords(v models.Variable) string {
	if v.Required {
		return "Remove " + v.Name + "? The next deploy will stop until it has a value again."
	}
	return "Remove " + v.Name + "? The app gets it blank."
}

func valuePlaceholder(set bool) string {
	if set {
		return "New value"
	}
	return "Paste value"
}

func saveLabel(set bool) string {
	if set {
		return "Replace"
	}
	return "Save value"
}

func choiceLabel(l models.StorageLocation) string {
	kind := strings.ToUpper(l.Kind)
	if l.Kind == "local" {
		kind = "local folder"
	}
	return l.Name + " (" + kind + ", " + models.WhereItIs(l) + ")"
}

func nfsWords(s Show, row VolumeRow) string {
	words := "Live SQLite over a network share risks corruption"
	for _, v := range s.SQLiteVolumes {
		if v == row.Volume.Name {
			return words + ": this volume holds SQLite databases."
		}
	}
	return words + "."
}

var otherSnapshotTabs = []string{backup.ByHand, backup.PreDeploy, "settings"}

func snapshotsSrc(s Show) string {
	src := "/projects/" + s.P.Name + "/snapshots"
	if slices.Contains(otherSnapshotTabs, s.SnapshotsKind) {
		src += "?kind=" + s.SnapshotsKind
	}
	return src
}

func runStatus(run *models.BackupRun) string {
	if run == nil {
		return ""
	}
	return run.Status
}

func runState(run *models.BackupRun, now time.Time) string {
	if run == nil {
		return ""
	}
	if run.Stale(now) {
		return "stale"
	}
	return run.Status
}

func startedAt(run *models.BackupRun) time.Time {
	if run.StartedAt.Valid {
		return run.StartedAt.Time
	}
	return run.CreatedAt
}

func endedAt(run *models.BackupRun) time.Time {
	if run.FinishedAt.Valid {
		return run.FinishedAt.Time
	}
	return run.UpdatedAt
}

func humanSize(bytes sql.NullInt64) string {
	if !bytes.Valid {
		return ""
	}
	return text.ByteSize(bytes.Int64)
}

func zoneOf(page layout.Page) *time.Location {
	if page.Zone != nil {
		return page.Zone
	}
	return time.UTC
}

func snapshotsTab(p models.Project, kind string) string {
	path := "/projects/" + p.Name + "/snapshots"
	if kind != backup.Scheduled {
		path += "?kind=" + kind
	}
	return path
}

func snapshotWhy(s backup.Snapshot) string {
	switch s.Reason {
	case "manual":
		return "created by hand"
	case "schedule":
		return "daily"
	case "restore":
		return "before a restore"
	case "delete":
		return "before it was deleted"
	}
	if s.Deploy != nil {
		return "before deploy #" + strconv.FormatInt(*s.Deploy, 10)
	}
	return s.Reason
}

func snapshotSize(s backup.Snapshot) string {
	if s.Bytes == nil {
		return "—"
	}
	return text.ByteSize(*s.Bytes)
}

func downloadTitle(s backup.Snapshot) string {
	title := "Download everything in this snapshot"
	if s.Bytes != nil {
		title += ", about " + text.ByteSize(*s.Bytes)
	}
	return title
}

func defaultName(l *models.StorageLocation) string {
	if l == nil {
		return "none yet"
	}
	return l.Name
}

func notBackedUp(p models.Project) []string {
	var out []string
	for _, s := range p.Accessories() {
		held := false
		for _, d := range p.Databases.V {
			held = held || d.Service == s
		}
		if !held {
			out = append(out, s)
		}
	}
	return out
}

func runningWordsOr(d *models.Deploy, none string) string {
	if d == nil {
		return none
	}
	return d.ShortSha()
}

func inWhere(locations []string, format string) string {
	if len(locations) == 0 {
		return ""
	}
	return fmt.Sprintf(format, web.Sentence(locations))
}

func repoWhere(p models.Project) string {
	if p.RepoUrl == "" {
		return ""
	}
	return " (" + p.RepoUrl + ")"
}

func backupsToo(d models.ProjectDeletion) string {
	if d.DeleteBackups {
		return " · backups deleted too"
	}
	return ""
}

func otherBackups(d models.ProjectDeletion) string {
	if d.DeleteBackups {
		return ""
	}
	return ", with its other backups"
}

var deletionStateWords = map[string]string{"done": "DONE", "current": "RUNNING", "failed": "FAILED", "pending": ""}

func deletionSteps(d models.ProjectDeletion) [][2]string {
	at := -1
	for i, s := range removal.Steps {
		if s == d.Step {
			at = i
		}
	}
	out := make([][2]string, len(removal.Steps))
	for i, s := range removal.Steps {
		state := "pending"
		switch {
		case d.Status == "go":
			state = "done"
		case at < 0 || i > at:
		case i < at:
			state = "done"
		case d.Status == "running":
			state = "current"
		case d.Status == "no_go":
			state = "failed"
		}
		out[i] = [2]string{removal.StepWords[s], state}
	}
	return out
}
