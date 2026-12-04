// Command sand is the CLI over the sand library.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/fipso/sand"
	_ "github.com/fipso/sand/runtime/runsc"
	_ "github.com/fipso/sand/runtime/ttc"
)

const usage = `usage: sand [-root DIR] COMMAND

  run [-d] [FLAGS] IMAGE [ARGS...]   boot a sandbox (cold); -d detaches and prints its ID
  run -d -template IMAGE [ARGS...]   boot a native template (runtimes with copy-on-write fork)
  run -from ID [FLAGS] ARGS...       fork ID, run ARGS in the child, remove the child (warm)
  fork [-n N] [-paused] ID           clone a sandbox with its processes and memory
  exec [FLAGS] ID ARGS...            run a command in a sandbox
  pause | resume ID...               freeze into a template | thaw
  ps [-json]                         list sandboxes
  top                                live list with single-key actions (TUI)
  logs ID                            output of a detached sandbox
  rm [-a] ID...                      kill and delete sandboxes
  bench [-n N] [-c C] ...            time repeated runs; takes the arguments of run

  image import FILE|- [NAME]         import a docker save archive
  image ls | rm IMAGE
  runtime install gvisor|ttc         download a runtime and configure it
  runtime add NAME -adapter A -bin PATH [-platform P] [-- RUNTIME FLAGS]
  runtime ls | default NAME | rm NAME
  doctor                             check what this host supports

flags of run and exec: -e K=V  -w DIR  -u USER
flags of run:          -rt RUNTIME  -name NAME  -m MB  -cpus N  -pids N
`

type command func(ctx context.Context, s *sand.Sand, args []string) (int, error)

var commands = map[string]command{
	"run": cmdRun, "fork": cmdFork, "exec": cmdExec, "pause": cmdPause, "resume": cmdPause,
	"ps": cmdPs, "top": cmdTop, "logs": cmdLogs, "rm": cmdRm, "bench": cmdBench,
	"image": cmdImage, "runtime": cmdRuntime, "doctor": cmdDoctor,
}

var stdio = sand.IO{In: os.Stdin, Out: os.Stdout, Err: os.Stderr}

func main() {
	root := flag.String("root", "", "instance directory (default $SAND_ROOT, then ~/.local/share/sand)")
	flag.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	flag.Parse()
	if flag.Arg(0) == "__noop" { // child of doctor's probes
		return
	}
	run, ok := commands[flag.Arg(0)]
	if !ok {
		flag.Usage()
		os.Exit(2)
	}
	s, err := sand.Open(*root)
	if err != nil {
		fmt.Fprintln(os.Stderr, "sand:", err)
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code, err := run(ctx, s, flag.Args())
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "sand:", err)
		if code <= 0 {
			code = 1
		}
	}
	os.Exit(code)
}

// flags returns a flag set for a subcommand; args[0] is the command name.
func flags(args []string) *flag.FlagSet {
	fs := flag.NewFlagSet(args[0], flag.ExitOnError)
	fs.Usage = func() { fmt.Fprint(os.Stderr, usage); fs.PrintDefaults() }
	return fs
}

type list []string

func (l *list) String() string     { return strings.Join(*l, ",") }
func (l *list) Set(v string) error { *l = append(*l, v); return nil }

func procFlags(fs *flag.FlagSet, p *sand.Process) {
	fs.Var((*list)(&p.Env), "e", "environment variable K=V (repeatable)")
	fs.StringVar(&p.Dir, "w", "", "working directory")
	fs.StringVar(&p.User, "u", "", "user, as name or uid[:gid]")
}

// runFlags defines the flags shared by run and bench.
func runFlags(fs *flag.FlagSet) (*sand.Spec, *string) {
	spec := &sand.Spec{}
	procFlags(fs, &spec.Process)
	fs.StringVar(&spec.Runtime, "rt", "", "runtime (default: the configured default)")
	fs.StringVar(&spec.Name, "name", "", "sandbox name")
	fs.Int64Var(&spec.Limits.MemoryMB, "m", 0, "memory limit in MiB")
	fs.Float64Var(&spec.Limits.CPUs, "cpus", 0, "CPU limit, e.g. 0.5")
	fs.Int64Var(&spec.Limits.PIDs, "pids", 0, "host task limit")
	return spec, fs.String("from", "", "fork this sandbox instead of booting an image")
}

