package cli

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/scttymn/houston/internal/docker"
	"github.com/scttymn/houston/internal/project"
	"github.com/scttymn/houston/internal/variant"
)

func runTest(file string, noCache bool, stdout, stderr io.Writer, d docker.Runner) int {
	abs, err := filepath.Abs(file)
	if err != nil {
		fmt.Fprintf(stderr, "houston: %v\n", err)
		return exitUsage
	}
	p, ok := loadProject(file, stderr)
	if !ok {
		return exitUsage
	}
	if p.Houston.Commands.Test == "" {
		fmt.Fprintln(stdout, "houston: no x-houston.commands.test; nothing to run")
		return 0
	}
	dir := filepath.Dir(abs)
	if _, _, err := p.BuildPaths(dir); err != nil {
		fmt.Fprintf(stderr, "houston test: %v\n", err)
		return exitUsage
	}
	if !preflight(d, stderr) {
		return exitFailure
	}
	override, err := writeGenerated(dir, "compose.test.yml", variant.TestOverride(p))
	if err != nil {
		fmt.Fprintf(stderr, "houston: can't write .houston/compose.test.yml: %v\n", err)
		return exitFailure
	}

	name := p.Name + "-test-" + randomHex(4)
	env := testEnv(os.Environ(), p.Variables)
	base := []string{"compose", "-p", name, "--project-directory", dir, "--env-file", "/dev/null", "-f", abs, "-f", override}

	var code int
	var runErr error
	if noCache {
		code, runErr = d.Run(dir, env, slices.Concat(base, []string{"build", "--no-cache", p.AppService})...)
		if runErr == nil && code != 0 {
			fmt.Fprintf(stderr, "houston test: the test image didn't build (exit %d)\n", code)
		}
	}
	if runErr == nil && code == 0 {
		code, runErr = d.Run(dir, env, slices.Concat(base, []string{"run", "--rm", "--build", p.AppService, "sh", "-c", p.Houston.Commands.Test})...)
	}
	if downCode, downErr := d.Run(dir, env, slices.Concat(base, []string{"down", "-v", "--rmi", "local", "--remove-orphans"})...); downErr != nil || downCode != 0 {
		fmt.Fprintf(stderr, "warning: couldn't remove the test project; clean up with: docker compose -p %s down -v\n", name)
	}
	if runErr != nil {
		fmt.Fprintf(stderr, "houston: %v\n", runErr)
		return exitFailure
	}
	return code
}

var dockersOwn = map[string]bool{
	"HOME": true, "PATH": true, "TMPDIR": true, "DOCKER_HOST": true, "DOCKER_CONTEXT": true,
	"DOCKER_CONFIG": true, "DOCKER_CERT_PATH": true, "DOCKER_TLS_VERIFY": true,
}

func testEnv(environ []string, vars []project.Variable) []string {
	var env []string
	for _, kv := range environ {
		if name, _, _ := strings.Cut(kv, "="); dockersOwn[name] {
			env = append(env, kv)
		}
	}
	for _, v := range vars {
		if v.Required && v.Kind == project.Secret && !dockersOwn[v.Name] {
			env = append(env, v.Name+"="+randomHex(16))
		}
	}
	return env
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}
