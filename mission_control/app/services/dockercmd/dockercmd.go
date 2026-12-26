package dockercmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
)

type Result struct {
	OK     bool
	Output string
	Code   int
}

type Opts struct {
	Env     map[string]string
	Stdin   []byte
	Timeout time.Duration
}

type Runner interface {
	Run(ctx context.Context, args []string, o Opts) Result
	Pipe(ctx context.Context, from, to []string, o Opts) Result
}

type CLI struct{ Bin string }

var Docker = CLI{Bin: "docker"}

const TimedOut = 124

func (c CLI) command(ctx context.Context, args []string, o Opts) *exec.Cmd {
	cmd := exec.CommandContext(ctx, c.Bin, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
	cmd.WaitDelay = 5 * time.Second
	if len(o.Env) > 0 {
		cmd.Env = cmd.Environ()
		for k, v := range o.Env {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}
	if o.Stdin != nil {
		cmd.Stdin = bytes.NewReader(o.Stdin)
	}
	return cmd
}

func deadline(ctx context.Context, o Opts) (context.Context, context.CancelFunc) {
	if o.Timeout > 0 {
		return context.WithTimeout(ctx, o.Timeout)
	}
	return context.WithCancel(ctx)
}

func (c CLI) Run(ctx context.Context, args []string, o Opts) Result {
	ctx, cancel := deadline(ctx, o)
	defer cancel()
	var out syncBuffer
	cmd := c.command(ctx, args, o)
	cmd.Stdout, cmd.Stderr = &out, &out
	return result(ctx, cmd.Run(), out.String())
}

func (c CLI) Pipe(ctx context.Context, from, to []string, o Opts) Result {
	ctx, cancel := deadline(ctx, o)
	defer cancel()
	var out syncBuffer
	first, second := c.command(ctx, from, o), c.command(ctx, to, o)
	reader, writer := io.Pipe()
	first.Stdout, first.Stderr = writer, &out
	second.Stdin, second.Stdout, second.Stderr = reader, &out, &out
	if err := first.Start(); err != nil {
		return Result{Output: err.Error(), Code: -1}
	}
	if err := second.Start(); err != nil {
		first.Process.Kill()
		first.Wait()
		return Result{Output: err.Error(), Code: -1}
	}
	firstErr := first.Wait()
	writer.Close()
	secondErr := second.Wait()
	reader.Close()
	if r := result(ctx, firstErr, out.String()); !r.OK {
		return r
	}
	return result(ctx, secondErr, out.String())
}

func result(ctx context.Context, err error, output string) Result {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return Result{Output: output, Code: TimedOut}
	}
	if err == nil {
		return Result{OK: true, Output: output}
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return Result{Output: output, Code: exit.ExitCode()}
	}
	return Result{Output: output + err.Error(), Code: -1}
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type Download struct {
	First    []byte
	Rest     io.Reader
	cmd      *exec.Cmd
	stdout   io.ReadCloser
	stderr   *syncBuffer
	cancel   context.CancelFunc
	waitOnce sync.Once
	waitErr  error
}

func (d *Download) wait() error {
	d.waitOnce.Do(func() {
		if d.cmd != nil {
			d.waitErr = d.cmd.Wait()
		}
	})
	return d.waitErr
}

func (d *Download) Wait() error {
	err := d.wait()
	d.cancel()
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(lastLines(d.stderr.String(), 5)))
	}
	return nil
}

func (d *Download) Close() {
	d.cancel()
	if d.stdout != nil {
		d.stdout.Close()
	}
	d.wait()
}

type Downloader interface {
	Runner
	Stream(ctx context.Context, args []string, o Opts, w io.Writer) Result
	StreamApart(ctx context.Context, args []string, o Opts, stdout, stderr io.Writer) Result
	Download(ctx context.Context, args []string, o Opts) (*Download, Result)
}

func (c CLI) Stream(ctx context.Context, args []string, o Opts, w io.Writer) Result {
	ctx, cancel := deadline(ctx, o)
	defer cancel()
	cmd := c.command(ctx, args, o)
	out := &lockedWriter{w: w}
	cmd.Stdout, cmd.Stderr = out, out
	return result(ctx, cmd.Run(), "")
}

func (c CLI) StreamApart(ctx context.Context, args []string, o Opts, stdout, stderr io.Writer) Result {
	ctx, cancel := deadline(ctx, o)
	defer cancel()
	cmd := c.command(ctx, args, o)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	return result(ctx, cmd.Run(), "")
}

type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func (c CLI) Download(ctx context.Context, args []string, o Opts) (*Download, Result) {
	ctx, cancel := deadline(context.WithoutCancel(ctx), o)
	cmd := c.command(ctx, args, o)
	var stderr syncBuffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		cancel()
		return nil, Result{Output: err.Error(), Code: -1}
	}
	first := make([]byte, 64<<10)
	n, readErr := io.ReadAtLeast(stdout, first, 1)
	if readErr != nil {
		err := cmd.Wait()
		cancel()
		r := result(ctx, err, stderr.String())
		if r.OK {
			r = Result{Output: stderr.String(), Code: 0}
		}
		return nil, r
	}
	return &Download{First: first[:n], Rest: stdout, cmd: cmd, stdout: stdout, stderr: &stderr, cancel: cancel}, Result{OK: true}
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	return strings.Join(lines[max(0, len(lines)-n):], "\n")
}

func NewDownload(first []byte, rest io.Reader, fail error) *Download {
	return &Download{First: first, Rest: rest, stderr: &syncBuffer{}, cancel: func() {}, waitErr: fail}
}