// runner turns parsed run flags into a function that performs one run.
func runner(s *sand.Sand, spec *sand.Spec, from string, rest []string) (func(context.Context, sand.IO) (int, error), error) {
	if from != "" {
		if len(rest) == 0 {
			return nil, fmt.Errorf("run -from needs a command")
		}
		p := spec.Process
		p.Args = rest
		return func(ctx context.Context, io sand.IO) (int, error) { return s.ForkExec(ctx, from, p, io) }, nil
	}
	if len(rest) == 0 {
		return nil, fmt.Errorf("run needs an image")
	}
	spec.Image, spec.Args = rest[0], rest[1:]
	return func(ctx context.Context, io sand.IO) (int, error) { return s.Run(ctx, *spec, io) }, nil
}

func cmdRun(ctx context.Context, s *sand.Sand, args []string) (int, error) {
	fs := flags(args)
	spec, from := runFlags(fs)
	detach := fs.Bool("d", false, "detach and print the sandbox ID")
	fs.BoolVar(&spec.Template, "template", false, "with -d: boot a native template; the command is its warm-up")
	fs.Parse(args[1:])
	run, err := runner(s, spec, *from, fs.Args())
	if err != nil {
		return 2, err
	}
	if spec.Template && !*detach {
		return 2, fmt.Errorf("-template needs -d")
	}
	if !*detach {
		return run(ctx, stdio)
	}
	if *from != "" {
		return 2, fmt.Errorf("-d and -from do not combine; use `sand fork`")
	}
	sb, err := s.Start(ctx, *spec)
	if err != nil {
		return 1, err
	}
	fmt.Println(sb.ID)
	return 0, nil
}

func cmdFork(ctx context.Context, s *sand.Sand, args []string) (int, error) {
	fs := flags(args)
	n := fs.Int("n", 1, "number of children")
	paused := fs.Bool("paused", false, "leave the children paused")
	fs.Parse(args[1:])
	if fs.NArg() != 1 {
		return 2, fmt.Errorf("fork needs one sandbox")
	}
	kids, err := s.Fork(ctx, fs.Arg(0), *n, *paused)
	for _, k := range kids {
		fmt.Println(k.ID)
	}
	return 0, err
}

func cmdExec(ctx context.Context, s *sand.Sand, args []string) (int, error) {
	fs := flags(args)
	var p sand.Process
	procFlags(fs, &p)
	fs.Parse(args[1:])
	if fs.NArg() < 2 {
		return 2, fmt.Errorf("exec needs a sandbox and a command")
	}
	p.Args = fs.Args()[1:]
	return s.Exec(ctx, fs.Arg(0), p, stdio)
}

func cmdPause(ctx context.Context, s *sand.Sand, args []string) (int, error) {
	op := s.Pause
	if args[0] == "resume" {
		op = s.Resume
	}
	for _, ref := range args[1:] {
		if err := op(ctx, ref); err != nil {
			return 1, err
		}
	}
	return 0, nil
}

