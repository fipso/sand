package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"github.com/fipso/sand"
)

func ioctl(fd int, req uintptr, arg unsafe.Pointer) error {
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), req, uintptr(arg)); e != 0 {
		return e
	}
	return nil
}

// cmdTop is the TUI: a live sandbox list with single-key actions.
func cmdTop(ctx context.Context, s *sand.Sand, args []string) (int, error) {
	fd := int(os.Stdin.Fd())
	var old syscall.Termios
	if err := ioctl(fd, syscall.TCGETS, unsafe.Pointer(&old)); err != nil {
		return 1, fmt.Errorf("top needs a terminal")
	}
	raw := old // keys arrive unbuffered and unechoed; Ctrl-C still signals
	raw.Lflag &^= syscall.ECHO | syscall.ICANON
	ioctl(fd, syscall.TCSETS, unsafe.Pointer(&raw))
	fmt.Print("\x1b[?1049h\x1b[?25l") // alternate screen, no cursor
	defer func() {
		fmt.Print("\x1b[?25h\x1b[?1049l")
		ioctl(fd, syscall.TCSETS, unsafe.Pointer(&old))
	}()
	keys := make(chan byte)
	go func() {
		b := make([]byte, 1)
		for {
			if n, err := os.Stdin.Read(b); n != 1 || err != nil {
				return
			}
			keys <- b[0]
		}
	}()

	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	sel, top, msg, esc := 0, 0, "", false
	for {
		all, err := s.List(ctx)
		if err != nil {
			return 1, err
		}
		var ws struct{ Row, Col, X, Y uint16 }
		if ioctl(1, syscall.TIOCGWINSZ, unsafe.Pointer(&ws)) != nil || ws.Row < 5 {
			ws.Row, ws.Col = 24, 80
		}
		rows := int(ws.Row) - 3
		sel = max(0, min(sel, len(all)-1))
		top = max(min(top, sel), sel-rows+1) // keep the selection on screen
		var b strings.Builder
		line := func(format string, a ...any) {
			text := fmt.Sprintf(format, a...)
			fmt.Fprintf(&b, "%.*s\x1b[K\r\n", int(ws.Col), text)
		}
		b.WriteString("\x1b[H")
		line("sand %s   %d sandboxes", s.Root, len(all))
		line("%-13s %-12s %-8s %-8s %-13s %-22s %s", "ID", "NAME", "RUNTIME", "STATE", "PARENT", "IMAGE", "AGE")
		for i := top; i < len(all) && i < top+rows; i++ {
			sb := all[i]
			if i == sel {
				b.WriteString("\x1b[7m")
			}
			line("%-13s %-12s %-8s %-8s %-13s %-22s %s\x1b[0m", sb.ID, sb.Spec.Name, sb.Runtime, sb.State, sb.Parent,
				sb.Spec.Image, time.Since(sb.Created).Round(time.Second))
		}
		fmt.Fprintf(&b, "\x1b[J\x1b[%d;1H%.*s\x1b[K", ws.Row, int(ws.Col), "j/k move  p pause/resume  f fork  d delete  q quit   "+msg)
		os.Stdout.WriteString(b.String())

		select {
		case <-ctx.Done():
			return 0, nil
		case <-tick.C:
			continue
		case k := <-keys:
			if esc && k != '[' { // arrow keys send ESC [ A or ESC [ B
				k, esc = map[byte]byte{'A': 'k', 'B': 'j'}[k], false
			}
			msg, err = "", nil
			var cur *sand.Sandbox
			if len(all) > 0 {
				cur = all[sel]
			}
			switch {
			case k == 'q':
				return 0, nil
			case k == 0x1b:
				esc = true
			case k == 'j':
				sel++
			case k == 'k':
				sel--
			case cur == nil:
			case k == 'p' && cur.State == sand.Paused:
				err = s.Resume(ctx, cur.ID)
			case k == 'p':
				err = s.Pause(ctx, cur.ID)
			case k == 'f':
				_, err = s.Fork(ctx, cur.ID, 1, false)
			case k == 'd':
				err = s.Remove(ctx, cur.ID)
			}
			if err != nil {
				msg = err.Error()
			}
		}
	}
}
