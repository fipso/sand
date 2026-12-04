package sand

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Config is config.json in the root directory.
type Config struct {
	Default  string                   `json:"default,omitempty"` // default runtime
	Cgroup   string                   `json:"cgroup,omitempty"`  // cgroup parent for limits
	Runtimes map[string]RuntimeConfig `json:"runtimes"`
}

// Sand is one instance. All of its state lives under Root, so any number of
// instances can share a host, and several processes can share one instance:
// the filesystem is the database and every write is an atomic rename.
type Sand struct {
	Root   string
	Config Config

	mu  sync.Mutex
	rts map[string]Runtime
}

// Open opens (creating if needed) the instance at root. An empty root means
// $SAND_ROOT, then ~/.local/share/sand.
func Open(root string) (*Sand, error) {
	if root == "" {
		root = os.Getenv("SAND_ROOT")
	}
	if root == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		root = filepath.Join(home, ".local", "share", "sand")
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	for _, d := range []string{"images", "sandboxes", "run", "bin"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o700); err != nil {
			return nil, err
		}
	}
	s := &Sand{Root: root, rts: map[string]Runtime{}}
	if err := readJSON(filepath.Join(root, "config.json"), &s.Config); err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("config.json: %w", err)
	}
	if s.Config.Runtimes == nil {
		s.Config.Runtimes = map[string]RuntimeConfig{}
	}
	return s, nil
}

// SaveConfig persists s.Config.
func (s *Sand) SaveConfig() error {
	return writeJSON(filepath.Join(s.Root, "config.json"), s.Config)
}

