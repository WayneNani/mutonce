package run

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestCgroupAvailable(t *testing.T) {
	root := t.TempDir()
	write := func(rel, data string) {
		t.Helper()
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// A job limited to 8 GiB with 1 GiB in use, inside a slice with 2 GiB
	// left and an unlimited root.
	write("memory.max", "max\n")
	write("ci.slice/memory.max", "4294967296\n")
	write("ci.slice/memory.current", "2147483648\n")
	write("ci.slice/job.scope/memory.max", "8589934592\n")
	write("ci.slice/job.scope/memory.current", "1073741824\n")
	proc := filepath.Join(t.TempDir(), "cgroup")

	for _, tc := range []struct {
		cgroup string
		want   int64
		ok     bool
	}{
		{"0::/ci.slice/job.scope\n", 2 << 30, true}, // the tighter parent wins
		{"0::/\n", 0, false},                        // no limit at the root
		{"0::/../../other.scope\n", 0, false},       // outside the namespace's view
	} {
		if err := os.WriteFile(proc, []byte(tc.cgroup), 0o644); err != nil {
			t.Fatal(err)
		}
		got, ok := cgroupAvailable(proc, root)
		if got != tc.want || ok != tc.ok {
			t.Errorf("%q: %d, %v; want %d, %v", tc.cgroup, got, ok, tc.want, tc.ok)
		}
	}
}

// mutonce under a hard memory limit, as inside a test that mutonce itself
// runs, can still limit its own test processes.
func TestInheritedLimit(t *testing.T) {
	if os.Getenv("INHERITED_LIMIT") == "" {
		cmd := exec.Command(os.Args[0], "-test.run", "^TestInheritedLimit$")
		cmd.Env = append(os.Environ(), "INHERITED_LIMIT=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return
	}
	var own unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_DATA, &own); err != nil {
		t.Fatal(err)
	}
	hard := min(own.Max, 2<<30)
	lim := unix.Rlimit{Cur: hard, Max: hard}
	if err := unix.Setrlimit(unix.RLIMIT_DATA, &lim); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "sleep", "0")
	guard := newGuard(cmd, 4<<30)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if err := guard.started(cmd); err != nil {
		t.Error(err)
	}
	_ = cmd.Wait()
}
