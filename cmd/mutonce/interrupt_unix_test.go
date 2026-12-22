//go:build unix

package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// An interrupted run must not leave its work directory behind, nor a test
// process: that one runs in a process group of its own, so the terminal's
// Ctrl-C does not reach it.
func TestInterrupt(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "mutonce")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	mod := filepath.Join(dir, "mod")
	write(t, filepath.Join(mod, "go.mod"), "module hang\n\ngo 1.21\n")
	write(t, filepath.Join(mod, "a.go"), "package hang\n\nfunc Positive(n int) bool { return n > 0 }\n")
	write(t, filepath.Join(mod, "a_test.go"), `package hang

import (
	"os"
	"strconv"
	"testing"
	"time"
)

func TestHang(t *testing.T) {
	Positive(1)
	f := os.Getenv("HANG_PID")
	if err := os.WriteFile(f+".tmp", []byte(strconv.Itoa(os.Getpid())), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(f+".tmp", f); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Minute)
}
`)

	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		t.Run("test "+sig.String(), func(t *testing.T) {
			pidFile := filepath.Join(t.TempDir(), "pid")
			interrupt(t, bin, mod, pidFile, sig, "HANG_PID="+pidFile)
			data, err := os.ReadFile(pidFile)
			if err != nil {
				t.Fatal(err)
			}
			pid, err := strconv.Atoi(string(data))
			if err != nil {
				t.Fatal(err)
			}
			if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
				t.Errorf("the test process %d is still there (%v)", pid, err)
				_ = syscall.Kill(-pid, syscall.SIGKILL)
			}
		})
	}

	// A go command in PATH that builds test binaries with a compiler that
	// takes its time.
	t.Run("build", func(t *testing.T) {
		real, err := exec.LookPath("go")
		if err != nil {
			t.Fatal(err)
		}
		tools := t.TempDir()
		started := filepath.Join(tools, "started")
		slow := filepath.Join(tools, "slow")
		write(t, slow, "#!/bin/sh\n: > '"+started+"'\nsleep 2\nexec \"$@\"\n")
		write(t, filepath.Join(tools, "go"), "#!/bin/sh\n"+
			"[ \"$1 $2\" = 'test -c' ] && export GOFLAGS='-toolexec="+slow+"'\nexec '"+real+"' \"$@\"\n")
		interrupt(t, bin, mod, started, syscall.SIGTERM, "PATH="+tools+string(os.PathListSeparator)+os.Getenv("PATH"))
	})
}

// interrupt runs mutonce on mod, sends it sig once the file ready exists and
// checks that it ends with an error and an empty temporary directory.
func interrupt(t *testing.T, bin, mod, ready string, sig syscall.Signal, env ...string) {
	t.Helper()
	tmp := t.TempDir()
	cmd := exec.Command(bin, "-C", mod, "-j", "1")
	cmd.Env = append(append(os.Environ(), "TMPDIR="+tmp), env...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// A hang ends here instead of blocking the test.
	watchdog := time.AfterFunc(time.Minute, func() { _ = cmd.Process.Kill() })
	defer watchdog.Stop()
	ended := make(chan error, 1)
	go func() { ended <- cmd.Wait() }()
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		select {
		case err := <-ended:
			t.Fatalf("mutonce ended before the signal: %v\n%s", err, out.String())
		case <-time.After(20 * time.Millisecond):
		}
	}
	if err := cmd.Process.Signal(sig); err != nil {
		t.Errorf("sending the signal: %v", err)
	}
	var exit *exec.ExitError
	if err := <-ended; !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Errorf("mutonce ended with %v, want exit status 1", err)
	}
	if got := strings.TrimSpace(out.String()); got != "mutonce: interrupted" {
		t.Errorf("output %q, want only the interrupt", got)
	}
	left, err := os.ReadDir(tmp)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range left {
		t.Errorf("left behind: %s", e.Name())
	}
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
}
