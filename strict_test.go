package houston_test

import (
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"

	"github.com/scttymn/gantry/devcheck"
)

func TestHoustonPassesStrict(t *testing.T) {
	t.Run("mission_control", func(t *testing.T) {
		warnings, err := devcheck.Scan("mission_control")
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range warnings {
			t.Errorf("mission_control/%s:%d %s (%s): %s", w.File, w.Line, w.Rule, w.Severity, w.Message)
		}
	})

	t.Run("comments", func(t *testing.T) {
		comments, ok := commentsRule()
		if !ok {
			t.Fatal("devcheck.DefaultRules has no comments rule")
		}
		check := comments.Check
		comments.Check = func(s *devcheck.Source, report func(int, string)) error {
			if strings.HasPrefix(s.Path, "mission_control/") {
				return nil
			}
			return check(s, report)
		}
		warnings, err := devcheck.ScanWithRules(".", []devcheck.Rule{comments})
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range warnings {
			t.Errorf("%s:%d %s: %s", w.File, w.Line, w.Rule, w.Message)
		}
	})

	t.Run("extensionless", func(t *testing.T) {
		checked := 0
		err := filepath.WalkDir(".", func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				switch d.Name() {
				case ".git", ".gantry", ".houston", ".cache", "node_modules", "vendor", "built", "testdata", "dist":
					return filepath.SkipDir
				}
				return nil
			}
			if !d.Type().IsRegular() {
				return nil
			}
			rel := filepath.ToSlash(p)
			dir, base := path.Dir(rel), path.Base(rel)
			isDockerfile := strings.HasSuffix(base, "Dockerfile")
			isBin := dir == "bin" || dir == "mission_control/bin"
			if !isDockerfile && !isBin {
				return nil
			}
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			checked++
			reportHashComments(t, rel, string(data), isDockerfile)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if checked == 0 {
			t.Fatal("no extensionless bin or Dockerfile targets found")
		}
	})
}

func TestOnlyBuildCLIBuildsTheCLI(t *testing.T) {
	for _, dir := range []string{"bin", "install", ".github", "mission_control/bin"} {
		err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || p == "bin/build-cli" {
				return err
			}
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			if strings.Contains(string(data), "./cmd/houston") {
				t.Errorf("%s builds the CLI itself; call bin/build-cli, which builds it without cgo for any OS", p)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func reportHashComments(t *testing.T, file, text string, isDockerfile bool) {
	t.Helper()
	for i, line := range strings.Split(text, "\n") {
		lineNum := i + 1
		trimmed := strings.TrimSpace(line)
		if !isDockerfile && lineNum == 1 && strings.HasPrefix(line, "#!") {
			continue
		}
		if isDockerfile && isDockerfileSyntaxDirective(trimmed) {
			continue
		}
		if strings.HasPrefix(trimmed, "#") {
			t.Errorf("%s:%d comments: comment not allowed", file, lineNum)
			continue
		}
		if !isDockerfile && hasInlineHashComment(line) {
			t.Errorf("%s:%d comments: comment not allowed", file, lineNum)
		}
	}
}

func isDockerfileSyntaxDirective(trimmed string) bool {
	rest, ok := strings.CutPrefix(trimmed, "#")
	if !ok {
		return false
	}
	return strings.HasPrefix(strings.TrimLeft(rest, " \t"), "syntax=")
}

func hasInlineHashComment(line string) bool {
	for i := 1; i < len(line); i++ {
		if line[i] == '#' && (line[i-1] == ' ' || line[i-1] == '\t') {
			return true
		}
	}
	return false
}

func commentsRule() (devcheck.Rule, bool) {
	for _, r := range devcheck.DefaultRules() {
		if r.ID == "comments" {
			return r, true
		}
	}
	return devcheck.Rule{}, false
}
