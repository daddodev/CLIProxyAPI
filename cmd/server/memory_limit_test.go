package main

import (
	"os"
	"path/filepath"
	"runtime/debug"
	"testing"
)

func TestApplyContainerMemoryLimit(t *testing.T) {
	original := debug.SetMemoryLimit(-1)
	t.Cleanup(func() { debug.SetMemoryLimit(original) })
	root := t.TempDir()
	cgroupFile := filepath.Join(root, "cgroup")
	for path, content := range map[string]string{
		cgroupFile: "12:cpu:/other\n0::/kubepods/pod\n",
		filepath.Join(root, "kubepods/pod/memory.max"): "3221225472\n",
	} {
		if errMkdir := os.MkdirAll(filepath.Dir(path), 0o700); errMkdir != nil {
			t.Fatal(errMkdir)
		}
		if errWrite := os.WriteFile(path, []byte(content), 0o600); errWrite != nil {
			t.Fatal(errWrite)
		}
	}
	limitFor := func(explicit, max string) int64 {
		t.Setenv("GOMEMLIMIT", explicit)
		if errWrite := os.WriteFile(filepath.Join(root, "kubepods/pod/memory.max"), []byte(max), 0o600); errWrite != nil {
			t.Fatal(errWrite)
		}
		debug.SetMemoryLimit(original)
		applyContainerMemoryLimit(root, cgroupFile)
		return debug.SetMemoryLimit(-1)
	}
	limitBytes := float64(3 << 30)
	if got, want := limitFor("", "3221225472\n"), int64(limitBytes*containerMemoryShare); got != want {
		t.Errorf("container limit: got %d, want %d", got, want)
	}
	if got := limitFor("", "max\n"); got != original {
		t.Errorf("unlimited container changed the limit to %d", got)
	}
	if got := limitFor("1GiB", "3221225472\n"); got != original {
		t.Errorf("GOMEMLIMIT must win, got %d", got)
	}
	applyContainerMemoryLimit(root, filepath.Join(root, "missing"))
}
