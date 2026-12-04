package sand

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Cgroup creates a cgroup v2 group for a sandbox with the given limits and
// returns its directory, open, for use as SysProcAttr.CgroupFD: the runtime
// process is born inside the group, so there is no window without limits.
// It returns nil when no limits are requested, and fails rather than run a
// sandbox without limits that were asked for.
func Cgroup(parent, id string, l Limits) (*os.File, error) {
	if l == (Limits{}) {
		return nil, nil
	}
	parent, err := CgroupParent(parent)
	if err != nil {
		return nil, fmt.Errorf("limits unavailable: %w", err)
	}
	for _, c := range []string{"memory", "pids", "cpu"} { // best effort; verified by the writes below
		os.WriteFile(filepath.Join(parent, "cgroup.subtree_control"), []byte("+"+c), 0)
	}
	dir := filepath.Join(parent, id)
	if err := os.Mkdir(dir, 0o755); err != nil {
		return nil, fmt.Errorf("limits unavailable: %w", err)
	}
	set := func(file, val string) {
		if err == nil {
			err = os.WriteFile(filepath.Join(dir, file), []byte(val), 0)
		}
	}
	if l.MemoryMB > 0 {
		set("memory.max", fmt.Sprint(l.MemoryMB<<20))
		set("memory.swap.max", "0")
		set("memory.oom.group", "1")
	}
	if l.PIDs > 0 {
		set("pids.max", fmt.Sprint(l.PIDs))
	}
	if l.CPUs > 0 {
		set("cpu.max", fmt.Sprintf("%d 100000", int64(l.CPUs*100000)))
	}
	if err != nil {
		os.Remove(dir)
		return nil, fmt.Errorf("limits unavailable (see `sand doctor`): %w", err)
	}
	return os.Open(dir)
}

// CgroupRemove kills whatever is left in a sandbox's cgroup and deletes it.
func CgroupRemove(parent, id string) {
	parent, err := CgroupParent(parent)
	if err != nil {
		return
	}
	dir := filepath.Join(parent, id)
	os.WriteFile(filepath.Join(dir, "cgroup.kill"), []byte("1"), 0)
	for i := 0; i < 100 && errors.Is(os.Remove(dir), syscall.EBUSY); i++ {
		time.Sleep(10 * time.Millisecond) // the kernel is still reaping
	}
}

// CgroupParent resolves the directory that holds sandbox cgroups: the
// configured one, $SAND_CGROUP, or a "sand" sibling of the caller's own
// cgroup, which is attachable whenever the caller's parent is delegated.
func CgroupParent(configured string) (string, error) {
	if configured == "" {
		configured = os.Getenv("SAND_CGROUP")
	}
	if configured == "" {
		b, err := os.ReadFile("/proc/self/cgroup")
		if err != nil {
			return "", err
		}
		own := strings.TrimSpace(strings.TrimPrefix(firstLineWith(string(b), "0::"), "0::"))
		configured = filepath.Join("/sys/fs/cgroup", filepath.Dir(own), "sand")
	}
	return configured, os.MkdirAll(configured, 0o755)
}
