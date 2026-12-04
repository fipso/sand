// Package runsc is the sand adapter for gVisor's runsc CLI and for gVisor
// forks that keep that CLI.
//
// Every sandbox is its own gVisor process with no gofer: the root filesystem
// is one read-only EROFS image shared by all sandboxes of an image, and
// writes land in the sandbox's own memory. Unprivileged users run runsc
// inside a single-ID user namespace, which keeps runsc on its regular code
// path (and unlike --rootless supports restore).
//
// Fork is checkpoint/restore: slower than a copy-on-write fork, but it works
// on any running sandbox and each child is a separate process. A runsc built
// with the sandbox fork RFC (gvisor#17850) also has native templates, booted
// with Spec.Template, whose forks share memory copy-on-write.
package runsc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/fipso/sand"
)

func init() { sand.Register("runsc", New) }

type rt struct {
	cfg      sand.RuntimeConfig
	host     sand.Host
	platform string
	mu       sync.Mutex // serialises image preparation
}

func New(cfg sand.RuntimeConfig, host sand.Host) (sand.Runtime, error) {
	if _, err := os.Stat(cfg.Bin); err != nil {
		return nil, err
	}
	r := &rt{cfg: cfg, host: host, platform: cfg.Platform}
	if r.platform == "" {
		r.platform = sand.AutoPlatform()
	}
	return r, os.MkdirAll(host.Dir, 0o700)
}

// cmd builds a runsc invocation. cg, when set, is the cgroup the process (and
// so the sandbox it spawns) is born into.
func (r *rt) cmd(ctx context.Context, cg *os.File, args ...string) *exec.Cmd {
	base := append([]string{"--root", r.host.Dir, "--network=none", "--ignore-cgroups", "--platform=" + r.platform}, r.cfg.Args...)
	c := exec.CommandContext(ctx, r.cfg.Bin, append(base, args...)...)
	c.SysProcAttr = &syscall.SysProcAttr{}
	if uid := os.Getuid(); uid != 0 {
		c.SysProcAttr.Cloneflags = syscall.CLONE_NEWUSER
		c.SysProcAttr.UidMappings = []syscall.SysProcIDMap{{ContainerID: 0, HostID: uid, Size: 1}}
		c.SysProcAttr.GidMappings = []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}}
	}
	if cg != nil {
		c.SysProcAttr.UseCgroupFD, c.SysProcAttr.CgroupFD = true, int(cg.Fd())
	}
	return c
}

