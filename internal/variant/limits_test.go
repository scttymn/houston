package variant

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/scttymn/houston/internal/project"
)

func TestOverridesLeaveOtherLimits(t *testing.T) {
	path := filepath.Join(t.TempDir(), "compose.yml")
	compose := "name: demo\nservices:\n  app:\n    build: .\n    expose: [\"8080\"]\n  db:\n    image: postgres:17\n    deploy:\n      resources: { limits: { memory: 256M } }\nx-houston:\n  health: /up\n"
	if err := os.WriteFile(path, []byte(compose), 0o644); err != nil {
		t.Fatal(err)
	}
	p, err := project.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	for name, got := range map[string][]byte{
		"DevOverride":        DevOverride(p, Route{Alias: "demo.localhost"}),
		"DevOverride, ports": DevOverride(p, Route{KeepPorts: true}),
		"TestOverride":       TestOverride(p),
		"ExecOverride":       ExecOverride(p),
	} {
		if strings.Contains(string(got), "deploy") {
			t.Errorf("%s touches limits it should leave:\n%s", name, got)
		}
	}
}
