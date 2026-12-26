package layout

import (
	"net/http"
	"strconv"
	"time"

	"github.com/a-h/templ"
	"github.com/scttymn/gantry/web"
)

type Page struct {
	Title    string
	NoHeader bool
	Setup    int
	Host     string
	Chrome   Chrome
	Toast    *Toast
	Head     templ.Component
	Zone     *time.Location
}

func (p Page) title() string {
	if p.Title == "" {
		return "Mission Control"
	}
	return p.Title
}

type Chrome struct {
	SignedIn bool
	Settings bool
	Status   *Status
	Version  string
}

type Status struct {
	Tunnel, Registry  bool
	Runners, Expected int
	Clock             string
}

func (s Status) runners() string { return strconv.Itoa(s.Runners) + "/" + strconv.Itoa(s.Expected) }

type Toast struct {
	NoGo bool
	Text string
}

var ChromeKey = web.NewKey[Chrome]("chrome")

func For(r *http.Request, title string) Page {
	c, _ := web.Get(r, ChromeKey)
	return Page{Title: title, Chrome: c, Zone: web.Zone(r)}
}

func SetupStep(r *http.Request, title string, step int) Page {
	return Page{Title: title, Setup: step, Host: web.RequestHost(r), Zone: web.Zone(r)}
}
