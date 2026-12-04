// Package ttc is the sand adapter for NVlabs TimeTravelContainer.
//
// TTC is a modified gVisor with live copy-on-write forking, driven through
// its `ttc` client and per-root `ttcd` daemon. A sand sandbox maps to a TTC
// branch: a booted sandbox is branch "main" of a family named after its ID,
// and a fork is a branch named after the child's ID. All branches of a family
// share one Sentry process, so forks are fast but not isolated from their
// siblings as strongly as separate sandboxes.
package ttc

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"github.com/fipso/sand"
)

func init() { sand.Register("ttc", New) }

type rt struct {
	cfg      sand.RuntimeConfig
	host     sand.Host
	platform string
	mu       sync.Mutex // serialises daemon start and image loading
}

func New(cfg sand.RuntimeConfig, host sand.Host) (sand.Runtime, error) {
	if _, err := os.Stat(cfg.Bin); err != nil {
		return nil, err
	}
	r := &rt{cfg: cfg, host: host, platform: cfg.Platform}
	if r.platform == "" {
		r.platform = sand.AutoPlatform()
	}
	// ttcd refuses a root that other users can enter.
	if err := os.MkdirAll(host.Dir, 0o700); err != nil {
		return nil, err
	}
	return r, os.Chmod(host.Dir, 0o700)
}

func (r *rt) cmd(ctx context.Context, args ...string) *exec.Cmd {
	c := exec.CommandContext(ctx, r.cfg.Bin, args...)
	c.Env = append(os.Environ(), "TTC_ROOT="+r.host.Dir, "PATH="+filepath.Dir(r.cfg.Bin)+":"+os.Getenv("PATH"))
	return c
}

// daemon starts this root's ttcd unless it is already serving.
func (r *rt) daemon(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if conn, err := net.Dial("unix", filepath.Join(r.host.Dir, "ttcd.sock")); err == nil {
		conn.Close()
		return nil
	}
	args := append([]string{"daemon", "start", "--platform=" + r.platform}, r.cfg.Args...)
	_, err := sand.Output(r.cmd(ctx, args...))
	return err
}

func (r *rt) Info(ctx context.Context) (sand.Info, error) {
	out, err := sand.Output(r.cmd(ctx, "--version"))
	version := strings.TrimPrefix(strings.TrimSpace(string(out)), "ttc version ")
	return sand.Info{Version: version, Platform: r.platform, Isolation: "shared"}, err
}

// Prepare loads the archive into TTC's own image store, once per root.
func (r *rt) Prepare(ctx context.Context, img *sand.Image) error {
	if len(img.Names) == 0 {
		return fmt.Errorf("ttc needs a tagged image")
	}
	if err := r.daemon(ctx); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	marker := filepath.Join(r.host.Dir, "sand-loaded-"+img.ID)
	if _, err := os.Stat(marker); err == nil {
		return nil
	}
	if _, err := sand.Output(r.cmd(ctx, "load", "-i", img.Archive())); err != nil {
		return err
	}
	return os.WriteFile(marker, nil, 0o600)
}

// ref is the TTC selector of a sandbox.
func ref(sb *sand.Sandbox) string {
	if sb.Ref != "" {
		return sb.Ref
	}
	return sb.ID + "@main"
}

func procFlags(p sand.Process) []string {
	var args []string
	for _, e := range p.Env {
		args = append(args, "-e", e)
	}
	if p.Dir != "" {
		args = append(args, "-w", p.Dir)
	}
	if p.User != "" {
		args = append(args, "-u", p.User)
	}
	return args
}

