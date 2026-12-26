package dockercmd

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var sh = CLI{Bin: "sh"}

func TestRun(t *testing.T) {
	ctx := context.Background()
	r := sh.Run(ctx, []string{"-c", `echo out; echo err >&2; exit 3`}, Opts{})
	if r.OK || r.Code != 3 || r.Output != "out\nerr\n" {
		t.Errorf("= %+v", r)
	}
	r = sh.Run(ctx, []string{"-c", `cat; printf " $SECRET"`}, Opts{Stdin: []byte("in"), Env: map[string]string{"SECRET": "s3cret"}})
	if !r.OK || r.Code != 0 || r.Output != "in s3cret" {
		t.Errorf("= %+v", r)
	}
	if r := (CLI{Bin: "no-such-binary"}).Run(ctx, nil, Opts{}); r.OK || r.Output == "" {
		t.Errorf("no binary: %+v", r)
	}
}

func TestRunTimesOut(t *testing.T) {
	began := time.Now()
	r := sh.Run(context.Background(), []string{"-c", `sleep 30 & sleep 30; echo late`}, Opts{Timeout: 200 * time.Millisecond})
	if r.OK || r.Code != 124 || time.Since(began) > 10*time.Second {
		t.Errorf("= %+v after %v", r, time.Since(began))
	}
}

func TestPipe(t *testing.T) {
	ctx := context.Background()
	file := filepath.Join(t.TempDir(), "piped")
	r := sh.Pipe(ctx, []string{"-c", `printf "data"; echo "from's note" >&2`}, []string{"-c", `cat > ` + file + `; echo "to's note" >&2`}, Opts{})
	got, _ := os.ReadFile(file)
	if !r.OK || string(got) != "data" || !strings.Contains(r.Output, "from's note") || !strings.Contains(r.Output, "to's note") {
		t.Errorf("= %+v, file %q", r, got)
	}
	if r := sh.Pipe(ctx, []string{"-c", `printf x; exit 2`}, []string{"-c", `cat >/dev/null`}, Opts{}); r.OK || r.Code != 2 {
		t.Errorf("from failing: %+v", r)
	}
	if r := sh.Pipe(ctx, []string{"-c", `printf x`}, []string{"-c", `cat >/dev/null; exit 5`}, Opts{}); r.OK || r.Code != 5 {
		t.Errorf("to failing: %+v", r)
	}
	if r := sh.Pipe(ctx, []string{"-c", `sleep 30`}, []string{"-c", `cat`}, Opts{Timeout: 200 * time.Millisecond}); r.Code != 124 {
		t.Errorf("timed out: %+v", r)
	}
}

func TestDownload(t *testing.T) {
	ctx := context.Background()
	d, r := sh.Download(ctx, []string{"-c", `printf "PK"; echo "a note" >&2; printf "rest"`}, Opts{})
	if d == nil {
		t.Fatalf("= %+v", r)
	}
	rest, _ := io.ReadAll(d.Rest)
	if got := string(d.First) + string(rest); got != "PKrest" || d.Wait() != nil {
		t.Errorf("got %q", got)
	}

	d, r = sh.Download(ctx, []string{"-c", `echo "no such snapshot" >&2; exit 1`}, Opts{})
	if d != nil || r.OK || r.Code != 1 || r.Output != "no such snapshot\n" {
		t.Errorf("failed first: %+v", r)
	}

	d, _ = sh.Download(ctx, []string{"-c", `printf "PK"; sleep 30`}, Opts{})
	began := time.Now()
	d.Close()
	if time.Since(began) > 10*time.Second {
		t.Errorf("Close took %v", time.Since(began))
	}

	d, _ = sh.Download(ctx, []string{"-c", `printf "PK"; echo "broke" >&2; exit 2`}, Opts{})
	io.ReadAll(d.Rest)
	if err := d.Wait(); err == nil || !strings.Contains(err.Error(), "broke") {
		t.Errorf("broken: %v", err)
	}
}

func TestDownloadSlowReader(t *testing.T) {
	const lines = 12000
	var want strings.Builder
	want.Grow(lines * 32)
	for i := range lines {
		fmt.Fprintf(&want, "%031d\n", i)
	}
	script := fmt.Sprintf(`awk 'BEGIN { for (i = 0; i < %d; i++) printf "%%031d\n", i }'`, lines)
	d, r := sh.Download(context.Background(), []string{"-c", script}, Opts{})
	if d == nil || !r.OK {
		t.Fatalf("Download = %+v", r)
	}
	defer d.Close()
	var got bytes.Buffer
	got.Write(d.First)
	buf := make([]byte, 8<<10)
	for {
		time.Sleep(3 * time.Millisecond)
		n, err := d.Rest.Read(buf)
		got.Write(buf[:n])
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("read after %d bytes: %v", got.Len(), err)
		}
	}
	if err := d.Wait(); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if got.String() != want.String() {
		t.Fatalf("got %d bytes, want %d bytes", got.Len(), want.Len())
	}
}

func TestStreamApart(t *testing.T) {
	var out, errOut strings.Builder
	r := sh.StreamApart(context.Background(), []string{"-c", `echo out; echo err >&2; exit 3`}, Opts{}, &out, &errOut)
	if r.OK || r.Code != 3 || r.Output != "" || out.String() != "out\n" || errOut.String() != "err\n" {
		t.Errorf("= %+v, stdout %q, stderr %q", r, out.String(), errOut.String())
	}
	r = sh.StreamApart(context.Background(), []string{"-c", `sleep 30`}, Opts{Timeout: 100 * time.Millisecond}, &out, &errOut)
	if r.Code != TimedOut {
		t.Errorf("= %+v, want the timeout's code", r)
	}
}

func TestStream(t *testing.T) {
	var out strings.Builder
	r := sh.Stream(context.Background(), []string{"-c", `echo out; echo err >&2; exit 3`}, Opts{}, &out)
	if r.OK || r.Code != 3 || r.Output != "" || out.String() != "out\nerr\n" {
		t.Errorf("= %+v, %q", r, out.String())
	}
	ctx, cancel := context.WithCancel(context.Background())
	pr, pw := io.Pipe()
	done := make(chan Result)
	go func() { done <- sh.Stream(ctx, []string{"-c", `echo first; sleep 30 & sleep 30`}, Opts{}, pw) }()
	line := make([]byte, 6)
	if _, err := io.ReadFull(pr, line); err != nil || string(line) != "first\n" {
		t.Fatalf("= %q %v", line, err)
	}
	began := time.Now()
	cancel()
	go io.Copy(io.Discard, pr)
	select {
	case r := <-done:
		if r.OK {
			t.Errorf("= %+v", r)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("didn't stop")
	}
	if time.Since(began) > 7*time.Second {
		t.Errorf("stopped after %v", time.Since(began))
	}
}
