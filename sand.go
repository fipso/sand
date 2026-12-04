// Package sand runs sandboxes on pluggable runtimes.
//
// It is a library first: the CLI (and later the daemon) are thin layers over
// Sand. A runtime is an external binary driven by an adapter that implements
// Runtime, plus whichever optional interfaces (Forker, Pauser, Logger) the
// runtime can support. Adapters register themselves with Register.
package sand

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"sync"
	"syscall"
	"time"
)

// Limits are hard resource limits. Zero means unlimited.
type Limits struct {
	MemoryMB int64   `json:"memoryMB,omitempty"`
	CPUs     float64 `json:"cpus,omitempty"`
	PIDs     int64   `json:"pids,omitempty"`
}

// Process describes a command inside a sandbox.
type Process struct {
	Args []string `json:"args,omitempty"`
	Env  []string `json:"env,omitempty"`
	Dir  string   `json:"dir,omitempty"`
	User string   `json:"user,omitempty"` // name or uid, optionally ":group"
}

// Spec is a request for a sandbox. Process overrides the image's defaults
// with Docker semantics: Args replace CMD and keep ENTRYPOINT.
type Spec struct {
	Image   string `json:"image"`
	Runtime string `json:"runtime,omitempty"` // empty = configured default
	Name    string `json:"name,omitempty"`
	Process
	Limits Limits `json:"limits"`
	// Template boots the sandbox as a native template of a runtime that has
	// them: the command runs as warm-up and the sandbox freezes when it exits
	// or asks for a checkpoint itself. Other runtimes make templates with Pause.
	Template bool `json:"template,omitempty"`
}

type State string

const (
	Running State = "running"
	Paused  State = "paused"
	Exited  State = "exited"
	Unknown State = "unknown"
)

// Sandbox is the persisted record of one sandbox.
type Sandbox struct {
	ID      string    `json:"id"`
	Parent  string    `json:"parent,omitempty"` // sandbox this one was forked from
	Runtime string    `json:"runtime"`
	Image   string    `json:"image"` // image ID
	Spec    Spec      `json:"spec"`
	Created time.Time `json:"created"`
	Ref     string    `json:"ref,omitempty"` // adapter-private handle
	State   State     `json:"state,omitempty"`
	Dir     string    `json:"-"`
}

// LogPath is where adapters send a detached sandbox's output.
func (sb *Sandbox) LogPath() string { return filepath.Join(sb.Dir, "log") }

// IO is the stdio of a foreground process. Passing *os.File values hands the
// descriptors straight to the sandbox, keeping sand out of the data path.
type IO struct {
	In       io.Reader
	Out, Err io.Writer
}

// Info describes a runtime as installed on this host.
type Info struct {
	Version  string `json:"version"`
	Platform string `json:"platform"`
	// Isolation is "process" when every sandbox has its own runtime process,
	// or "shared" when a fork family shares one. Only "process" should be
	// trusted to separate mutually untrusted workloads.
	Isolation string `json:"isolation"`
}

// Runtime is the contract every adapter implements.
type Runtime interface {
	Info(ctx context.Context) (Info, error)
	// Prepare derives whatever the runtime needs from an image. Idempotent.
	Prepare(ctx context.Context, img *Image) error
	// Run boots a sandbox in the foreground, returns its exit code and leaves
	// nothing behind in the runtime.
	Run(ctx context.Context, sb *Sandbox, img *Image, io IO) (int, error)
	// Start boots a detached sandbox whose output goes to sb.LogPath().
	Start(ctx context.Context, sb *Sandbox, img *Image) error
	Exec(ctx context.Context, sb *Sandbox, p Process, io IO) (int, error)
	// List reports the state of every sandbox the runtime knows, by sandbox ID.
	List(ctx context.Context) (map[string]State, error)
	Remove(ctx context.Context, sb *Sandbox) error
}

// Forker is implemented by runtimes that can clone a sandbox with its
// processes, memory and filesystem. Children arrive with ID, Dir and Spec set.
type Forker interface {
	Fork(ctx context.Context, src *Sandbox, children []*Sandbox, paused bool) error
}

// Pauser freezes and thaws a sandbox. A paused sandbox is a template: forking
// it is cheaper because its state cannot change between forks.
type Pauser interface {
	Pause(ctx context.Context, sb *Sandbox) error
	Resume(ctx context.Context, sb *Sandbox) error
}

// BulkRemover is implemented by runtimes that remove many sandboxes faster
// together than one at a time. Every sandbox in sbs belongs to this runtime.
// The result has one entry per sandbox, nil when it is gone from the runtime.
type BulkRemover interface {
	RemoveAll(ctx context.Context, sbs []*Sandbox) []error
}

// Logger is implemented by runtimes that keep logs themselves.
type Logger interface {
	Logs(ctx context.Context, sb *Sandbox, w io.Writer) error
}

// RuntimeConfig is one entry of the runtime table in config.json.
type RuntimeConfig struct {
	Adapter  string   `json:"adapter"`
	Bin      string   `json:"bin"`
	Platform string   `json:"platform,omitempty"` // empty = AutoPlatform()
	Args     []string `json:"args,omitempty"`     // extra flags for the runtime
}

// Host is what an adapter gets from the Sand instance that owns it.
type Host struct {
	Dir    string // private state directory of this runtime
	Cgroup string // cgroup parent for limits; empty = auto
}

// Factory builds an adapter instance.
type Factory func(cfg RuntimeConfig, host Host) (Runtime, error)

var (
	adaptersMu sync.Mutex
	adapters   = map[string]Factory{}
)

// Register makes an adapter available under a name. Call it from init.
func Register(adapter string, f Factory) {
	adaptersMu.Lock()
	defer adaptersMu.Unlock()
	adapters[adapter] = f
}

// Adapters lists the registered adapter names.
func Adapters() []string {
	adaptersMu.Lock()
	defer adaptersMu.Unlock()
	var names []string
	for n := range adapters {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// AutoPlatform picks kvm on bare metal with a usable /dev/kvm and systrap
// everywhere else: nested KVM works but is slower than systrap.
func AutoPlatform() string {
	if Nested() {
		return "systrap"
	}
	if f, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0); err == nil {
		f.Close()
		return "kvm"
	}
	return "systrap"
}

// Nested reports whether this host is itself a virtual machine.
func Nested() bool {
	b, _ := os.ReadFile("/proc/cpuinfo")
	for _, f := range splitFields(firstLineWith(string(b), "flags")) {
		if f == "hypervisor" {
			return true
		}
	}
	return false
}

// ExitCode turns the error of a finished command into an exit code, using
// the shell's 128+signal for a command that was killed.
func ExitCode(err error) (int, error) {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal()), nil
		}
		return ee.ExitCode(), nil
	}
	if err != nil {
		return -1, err
	}
	return 0, nil
}

// Output runs a command and returns its stdout; on failure the error carries
// the command's stderr.
func Output(c *exec.Cmd) ([]byte, error) {
	out, err := c.Output()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return out, fmt.Errorf("%s %v: %w: %s", filepath.Base(c.Path), c.Args[len(c.Args)-1], err, firstLine(ee.Stderr))
	}
	return out, err
}