// boot builds `ttc run` for a sandbox; TTC applies the image defaults and
// enforces the limits itself.
func (r *rt) boot(ctx context.Context, sb *sand.Sandbox, img *sand.Image, mode ...string) *exec.Cmd {
	args := append([]string{"run", "--pull", "never", "--name", sb.ID}, mode...)
	if l := sb.Spec.Limits; l != (sand.Limits{}) {
		if l.MemoryMB > 0 {
			args = append(args, "-m", fmt.Sprintf("%dMiB", l.MemoryMB))
		}
		if l.CPUs > 0 {
			args = append(args, "--cpus", fmt.Sprint(l.CPUs))
		}
		if l.PIDs > 0 {
			args = append(args, "--pids-limit", fmt.Sprint(l.PIDs))
		}
	}
	args = append(append(args, procFlags(sb.Spec.Process)...), img.Names[0])
	return r.cmd(ctx, append(args, sb.Spec.Args...)...)
}

// Run starts the sandbox detached and attaches to it. An attached `ttc run`
// keeps its branch in state "created" until it returns, so ttcd refuses to
// fork or pause the sandbox, and a refused fork drops the attached session.
// attach replays output from before it connected and returns the exit code.
// Only this sandbox's branch is removed afterwards: its forks outlive it.
func (r *rt) Run(ctx context.Context, sb *sand.Sandbox, img *sand.Image, io sand.IO) (int, error) {
	mode, attach := []string{"-d"}, []string{"attach"}
	if io.In != nil {
		mode, attach = append(mode, "-i"), append(attach, "-i")
	}
	defer r.Remove(context.WithoutCancel(ctx), sb)
	if _, err := sand.Output(r.boot(ctx, sb, img, mode...)); err != nil {
		return -1, err
	}
	c := r.cmd(ctx, append(attach, ref(sb))...)
	c.Stdin, c.Stdout, c.Stderr = io.In, io.Out, io.Err
	return sand.ExitCode(c.Run())
}

func (r *rt) Start(ctx context.Context, sb *sand.Sandbox, img *sand.Image) error {
	if sb.Spec.Template {
		return fmt.Errorf("ttc has no native templates: start the sandbox and pause it")
	}
	_, err := sand.Output(r.boot(ctx, sb, img, "-d"))
	return err
}

func (r *rt) Exec(ctx context.Context, sb *sand.Sandbox, p sand.Process, io sand.IO) (int, error) {
	args := []string{"exec"}
	if io.In != nil {
		args = append(args, "-i")
	}
	args = append(append(args, procFlags(p)...), ref(sb))
	c := r.cmd(ctx, append(args, p.Args...)...)
	c.Stdin, c.Stdout, c.Stderr = io.In, io.Out, io.Err
	return sand.ExitCode(c.Run())
}

// family is one entry of `ttc ls --json`. Branch "main" is the booted
// sandbox; every other branch is named after the sandbox forked into it.
type family struct {
	Name     string
	Branches []struct{ ID, State string }
}

func (r *rt) families(ctx context.Context) ([]family, error) {
	if err := r.daemon(ctx); err != nil {
		return nil, err
	}
	out, err := sand.Output(r.cmd(ctx, "ls", "--json"))
	if err != nil {
		return nil, err
	}
	var fams []family
	return fams, json.Unmarshal(out, &fams)
}

func (r *rt) List(ctx context.Context) (map[string]sand.State, error) {
	fams, err := r.families(ctx)
	if err != nil {
		return nil, err
	}
	states := map[string]sand.State{}
	for _, f := range fams {
		for _, b := range f.Branches {
			id := b.ID // a fork's branch is named after its sandbox ID
			if id == "main" {
				id = f.Name
			}
			switch b.State {
			case "running":
				states[id] = sand.Running
			case "paused":
				states[id] = sand.Paused
			default:
				states[id] = sand.Exited
			}
		}
	}
	return states, nil
}

// gone reports whether ttc failed because the target no longer exists: a
// missing branch is "not found", a missing family "does not exist".
func gone(err error) bool {
	return err != nil && (strings.Contains(err.Error(), "not found") ||
		strings.Contains(err.Error(), "does not exist"))
}