func cmdPs(ctx context.Context, s *sand.Sand, args []string) (int, error) {
	fs := flags(args)
	asJSON := fs.Bool("json", false, "print JSON")
	fs.Parse(args[1:])
	all, err := s.List(ctx)
	if err != nil {
		return 1, err
	}
	if *asJSON {
		return 0, json.NewEncoder(os.Stdout).Encode(all)
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tNAME\tRUNTIME\tSTATE\tPARENT\tIMAGE\tAGE")
	for _, sb := range all {
		age := time.Since(sb.Created).Round(time.Second)
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", sb.ID, sb.Spec.Name, sb.Runtime, sb.State, sb.Parent, sb.Spec.Image, age)
	}
	return 0, w.Flush()
}

func cmdLogs(ctx context.Context, s *sand.Sand, args []string) (int, error) {
	if len(args) != 2 {
		return 2, fmt.Errorf("logs needs one sandbox")
	}
	return 0, s.Logs(ctx, args[1], os.Stdout)
}

func cmdRm(ctx context.Context, s *sand.Sand, args []string) (int, error) {
	fs := flags(args)
	all := fs.Bool("a", false, "remove every sandbox")
	fs.Parse(args[1:])
	refs := fs.Args()
	if *all {
		sbs, err := s.List(ctx)
		if err != nil {
			return 1, err
		}
		for _, sb := range sbs {
			refs = append(refs, sb.ID)
		}
	}
	var failed error
	for _, ref := range refs {
		if err := s.Remove(ctx, ref); err != nil {
			fmt.Fprintln(os.Stderr, "sand:", err)
			failed = fmt.Errorf("some sandboxes were not removed")
		}
	}
	return 0, failed
}

// cmdBench repeats a run and reports latency percentiles and throughput.
func cmdBench(ctx context.Context, s *sand.Sand, args []string) (int, error) {
	fs := flags(args)
	spec, from := runFlags(fs)
	n := fs.Int("n", 50, "number of runs")
	c := fs.Int("c", 4, "concurrent runs")
	fs.Parse(args[1:])
	run, err := runner(s, spec, *from, fs.Args())
	if err != nil {
		return 2, err
	}
	// Warm up: prepares the image, and shows why if runs cannot work at all.
	if code, err := run(ctx, sand.IO{Err: os.Stderr}); err != nil || code != 0 {
		return 1, fmt.Errorf("warm-up run failed with exit code %d: %v", code, err)
	}
	var (
		mu    sync.Mutex
		times []time.Duration
		fails int
		wg    sync.WaitGroup
	)
	jobs := make(chan int)
	start := time.Now()
	for range *c {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range jobs {
				t := time.Now()
				code, err := run(ctx, sand.IO{})
				d := time.Since(t)
				mu.Lock()
				if err != nil || code != 0 {
					fails++
				} else {
					times = append(times, d)
				}
				mu.Unlock()
			}
		}()
	}
	for i := 0; i < *n && ctx.Err() == nil; i++ {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	wall := time.Since(start)
	sort.Slice(times, func(i, j int) bool { return times[i] < times[j] })
	pct := func(p float64) time.Duration {
		if len(times) == 0 {
			return 0
		}
		return times[int(p*float64(len(times)-1))].Round(100 * time.Microsecond)
	}
	fmt.Printf("runs=%d ok=%d failed=%d concurrency=%d wall=%s rate=%.1f/s\n",
		*n, len(times), fails, *c, wall.Round(time.Millisecond), float64(len(times))/wall.Seconds())
	fmt.Printf("p50=%s p90=%s p99=%s max=%s\n", pct(0.5), pct(0.9), pct(0.99), pct(1))
	if fails > 0 {
		return 1, nil
	}
	return 0, nil
}

func cmdImage(ctx context.Context, s *sand.Sand, args []string) (int, error) {
	switch {
	case len(args) >= 3 && args[1] == "import":
		var src io.Reader = os.Stdin
		if args[2] != "-" {
			f, err := os.Open(args[2])
			if err != nil {
				return 1, err
			}
			defer f.Close()
			src = f
		}
		img, err := s.Import(src, strings.Join(args[3:], ""))
		if err != nil {
			return 1, err
		}
		fmt.Println(img.ID[:12], strings.Join(img.Names, " "))
	case len(args) == 2 && args[1] == "ls":
		imgs, err := s.Images()
		if err != nil {
			return 1, err
		}
		w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "ID\tNAMES")
		for _, img := range imgs {
			fmt.Fprintf(w, "%s\t%s\n", img.ID[:12], strings.Join(img.Names, " "))
		}
		return 0, w.Flush()
	case len(args) == 3 && args[1] == "rm":
		return 0, s.RemoveImage(args[2])
	default:
		return 2, fmt.Errorf("usage: sand image import FILE|- [NAME] | ls | rm IMAGE")
	}
	return 0, nil
}

func cmdRuntime(ctx context.Context, s *sand.Sand, args []string) (int, error) {
	switch {
	case len(args) == 3 && args[1] == "install":
		cfg, err := install(s, args[2])
		if err != nil {
			return 1, err
		}
		return 0, addRuntime(s, args[2], cfg)
	case len(args) >= 3 && args[1] == "add":
		fs := flags(args[1:])
		var cfg sand.RuntimeConfig
		fs.StringVar(&cfg.Adapter, "adapter", "", "adapter: "+strings.Join(sand.Adapters(), ", "))
		fs.StringVar(&cfg.Bin, "bin", "", "path of the runtime binary")
		fs.StringVar(&cfg.Platform, "platform", "", "systrap or kvm (default: auto)")
		fs.Parse(args[3:])
		cfg.Args = fs.Args()
		if cfg.Adapter == "" || cfg.Bin == "" {
			return 2, fmt.Errorf("runtime add needs -adapter and -bin")
		}
		var err error
		if cfg.Bin, err = filepath.Abs(cfg.Bin); err != nil {
			return 1, err
		}
		return 0, addRuntime(s, args[2], cfg)
	case len(args) == 3 && args[1] == "rm":
		delete(s.Config.Runtimes, args[2])
		if s.Config.Default == args[2] {
			s.Config.Default = ""
		}
		return 0, s.SaveConfig()
	case len(args) == 3 && args[1] == "default":
		if _, ok := s.Config.Runtimes[args[2]]; !ok {
			return 1, fmt.Errorf("runtime %q is not configured", args[2])
		}
		s.Config.Default = args[2]
		return 0, s.SaveConfig()
	case len(args) == 2 && args[1] == "ls":
		w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "NAME\tADAPTER\tPLATFORM\tISOLATION\tFORK\tVERSION")
		for _, name := range runtimeNames(s) {
			fmt.Fprintln(w, describe(ctx, s, name))
		}
		return 0, w.Flush()
	}
	return 2, fmt.Errorf("usage: sand runtime install NAME | add NAME ... | default NAME | rm NAME | ls")
}

