package cli

import (
	"fmt"
	"io"
	"strings"

	"github.com/scttymn/houston/internal/docker"
	"github.com/scttymn/houston/internal/project"
)

func runConsole(file string, stderr io.Writer, d docker.Runner) int {
	p, ok := loadProject(file, stderr)
	if !ok {
		return exitUsage
	}
	console := p.Houston.Commands.Console
	if console == nil {
		fmt.Fprintf(stderr, "houston: no x-houston.commands.console in %s\n", file)
		return exitUsage
	}
	if !preflight(d, stderr) {
		return exitFailure
	}
	id, ok := appContainer(d, p, false, stderr)
	if !ok {
		return exitFailure
	}
	if id == "" {
		fmt.Fprintf(stderr, "houston: %s isn't running; start it with `houston dev`\n", p.Name)
		return exitFailure
	}
	args := []string{"exec", "-i"}
	if stdinIsTerminal() {
		args = append(args, "-t")
	}
	return runDocker(d, stderr, append(args, id, "sh", "-c", console.Dev)...)
}

func runLogs(file string, follow bool, stderr io.Writer, d docker.Runner) int {
	p, ok := loadProject(file, stderr)
	if !ok {
		return exitUsage
	}
	if !preflight(d, stderr) {
		return exitFailure
	}
	id, ok := appContainer(d, p, true, stderr)
	if !ok {
		return exitFailure
	}
	if id == "" {
		fmt.Fprintf(stderr, "houston: no app container for %s; start it with `houston dev`\n", p.Name)
		return exitFailure
	}
	args := []string{"logs"}
	if follow {
		args = append(args, "--follow")
	}
	return runDocker(d, stderr, append(args, id)...)
}

func appContainer(d docker.Runner, p *project.Project, all bool, stderr io.Writer) (string, bool) {
	return serviceContainer(d, p.Name, p.AppService, all, stderr)
}

func serviceContainer(d docker.Runner, project, service string, all bool, stderr io.Writer) (string, bool) {
	args := []string{"ps"}
	if all {
		args = append(args, "-a")
	}
	args = append(args, "-q",
		"--filter", "label=com.docker.compose.project="+project,
		"--filter", "label=com.docker.compose.service="+service,
		"--filter", "label=com.docker.compose.oneoff=False")
	out, err := d.Output(args...)
	if err != nil {
		fmt.Fprintf(stderr, "houston: docker ps failed: %v\n", err)
		return "", false
	}
	ids := strings.Fields(string(out))
	if len(ids) == 0 {
		return "", true
	}
	return ids[0], true
}

func runDocker(d docker.Runner, stderr io.Writer, args ...string) int {
	code, err := d.Run("", nil, args...)
	if err != nil {
		fmt.Fprintf(stderr, "houston: %v\n", err)
		return exitFailure
	}
	return code
}
