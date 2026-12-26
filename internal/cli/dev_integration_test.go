//go:build integration

package cli

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestDevIntegration_BuildsServesAndStops(t *testing.T) {
	dir, composeFile, name := fixtureProject(t, "")
	must(t, os.WriteFile(filepath.Join(dir, ".env"), []byte("APP_SECRET=dev-secret\n"), 0o644))
	bin := buildHouston(t)

	compose := func(args ...string) (string, error) {
		base := []string{"compose", "-p", name, "--project-directory", dir, "-f", composeFile, "-f", filepath.Join(dir, ".houston", "compose.dev.yml")}
		out, err := exec.Command("docker", append(base, args...)...).Output()
		return strings.TrimSpace(string(out)), err
	}

	var output bytes.Buffer
	cmd := exec.Command(bin, "-f", composeFile, "dev")
	cmd.Stdout, cmd.Stderr = &output, &output
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	must(t, cmd.Start())
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	deadline := time.Now().Add(3 * time.Minute)
	for {
		if out, err := compose("exec", "-T", "app", "cat", "/stage"); err == nil {
			if out != "dev" {
				t.Fatalf("app runs the %q stage, want dev", out)
			}
			break
		}
		select {
		case err := <-exited:
			t.Fatalf("houston dev exited early (%v):\n%s", err, output.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("app never came up:\n%s", output.String())
		}
		time.Sleep(time.Second)
	}

	must(t, os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("live"), 0o644))
	if out, err := compose("exec", "-T", "app", "cat", "/app/hello.txt"); err != nil || out != "live" {
		t.Errorf("bind mount isn't live: %q %v", out, err)
	}
	var db string
	var err error
	for i := 0; i < 20; i++ {
		if db, err = compose("exec", "-T", "app", "sh", "-c", "wget -qO- $DB_URL"); err == nil && db == "db-ok" {
			break
		}
		time.Sleep(time.Second)
	}
	if db != "db-ok" {
		t.Errorf("${DB_HOST:-db} didn't reach the db service: %q %v", db, err)
	}

	must(t, syscall.Kill(-cmd.Process.Pid, syscall.SIGINT))
	select {
	case <-exited:
		if err := syscall.Kill(-cmd.Process.Pid, 0); err != syscall.ESRCH {
			syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			t.Errorf("houston returned while docker compose was still running (kill -0: %v)", err)
		}
	case <-time.After(30 * time.Second):
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		t.Fatalf("houston dev didn't exit within 30s of Ctrl-C:\n%s", output.String())
	}
	if out, _ := compose("ps", "-q"); out != "" {
		t.Errorf("containers still running after Ctrl-C: %s", out)
	}
}