// Remove deletes the sandbox's branch, and the family once it has no branches.
func (r *rt) Remove(ctx context.Context, sb *sand.Sandbox) error {
	family, _, _ := strings.Cut(ref(sb), "@")
	_, err := sand.Output(r.cmd(ctx, "rm", "-f", ref(sb)))
	if gone(err) {
		err = nil
	}
	r.cmd(ctx, "rm", family).Run() // refused while other branches live
	return err
}

// RemoveAll makes one ttc call per family: `rm -f FAMILY` when every branch
// the family still has is being removed, which takes all of them at once, and
// otherwise `rm -f` with the chosen branches. Every ttc call goes through the
// one ttcd and costs more the larger the family, so removing branch by branch
// is what makes large families slow to tear down.
func (r *rt) RemoveAll(ctx context.Context, sbs []*sand.Sandbox) []error {
	errs := make([]error, len(sbs))
	fams, err := r.families(ctx)
	if err != nil {
		for i, sb := range sbs {
			errs[i] = r.Remove(ctx, sb)
		}
		return errs
	}
	live := map[string]map[string]bool{} // family -> branches it still has
	for _, f := range fams {
		live[f.Name] = map[string]bool{}
		for _, b := range f.Branches {
			live[f.Name][b.ID] = true
		}
	}
	byFamily := map[string][]int{}
	var order []string
	for i, sb := range sbs {
		f, _, _ := strings.Cut(ref(sb), "@")
		if byFamily[f] == nil {
			order = append(order, f)
		}
		byFamily[f] = append(byFamily[f], i)
	}
	for _, f := range order {
		idx := byFamily[f]
		branches, ok := live[f]
		if !ok {
			continue // the family is already gone, and with it these branches
		}
		chosen := map[string]bool{}
		for _, i := range idx {
			_, b, _ := strings.Cut(ref(sbs[i]), "@")
			chosen[b] = true
		}
		whole := true
		for b := range branches {
			if !chosen[b] {
				whole = false
				break
			}
		}
		if whole {
			_, err := sand.Output(r.cmd(ctx, "rm", "-f", f))
			if gone(err) {
				err = nil
			}
			for _, i := range idx {
				errs[i] = err
			}
			continue
		}
		args := []string{"rm", "-f"}
		for _, i := range idx {
			if _, b, _ := strings.Cut(ref(sbs[i]), "@"); branches[b] {
				args = append(args, ref(sbs[i]))
			}
		}
		if len(args) == 2 {
			continue
		}
		if _, err := sand.Output(r.cmd(ctx, args...)); err != nil {
			// Find out which branches failed, one call each.
			for _, i := range idx {
				if _, err := sand.Output(r.cmd(ctx, "rm", "-f", ref(sbs[i]))); !gone(err) {
					errs[i] = err
				}
			}
		}
	}
	return errs
}

func (r *rt) Pause(ctx context.Context, sb *sand.Sandbox) error {
	_, err := sand.Output(r.cmd(ctx, "pause", ref(sb)))
	return err
}

func (r *rt) Resume(ctx context.Context, sb *sand.Sandbox) error {
	_, err := sand.Output(r.cmd(ctx, "resume", ref(sb)))
	return err
}

// Fork creates all children in one source pause.
func (r *rt) Fork(ctx context.Context, src *sand.Sandbox, children []*sand.Sandbox, paused bool) error {
	family, _, _ := strings.Cut(ref(src), "@")
	args := []string{"fork"}
	if paused {
		args = append(args, "--paused")
	}
	args = append(args, ref(src))
	for _, c := range children {
		c.Ref = family + "@" + c.ID
		args = append(args, c.ID)
	}
	_, err := sand.Output(r.cmd(ctx, args...))
	return err
}

func (r *rt) Logs(ctx context.Context, sb *sand.Sandbox, w io.Writer) error {
	c := r.cmd(ctx, "logs", ref(sb))
	c.Stdout, c.Stderr = w, w
	return c.Run()
}