// Runtime returns the adapter instance for a configured runtime and its name.
// An empty name selects the default, or the only one configured.
func (s *Sand) Runtime(name string) (Runtime, string, error) {
	if name == "" {
		name = s.Config.Default
	}
	if name == "" && len(s.Config.Runtimes) == 1 {
		for name = range s.Config.Runtimes {
		}
	}
	cfg, ok := s.Config.Runtimes[name]
	if !ok {
		return nil, "", fmt.Errorf("runtime %q is not configured (see `sand runtime install`)", name)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if rt, ok := s.rts[name]; ok {
		return rt, name, nil
	}
	adaptersMu.Lock()
	f := adapters[cfg.Adapter]
	adaptersMu.Unlock()
	if f == nil {
		return nil, "", fmt.Errorf("runtime %q: unknown adapter %q (have %v)", name, cfg.Adapter, Adapters())
	}
	rt, err := f(cfg, Host{Dir: filepath.Join(s.Root, "run", name), Cgroup: s.Config.Cgroup})
	if err != nil {
		return nil, "", fmt.Errorf("runtime %q: %w", name, err)
	}
	s.rts[name] = rt
	return rt, name, nil
}

// Run boots a sandbox, waits for its command and removes it: a cold
// single-shot run. It returns the command's exit code.
func (s *Sand) Run(ctx context.Context, spec Spec, io IO) (int, error) {
	sb, rt, img, err := s.create(ctx, spec)
	if err != nil {
		return -1, err
	}
	defer os.RemoveAll(sb.Dir)
	return rt.Run(ctx, sb, img, io)
}

// Start boots a detached sandbox.
func (s *Sand) Start(ctx context.Context, spec Spec) (*Sandbox, error) {
	sb, rt, img, err := s.create(ctx, spec)
	if err != nil {
		return nil, err
	}
	if err := rt.Start(ctx, sb, img); err != nil {
		s.discard(ctx, rt, sb)
		return nil, err
	}
	return sb, s.save(sb)
}

// Fork clones a sandbox n times. Paused children do not execute until resumed.
func (s *Sand) Fork(ctx context.Context, ref string, n int, paused bool) ([]*Sandbox, error) {
	src, rt, err := s.lookup(ref)
	if err != nil {
		return nil, err
	}
	f, ok := rt.(Forker)
	if !ok {
		return nil, fmt.Errorf("runtime %q cannot fork", src.Runtime)
	}
	children := make([]*Sandbox, n)
	for i := range children {
		spec := src.Spec
		spec.Name, spec.Template = "", false
		if children[i], err = s.newSandbox(spec, src.Runtime, src.Image, src.ID); err != nil {
			return nil, err
		}
	}
	if err = f.Fork(ctx, src, children, paused); err == nil {
		for _, c := range children {
			if err = s.save(c); err != nil {
				break
			}
		}
	}
	if err != nil {
		for _, c := range children {
			s.discard(ctx, rt, c)
		}
		return nil, err
	}
	return children, nil
}

// ForkExec forks a sandbox, runs one command in the child and removes the
// child: a warm single-shot run.
func (s *Sand) ForkExec(ctx context.Context, ref string, p Process, io IO) (int, error) {
	kids, err := s.Fork(ctx, ref, 1, false)
	if err != nil {
		return -1, err
	}
	rt, _, _ := s.Runtime(kids[0].Runtime)
	defer s.discard(ctx, rt, kids[0])
	return rt.Exec(ctx, kids[0], p, io)
}

// Exec runs a command in a running sandbox and returns its exit code.
func (s *Sand) Exec(ctx context.Context, ref string, p Process, io IO) (int, error) {
	sb, rt, err := s.lookup(ref)
	if err != nil {
		return -1, err
	}
	return rt.Exec(ctx, sb, p, io)
}

// Pause freezes a sandbox, making it a template.
func (s *Sand) Pause(ctx context.Context, ref string) error { return s.pause(ctx, ref, true) }

// Resume thaws a paused sandbox.
func (s *Sand) Resume(ctx context.Context, ref string) error { return s.pause(ctx, ref, false) }

func (s *Sand) pause(ctx context.Context, ref string, pause bool) error {
	sb, rt, err := s.lookup(ref)
	if err != nil {
		return err
	}
	p, ok := rt.(Pauser)
	if !ok {
		return fmt.Errorf("runtime %q cannot pause", sb.Runtime)
	}
	if pause {
		return p.Pause(ctx, sb)
	}
	return p.Resume(ctx, sb)
}

// Logs writes a detached sandbox's output so far to w.
func (s *Sand) Logs(ctx context.Context, ref string, w io.Writer) error {
	sb, rt, err := s.lookup(ref)
	if err != nil {
		return err
	}
	if l, ok := rt.(Logger); ok {
		return l.Logs(ctx, sb, w)
	}
	f, err := os.Open(sb.LogPath())
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(w, f)
	return err
}

// Remove kills and deletes a sandbox.
func (s *Sand) Remove(ctx context.Context, ref string) error {
	sb, rt, err := s.lookup(ref)
	if err != nil {
		return err
	}
	if err := rt.Remove(ctx, sb); err != nil {
		return err
	}
	return os.RemoveAll(sb.Dir)
}

// RemoveMany removes sandboxes by reference and returns one error per
// reference. A runtime that implements BulkRemover gets all of its sandboxes
// in one call; the others are removed one at a time.
func (s *Sand) RemoveMany(ctx context.Context, refs []string) []error {
	type item struct {
		i  int
		sb *Sandbox
	}
	errs := make([]error, len(refs))
	groups := map[string][]item{}
	rts := map[string]Runtime{}
	seen := map[string]bool{}
	for i, ref := range refs {
		sb, rt, err := s.lookup(ref)
		if err != nil {
			errs[i] = err
			continue
		}
		if seen[sb.ID] {
			continue
		}
		seen[sb.ID] = true
		groups[sb.Runtime] = append(groups[sb.Runtime], item{i, sb})
		rts[sb.Runtime] = rt
	}
	for name, items := range groups {
		rt := rts[name]
		if br, ok := rt.(BulkRemover); ok {
			sbs := make([]*Sandbox, len(items))
			for j, it := range items {
				sbs[j] = it.sb
			}
			for j, err := range br.RemoveAll(ctx, sbs) {
				errs[items[j].i] = err
			}
		} else {
			for _, it := range items {
				errs[it.i] = rt.Remove(ctx, it.sb)
			}
		}
		for _, it := range items {
			if errs[it.i] == nil {
				errs[it.i] = os.RemoveAll(it.sb.Dir)
			}
		}
	}
	return errs
}

// Get finds a sandbox by ID, unique ID prefix or name.
func (s *Sand) Get(ref string) (*Sandbox, error) {
	if sb, err := s.load(ref); err == nil {
		return sb, nil
	}
	all, err := s.records()
	if err != nil {
		return nil, err
	}
	var found *Sandbox
	for _, sb := range all {
		if sb.Spec.Name == ref || (ref != "" && strings.HasPrefix(sb.ID, ref)) {
			if found != nil {
				return nil, fmt.Errorf("sandbox %q is ambiguous", ref)
			}
			found = sb
		}
	}
	if found == nil {
		return nil, fmt.Errorf("sandbox %q not found", ref)
	}
	return found, nil
}

// List returns every sandbox with its current state, oldest first.
func (s *Sand) List(ctx context.Context) ([]*Sandbox, error) {
	all, err := s.records()
	if err != nil {
		return nil, err
	}
	states := map[string]map[string]State{}
	for _, sb := range all {
		st, asked := states[sb.Runtime]
		if !asked {
			if rt, _, err := s.Runtime(sb.Runtime); err == nil {
				st, _ = rt.List(ctx)
			}
			states[sb.Runtime] = st
		}
		switch v, ok := st[sb.ID]; {
		case st == nil:
			sb.State = Unknown
		case ok:
			sb.State = v
		default:
			sb.State = Exited
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].Created.Before(all[j].Created) })
	return all, nil
}