// run executes a control command, folding runsc's stderr into the error.
func run(c *exec.Cmd) error {
	var stderr bytes.Buffer
	if c.Stderr == nil {
		c.Stderr = &stderr
	}
	if err := c.Run(); err != nil {
		return fmt.Errorf("runsc %s: %w: %s", c.Args[len(c.Args)-1], err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func (r *rt) Info(ctx context.Context) (sand.Info, error) {
	out, err := sand.Output(exec.CommandContext(ctx, r.cfg.Bin, "--version"))
	version, _, _ := strings.Cut(strings.TrimPrefix(string(out), "runsc version "), "\n")
	return sand.Info{Version: version, Platform: r.platform, Isolation: "process"}, err
}

func erofs(img *sand.Image) string { return filepath.Join(img.Dir, "rootfs.erofs") }

// Prepare flattens the image into one EROFS file with mkfs.erofs.
func (r *rt) Prepare(ctx context.Context, img *sand.Image) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, err := os.Stat(erofs(img)); err == nil {
		return nil
	}
	mkfs, err := exec.LookPath("mkfs.erofs")
	if err != nil {
		return fmt.Errorf("mkfs.erofs not found: install erofs-utils")
	}
	tmp := fmt.Sprintf("%s.%d.tmp", erofs(img), os.Getpid())
	defer os.Remove(tmp)
	// Without inline data every file is page-aligned, which gVisor needs to
	// map files directly (builds before gvisor#17772 cannot map inline tails).
	c := exec.CommandContext(ctx, mkfs, "--tar=f", "--quiet", "-Enoinline_data", tmp, "/dev/stdin")
	pr, pw := io.Pipe()
	c.Stdin = pr
	done := make(chan error, 1)
	go func() { done <- img.Flatten(pw); pw.Close() }()
	out, err := c.CombinedOutput()
	pr.Close()
	if ferr := <-done; ferr != nil && err == nil {
		err = ferr
	}
	if err != nil {
		return fmt.Errorf("mkfs.erofs: %w: %s", err, bytes.TrimSpace(out))
	}
	return os.Rename(tmp, erofs(img))
}

// Capabilities a root process gets inside the sandbox. They are enforced by
// gVisor's kernel and grant nothing on the host.
var caps = []string{"CAP_CHOWN", "CAP_DAC_OVERRIDE", "CAP_FOWNER", "CAP_FSETID", "CAP_KILL",
	"CAP_SETGID", "CAP_SETUID", "CAP_SETPCAP", "CAP_NET_BIND_SERVICE", "CAP_SYS_CHROOT"}

type m = map[string]any

// templateInit runs the command as warm-up, then asks gVisor to freeze the
// sandbox as a template. The read returns in each forked child, which then
// idles until it is given work with exec. A command that requests the
// checkpoint itself never returns here and stays the child's main process.
const templateInit = `"$@"; exec 3<>/proc/gvisor/checkpoint && echo 1 >&3 && read _ <&3; while :; do sleep 86400; done`

// bundle writes the OCI bundle for a sandbox into sb.Dir.
func (r *rt) bundle(sb *sand.Sandbox, img *sand.Image) error {
	p, err := img.Resolve(sb.Spec.Process)
	if err != nil {
		return err
	}
	var uid, gid int
	fmt.Sscanf(p.User, "%d:%d", &uid, &gid)
	if sb.Spec.Template {
		p.Args = append([]string{"/bin/sh", "-c", templateInit, "sand"}, p.Args...)
	}
	spec := m{
		"ociVersion": "1.0.0",
		"hostname":   sb.ID,
		"root":       m{"path": "rootfs"},
		"process": m{
			"args": p.Args, "env": p.Env, "cwd": p.Dir, "user": m{"uid": uid, "gid": gid},
			"noNewPrivileges": true,
			"capabilities":    m{"bounding": caps, "effective": caps, "permitted": caps},
		},
		"annotations": m{
			"dev.gvisor.spec.rootfs.type":    "erofs",
			"dev.gvisor.spec.rootfs.source":  erofs(img),
			"dev.gvisor.spec.rootfs.overlay": "memory",
		},
		"mounts": []m{
			{"destination": "/proc", "type": "proc", "source": "proc"},
			{"destination": "/dev", "type": "tmpfs", "source": "tmpfs"},
			{"destination": "/sys", "type": "sysfs", "source": "sysfs", "options": []string{"nosuid", "noexec", "nodev", "ro"}},
		},
		"linux": m{
			"namespaces": []m{{"type": "pid"}, {"type": "ipc"}, {"type": "uts"}, {"type": "mount"}, {"type": "network"}},
		},
	}
	b, err := json.Marshal(spec)
	if err != nil {
		return err
	}
	return writeBundle(sb, b)
}

func writeBundle(sb *sand.Sandbox, spec []byte) error {
	if err := os.MkdirAll(filepath.Join(sb.Dir, "rootfs"), 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(sb.Dir, "config.json"), spec, 0o600)
}

func (r *rt) Run(ctx context.Context, sb *sand.Sandbox, img *sand.Image, io sand.IO) (int, error) {
	if err := r.bundle(sb, img); err != nil {
		return -1, err
	}
	cg, err := sand.Cgroup(r.host.Cgroup, sb.ID, sb.Spec.Limits)
	if err != nil {
		return -1, err
	}
	c := r.cmd(ctx, cg, "run", "--bundle", sb.Dir, sb.ID)
	c.Stdin, c.Stdout, c.Stderr = io.In, io.Out, io.Err
	c.Cancel = func() error { return c.Process.Signal(syscall.SIGTERM) }
	c.WaitDelay = 3 * time.Second
	code, err := sand.ExitCode(c.Run())
	if err != nil || ctx.Err() != nil { // a clean foreground run deletes itself
		run(r.cmd(context.WithoutCancel(ctx), nil, "delete", "--force", sb.ID))
	}
	r.dropCgroup(cg, sb)
	return code, err
}

func (r *rt) Start(ctx context.Context, sb *sand.Sandbox, img *sand.Image) error {
	if err := r.bundle(sb, img); err != nil {
		return err
	}
	if sb.Spec.Template {
		return r.detached(ctx, sb, "template", "--bundle", sb.Dir, sb.ID)
	}
	return r.detached(ctx, sb, "run", "--detach", "--bundle", sb.Dir, sb.ID)
}

// detached runs a command that leaves a sandbox behind, in the sandbox's
// cgroup and with its output appended to the sandbox log. The log must be
// opened O_APPEND: a restored sandbox would otherwise write at the offset
// its parent had reached.
func (r *rt) detached(ctx context.Context, sb *sand.Sandbox, args ...string) error {
	cg, err := sand.Cgroup(r.host.Cgroup, sb.ID, sb.Spec.Limits)
	if err != nil {
		return err
	}
	log, err := os.OpenFile(sb.LogPath(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		r.dropCgroup(cg, sb)
		return err
	}
	defer log.Close()
	c := r.cmd(ctx, cg, args...)
	c.Stdout, c.Stderr = log, log
	if err = c.Run(); err != nil {
		tail, _ := os.ReadFile(sb.LogPath())
		err = fmt.Errorf("runsc %s: %w: %s", args[0], err, bytes.TrimSpace(tail))
		r.dropCgroup(cg, sb)
		return err
	}
	if cg != nil {
		cg.Close()
	}
	return nil
}

func (r *rt) dropCgroup(cg *os.File, sb *sand.Sandbox) {
	if cg != nil {
		cg.Close()
		sand.CgroupRemove(r.host.Cgroup, sb.ID)
	}
}

func (r *rt) Exec(ctx context.Context, sb *sand.Sandbox, p sand.Process, io sand.IO) (int, error) {
	args := []string{"exec"}
	for _, e := range p.Env {
		args = append(args, "--env", e)
	}
	if p.Dir != "" {
		args = append(args, "--cwd", p.Dir)
	}
	if p.User != "" {
		args = append(args, "--user", p.User)
	}
	c := r.cmd(ctx, nil, append(append(args, sb.ID), p.Args...)...)
	c.Stdin, c.Stdout, c.Stderr = io.In, io.Out, io.Err
	return sand.ExitCode(c.Run())
}

func (r *rt) List(ctx context.Context) (map[string]sand.State, error) {
	out, err := sand.Output(r.cmd(ctx, nil, "list", "--format=json"))
	if err != nil {
		return nil, err
	}
	var cs []struct{ ID, Status string }
	if err := json.Unmarshal(out, &cs); err != nil {
		return nil, err
	}
	states := map[string]sand.State{}
	for _, c := range cs {
		switch c.Status {
		case "running", "created":
			states[c.ID] = sand.Running
		case "paused":
			states[c.ID] = sand.Paused
		default:
			states[c.ID] = sand.Exited
		}
	}
	// Native templates are not containers to runsc; they have their own list.
	if socks, _ := filepath.Glob(filepath.Join(r.host.Dir, "*.template.sock")); len(socks) > 0 {
		out, err := sand.Output(r.cmd(ctx, nil, "template", "-list"))
		if err != nil {
			return nil, err
		}
		var ts []struct {
			ID    string
			Ready bool
		}
		if err := json.Unmarshal(out, &ts); err != nil {
			return nil, err
		}
		for _, t := range ts {
			if t.Ready {
				states[t.ID] = sand.Paused
			}
		}
	}
	return states, nil
}

// Remove deletes a sandbox. Removing a native template also kills the
// sandboxes forked from it, which are its child processes.
func (r *rt) Remove(ctx context.Context, sb *sand.Sandbox) error {
	args := []string{"delete", "--force", sb.ID}
	if sb.Spec.Template {
		args = []string{"template", "-delete", sb.ID}
	}
	err := run(r.cmd(ctx, nil, args...))
	if err != nil && sb.Spec.Template && strings.Contains(err.Error(), "does not exist") {
		err = nil
	}
	sand.CgroupRemove(r.host.Cgroup, sb.ID)
	return err
}

// RemoveAll deletes sandboxes in parallel, one runsc call each, as every
// sandbox is its own process. Native templates go last: deleting one kills
// the sandboxes forked from it.
func (r *rt) RemoveAll(ctx context.Context, sbs []*sand.Sandbox) []error {
	errs := make([]error, len(sbs))
	var forks, templates []int
	for i, sb := range sbs {
		if sb.Spec.Template {
			templates = append(templates, i)
		} else {
			forks = append(forks, i)
		}
	}
	for _, idx := range [][]int{forks, templates} {
		var wg sync.WaitGroup
		sem := make(chan struct{}, runtime.NumCPU())
		for _, i := range idx {
			wg.Add(1)
			sem <- struct{}{}
			go func() {
				defer func() { <-sem; wg.Done() }()
				errs[i] = r.Remove(ctx, sbs[i])
			}()
		}
		wg.Wait()
	}
	return errs
}

func (r *rt) Pause(ctx context.Context, sb *sand.Sandbox) error {
	return run(r.cmd(ctx, nil, "pause", sb.ID))
}

func (r *rt) Resume(ctx context.Context, sb *sand.Sandbox) error {
	os.RemoveAll(checkpoint(sb)) // the sandbox is about to diverge from it
	return run(r.cmd(ctx, nil, "resume", sb.ID))
}

func checkpoint(sb *sand.Sandbox) string { return filepath.Join(sb.Dir, "ckpt") }

// Fork checkpoints src and restores the image once per child. A paused src
// keeps its checkpoint, so later forks of the same template only restore.
func (r *rt) Fork(ctx context.Context, src *sand.Sandbox, children []*sand.Sandbox, paused bool) error {
	spec, err := os.ReadFile(filepath.Join(src.Dir, "config.json"))
	if err != nil {
		return err
	}
	if src.Spec.Template {
		return r.each(children, func(c *sand.Sandbox) error {
			err := writeBundle(c, spec)
			if err == nil {
				err = r.forkTemplate(ctx, src, c)
			}
			if err == nil && paused {
				err = r.Pause(ctx, c)
			}
			return err
		})
	}
	ck := checkpoint(src)
	if _, err := os.Stat(filepath.Join(ck, "checkpoint.img")); err != nil {
		states, err := r.List(ctx)
		if err != nil {
			return err
		}
		tmp, err := os.MkdirTemp(src.Dir, "ckpt-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(tmp) // restores in flight keep their open files
		if err := run(r.cmd(ctx, nil, "checkpoint", "--image-path", tmp, "--leave-running", src.ID)); err != nil {
			return err
		}
		if states[src.ID] != sand.Paused || os.Rename(tmp, ck) != nil {
			ck = tmp
		}
	}
	return r.each(children, func(c *sand.Sandbox) error {
		err := writeBundle(c, spec)
		if err == nil {
			err = r.detached(ctx, c, "restore", "--detach", "--image-path", ck, "--bundle", c.Dir, c.ID)
		}
		if err == nil && paused {
			err = r.Pause(ctx, c)
		}
		return err
	})
}

// forkTemplate makes c a copy-on-write fork of a native template. The child
// is a process of the template, not of the command, so runsc itself has to
// move it into its cgroup.
func (r *rt) forkTemplate(ctx context.Context, src, c *sand.Sandbox) error {
	args := []string{"fork", "--bundle", c.Dir}
	cg, err := sand.Cgroup(r.host.Cgroup, c.ID, c.Spec.Limits)
	if err != nil {
		return err
	}
	if cg != nil {
		path := strings.TrimPrefix(cg.Name(), "/sys/fs/cgroup")
		cg.Close()
		args = []string{"--ignore-cgroups=false", "fork", "--bundle", c.Dir, "--cgroup-path", path}
	}
	nolimits := *c
	nolimits.Spec.Limits = sand.Limits{}
	if err := r.detached(ctx, &nolimits, append(args, src.ID, c.ID)...); err != nil {
		sand.CgroupRemove(r.host.Cgroup, c.ID)
		return err
	}
	return nil
}

// each runs fn for every child, a CPU's worth at a time.
func (r *rt) each(children []*sand.Sandbox, fn func(*sand.Sandbox) error) error {
	errs := make([]error, len(children))
	sem := make(chan struct{}, runtime.NumCPU())
	var wg sync.WaitGroup
	for i, c := range children {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			errs[i] = fn(c)
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}
