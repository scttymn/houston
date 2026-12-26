package config

import "os"

type Config struct {
	Env                         string
	Addr                        string
	DataDir                     string
	DatabaseURL                 string
	SecretKey                   string
	SecretKeyBase               string
	RunnerToken                 string
	MissionControlURL, AppsURL  string
	KnownHosts                  string
	KamalHome                   string
	RegistryURL, ComposeProject string
	Repo                        string
	RunnerImage, Runners        string
	ToolsImage                  string
	TunnelHost, TunnelTokenPath string
	EncryptionKeys              string
	JobsInServer                bool
}

func (c Config) Development() bool { return c.Env == "development" }

func Load(getenv func(string) string) Config {
	or := func(name, fallback string) string {
		if v := getenv(name); v != "" {
			return v
		}
		return fallback
	}
	c := Config{
		Env:               or("GANTRY_ENV", "production"),
		Addr:              or("ADDR", ":8080"),
		DataDir:           or("DATA_DIR", "/data"),
		SecretKey:         or("SECRET_KEY", getenv("SECRET_KEY_BASE")),
		SecretKeyBase:     getenv("SECRET_KEY_BASE"),
		RunnerToken:       getenv("HOUSTON_RUNNER_TOKEN"),
		TunnelHost:        or("HOUSTON_TUNNEL_HOST", "cloudflared"),
		TunnelTokenPath:   getenv("HOUSTON_TUNNEL_TOKEN_PATH"),
		ToolsImage:        or("HOUSTON_TOOLS_IMAGE", "houston/mission-control:local"),
		MissionControlURL: or("HOUSTON_MISSION_CONTROL_URL", "http://mission-control:80"),
		AppsURL:           or("HOUSTON_APPS_URL", "http://kamal-proxy:80"),
		JobsInServer:      getenv("JOBS_IN_SERVER") != "false",
	}
	c.DatabaseURL = or("DATABASE_URL", "sqlite://"+c.DataDir+"/mission-control.sqlite3")
	c.KnownHosts = or("HOUSTON_KNOWN_HOSTS", c.DataDir+"/known_hosts")
	c.Repo = or("HOUSTON_REPO", "scttymn/houston")
	c.KamalHome = getenv("HOUSTON_KAMAL_HOME")
	c.RegistryURL = or("HOUSTON_REGISTRY_URL", "http://registry:5000")
	c.ComposeProject = or("HOUSTON_COMPOSE_PROJECT", "houston")
	c.RunnerImage, c.Runners = getenv("HOUSTON_RUNNER_IMAGE"), getenv("HOUSTON_RUNNERS")
	c.EncryptionKeys = getenv("ENCRYPTION_KEYS")
	if c.EncryptionKeys == "" && c.Env != "production" {
		c.EncryptionKeys = devEncryptionKey
	}
	return c
}

const devEncryptionKey = "ZGV2LW9ubHkta2V5LW5vdC1mb3ItcHJvZHVjdGlvbiE="

func FromEnv() Config { return Load(os.Getenv) }
