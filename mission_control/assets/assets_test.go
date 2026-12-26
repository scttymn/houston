package assets

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestVendorImports(t *testing.T) {
	importFrom := regexp.MustCompile(`import\s*\{([^}]*)\}\s*from\s*"([^"]+)"`)
	exportList := regexp.MustCompile(`export\s*\{([^}]*)\}`)
	scripts, _ := filepath.Glob("js/controllers/*.js")
	scripts = append(scripts, "js/application.js")
	for _, script := range scripts {
		src, err := os.ReadFile(script)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range importFrom.FindAllStringSubmatch(string(src), -1) {
			vendor := filepath.Join("js", "vendor", strings.ReplaceAll(m[2], "/", "--")+".js")
			pkg, err := os.ReadFile(vendor)
			if err != nil {
				continue
			}
			exported := map[string]bool{}
			for _, list := range exportList.FindAllStringSubmatch(string(pkg), -1) {
				for _, e := range strings.Split(list[1], ",") {
					f := strings.Fields(e)
					if len(f) > 0 {
						exported[f[len(f)-1]] = true
					}
				}
			}
			for _, name := range strings.Split(m[1], ",") {
				if f := strings.Fields(name); len(f) > 0 && !exported[f[0]] {
					t.Errorf("%s imports %s from %q, which doesn't export it", script, f[0], m[2])
				}
			}
		}
	}
}

func TestApplicationImportsGantryWSAfterTurbo(t *testing.T) {
	src, err := os.ReadFile("js/application.js")
	if err != nil {
		t.Fatal(err)
	}
	turboLoc := regexp.MustCompile(`(?m)^\s*import\s+"@hotwired/turbo"\s*$`).FindIndex(src)
	if turboLoc == nil {
		t.Fatalf("js/application.js does not import @hotwired/turbo:\n%s", src)
	}
	wsLoc := regexp.MustCompile(`(?m)^\s*import\s+"@gantry/ws"\s*$`).FindIndex(src)
	if wsLoc == nil {
		t.Fatalf("js/application.js does not import @gantry/ws:\n%s", src)
	}
	if wsLoc[0] <= turboLoc[0] {
		t.Errorf("js/application.js must import @gantry/ws after @hotwired/turbo:\n%s", src)
	}
}