func addRuntime(s *sand.Sand, name string, cfg sand.RuntimeConfig) error {
	s.Config.Runtimes[name] = cfg
	if s.Config.Default == "" {
		s.Config.Default = name
	}
	if err := s.SaveConfig(); err != nil {
		return err
	}
	fmt.Println(strings.Join(strings.Split(describe(context.Background(), s, name), "\t"), "  "))
	return nil
}

func runtimeNames(s *sand.Sand) []string {
	var names []string
	for n := range s.Config.Runtimes {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// describe renders one runtime as a tab-separated row.
func describe(ctx context.Context, s *sand.Sand, name string) string {
	label := name
	if name == s.Config.Default {
		label += "*"
	}
	adapter := s.Config.Runtimes[name].Adapter
	rt, _, err := s.Runtime(name)
	if err != nil {
		return fmt.Sprintf("%s\t%s\t-\t-\t-\terror: %v", label, adapter, err)
	}
	info, err := rt.Info(ctx)
	if err != nil {
		info.Version = "error: " + err.Error()
	}
	fork := "no"
	if _, ok := rt.(sand.Forker); ok {
		fork = "yes"
	}
	return fmt.Sprintf("%s\t%s\t%s\t%s\t%s\t%s", label, adapter, info.Platform, info.Isolation, fork, info.Version)
}

// cmdDoctor reports what this host can do, by trying it.
func cmdDoctor(ctx context.Context, s *sand.Sand, args []string) (int, error) {
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	row := func(k, v string, a ...any) { fmt.Fprintf(w, "%s\t%s\n", k, fmt.Sprintf(v, a...)) }
	probe := func(attr *syscall.SysProcAttr) error {
		c := exec.Command("/proc/self/exe", "__noop")
		c.SysProcAttr = attr
		return c.Run()
	}
	row("root", "%s", s.Root)
	if os.Getuid() == 0 {
		row("user", "root")
	} else if err := probe(&syscall.SysProcAttr{Cloneflags: syscall.CLONE_NEWUSER}); err != nil {
		row("user", "uid %d; user namespaces FAIL: %v", os.Getuid(), err)
	} else {
		row("user", "uid %d, rootless through a user namespace", os.Getuid())
	}
	host := "bare metal"
	if sand.Nested() {
		host = "virtual machine"
	}
	kvm := "usable"
	if f, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0); err != nil {
		kvm = "unavailable"
	} else {
		f.Close()
	}
	row("platform", "%s, /dev/kvm %s; auto selects %s", host, kvm, sand.AutoPlatform())

	parent, _ := sand.CgroupParent(s.Config.Cgroup)
	cg, err := sand.Cgroup(s.Config.Cgroup, "doctor", sand.Limits{MemoryMB: 64, PIDs: 64, CPUs: 1})
	if err == nil {
		err = probe(&syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: int(cg.Fd())})
		cg.Close()
		sand.CgroupRemove(s.Config.Cgroup, "doctor")
	}
	if err != nil {
		row("limits", "UNAVAILABLE at %s: %v", parent, err)
		row("", "run sand from a delegated cgroup (systemd-run --user --scope -p Delegate=yes), or set SAND_CGROUP")
	} else {
		row("limits", "memory, cpu and pids through %s", parent)
	}
	if p, err := exec.LookPath("mkfs.erofs"); err != nil {
		row("mkfs.erofs", "MISSING: the runsc adapter needs erofs-utils")
	} else {
		row("mkfs.erofs", "%s", p)
	}
	if len(s.Config.Runtimes) == 0 {
		row("runtimes", "none: run `sand runtime install gvisor`")
	}
	w.Flush()
	if len(s.Config.Runtimes) > 0 {
		fmt.Println()
		return cmdRuntime(ctx, s, []string{"runtime", "ls"})
	}
	return 0, nil
}