func (s *Sand) create(ctx context.Context, spec Spec) (*Sandbox, Runtime, *Image, error) {
	rt, name, err := s.Runtime(spec.Runtime)
	if err != nil {
		return nil, nil, nil, err
	}
	img, err := s.Image(spec.Image)
	if err != nil {
		return nil, nil, nil, err
	}
	if spec.Name != "" {
		if _, err := s.Get(spec.Name); err == nil {
			return nil, nil, nil, fmt.Errorf("sandbox name %q is in use", spec.Name)
		}
	}
	if err := rt.Prepare(ctx, img); err != nil {
		return nil, nil, nil, fmt.Errorf("preparing image: %w", err)
	}
	sb, err := s.newSandbox(spec, name, img.ID, "")
	return sb, rt, img, err
}

func (s *Sand) newSandbox(spec Spec, runtime, image, parent string) (*Sandbox, error) {
	b := make([]byte, 6)
	rand.Read(b)
	sb := &Sandbox{ID: hex.EncodeToString(b), Parent: parent, Runtime: runtime, Image: image, Spec: spec, Created: time.Now().UTC()}
	sb.Dir = filepath.Join(s.Root, "sandboxes", sb.ID)
	if err := os.Mkdir(sb.Dir, 0o700); err != nil {
		return nil, err
	}
	return sb, s.save(sb)
}

// discard removes a sandbox that failed to start or has served its purpose,
// even when ctx is already cancelled.
func (s *Sand) discard(ctx context.Context, rt Runtime, sb *Sandbox) {
	rt.Remove(context.WithoutCancel(ctx), sb)
	os.RemoveAll(sb.Dir)
}

func (s *Sand) lookup(ref string) (*Sandbox, Runtime, error) {
	sb, err := s.Get(ref)
	if err != nil {
		return nil, nil, err
	}
	rt, _, err := s.Runtime(sb.Runtime)
	return sb, rt, err
}

func (s *Sand) save(sb *Sandbox) error {
	return writeJSON(filepath.Join(sb.Dir, "sandbox.json"), sb)
}

func (s *Sand) load(id string) (*Sandbox, error) {
	if id == "" || strings.ContainsAny(id, "/.") {
		return nil, os.ErrNotExist
	}
	sb := &Sandbox{Dir: filepath.Join(s.Root, "sandboxes", id)}
	return sb, readJSON(filepath.Join(sb.Dir, "sandbox.json"), sb)
}

func (s *Sand) records() ([]*Sandbox, error) {
	ents, err := os.ReadDir(filepath.Join(s.Root, "sandboxes"))
	if err != nil {
		return nil, err
	}
	var out []*Sandbox
	for _, e := range ents {
		if sb, err := s.load(e.Name()); err == nil {
			out = append(out, sb)
		}
	}
	return out, nil
}

func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.%d.tmp", path, os.Getpid())
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func readJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

func isNotEmpty(err error) bool { return errors.Is(err, syscall.ENOTEMPTY) }

func firstLine(b []byte) string {
	line, _, _ := strings.Cut(strings.TrimSpace(string(b)), "\n")
	return line
}

func firstLineWith(s, prefix string) string {
	for _, line := range strings.Split(s, "\n") {
		if strings.HasPrefix(line, prefix) {
			return line
		}
	}
	return ""
}

func splitFields(s string) []string { return strings.Fields(s) }
