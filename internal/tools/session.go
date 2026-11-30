package tools

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/pflag"

	"github.com/lovedheart/matlab-agent/internal/entities"
)

// PROVENANCE: list_available_matlabs — upstream internal/usecases/
// listavailablematlabs (installed MATLABs); extended here with registry state
// so the CLI can address sessions (s<n> replaces MCP session_id).
func listAvailableMATLABsCmd() entities.Command {
	return entities.Command{
		Name:    "list_available_matlabs",
		Summary: "List installed MATLABs and managed sessions with state",
		Flags:   func(fs *pflag.FlagSet) {},
		Run: func(ctx context.Context, d *entities.Deps, fs *pflag.FlagSet, args []string) error {
			envs, _ := d.Manager.ListEnvironments()
			sessions, err := d.Manager.List(ctx)
			if err != nil {
				return err
			}
			lines := []string{}
			for _, e := range envs {
				lines = append(lines, fmt.Sprintf("matlab %s  %s", e.Version, e.MATLABRoot))
			}
			for _, s := range sessions {
				lines = append(lines, fmt.Sprintf("s%d  %s  pid=%d  %s", s.ID, s.State, s.PID, s.StartedAt))
			}
			if len(lines) == 0 {
				lines = append(lines, "no MATLAB installations or sessions")
			}
			d.Out.Result(map[string]any{
				"available_matlabs": envs,
				"sessions":          sessions,
			}, strings.Join(lines, "\n"))
			return nil
		},
	}
}

// PROVENANCE: start_matlab_session — upstream tools/multisession/
// startmatlabsession (args: matlab_root; returns session_id, response_text,
// ver_output). Adds --starting_dir/--show_desktop parity with upstream
// LocalSessionDetails.
func startMATLABSessionCmd() entities.Command {
	return entities.Command{
		Name:    "start_matlab_session",
		Summary: "Start a new detached MATLAB session",
		Flags: func(fs *pflag.FlagSet) {
			fs.String("matlab_root", "", "MATLAB installation root (default: newest discovered)")
			fs.String("starting_dir", "", "Working folder for the new session (default: current dir)")
			fs.Bool("show_desktop", false, "Start with the MATLAB desktop (default: headless -nodesktop)")
			fs.Int("timeout", 90, "Seconds to wait for MATLAB to become ready")
		},
		Run: func(ctx context.Context, d *entities.Deps, fs *pflag.FlagSet, args []string) error {
			root, _ := fs.GetString("matlab_root")
			wd, _ := fs.GetString("starting_dir")
			if wd != "" {
				abs, err := filepath.Abs(wd)
				if err != nil {
					return err
				}
				if st, serr := os.Stat(abs); serr != nil || !st.IsDir() {
					return fmt.Errorf("%w: starting_dir %q", entities.ErrUsage, wd)
				}
				wd = abs
			}
			show, _ := fs.GetBool("show_desktop")
			to, _ := fs.GetInt("timeout")
			s, err := d.Manager.Start(ctx, entities.StartSessionRequest{
				MATLABRoot: root, WorkingDir: wd, ShowDesktop: show, TimeoutSecs: to,
			})
			if err != nil {
				return err
			}
			ver := ""
			if c, _, cerr := d.Manager.ClientFor(s.ID); cerr == nil {
				if r, e := c.Eval(ctx, entities.EvalRequest{Code: "ver"}); e == nil {
					ver = r.ConsoleOutput
				}
			}
			if s.ShowDesktop {
				annotateDesktopTitle(s.ID, s.PID)
			}
			d.Out.Result(
				map[string]any{
					"session_id":    s.ID,
					"response_text": fmt.Sprintf("MATLAB session s%d started (pid %d, port %s)", s.ID, s.PID, s.Port),
					"ver_output":    ver,
				},
				fmt.Sprintf("s%d pid=%d port=%s dir=%s", s.ID, s.PID, s.Port, s.WorkingDir))
			return nil
		},
	}
}

// annotateDesktopTitle renames the MATLAB desktop's window so several
// desktop sessions are tellable apart. R2026b renders the desktop chrome in
// a separate MATLABWindow child process (the compute process's own AWT sees
// zero frames, so there is no in-eval hook); we find that child and set its
// window names over X11/XWayland via xdotool. The UI rewrites the title on
// its own (layout/license/model events), so a detached watcher re-asserts
// the tag until the session's MATLAB exits. Best-effort: no DISPLAY, no
// xdotool, or a pure-Wayland UI degrades to a silent no-op.
func annotateDesktopTitle(id, pid int) {
	display := workingDisplay()
	if display == "" {
		return // no usable X11 display (headless or pure Wayland)
	}
	if _, err := exec.LookPath("xdotool"); err != nil {
		return
	}
	env := append(os.Environ(), "DISPLAY="+display)
	uiPID := ""
	deadline := time.Now().Add(20 * time.Second)
	for uiPID == "" && time.Now().Before(deadline) {
		if out, err := exec.Command("pgrep", "-P", strconv.Itoa(pid), "-f", "MATLABWindow").Output(); err == nil && len(bytes.TrimSpace(out)) > 0 {
			uiPID = strings.Fields(string(out))[0]
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if uiPID == "" {
		return // no desktop UI process (headless, or a UI we cannot address)
	}
	tag := fmt.Sprintf("| Connected to Agent (Session ID: %d)", id)
	unhide := `unhide() {
  w=$1
  case "$(xwininfo -id "$w" 2>/dev/null)" in
    *"Map State: IsViewable"*) ;;
    *) return ;;
  esac
  case "$(xprop -id "$w" _NET_WM_STATE 2>/dev/null)" in
    *HIDDEN*) ;;
    *) return ;;
  esac
  xdotool windowactivate "$w" 2>/dev/null
}
`
	// One synchronous pass so the title is right when `start` returns...
	assertTitle(env, uiPID, tag)
	unhidePass(env, uiPID, tag)
	// ...then a detached loop that keeps the title and un-minimizes the
	// window (an XWayland/GNOME race can leave a freshly mapped window in
	// _NET_WM_STATE_HIDDEN, which renders WITHOUT the WM titlebar — the tag
	// is then technically set but invisible): the desktop rewrites its own
	// title, and this process (mat) is about to exit.
	// Base title = everything before the first " | " (both old and new tag
	// formats appended after one).
	script := fmt.Sprintf(`%stag=%q
while kill -0 %d 2>/dev/null; do
  for w in $(xdotool search --pid %s 2>/dev/null); do
    n=$(xdotool getwindowname "$w" 2>/dev/null) || continue
    case "$n" in
      *"Connected to Agent"*) unhide "$w" ;;
      MATLAB*) xdotool set_window --name "${n%% | *} $tag" "$w" 2>/dev/null ;;
    esac
  done
  sleep 5
done`, unhide, tag, pid, uiPID)
	cmd := exec.Command("sh", "-c", script)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Env = env
	cmd.Stdout, cmd.Stderr, cmd.Stdin = nil, nil, nil
	_ = cmd.Start() // orphaned by design; reaped when it exits with MATLAB
}

// workingDisplay returns an X11 DISPLAY that xdotool can actually open —
// desktop environments export values (e.g. the Wayland socket name) that
// XClient apps reject. Empty when none works.
func workingDisplay() string {
	seen := map[string]bool{}
	for _, d := range []string{os.Getenv("DISPLAY"), ":0", ":1"} {
		if d == "" || seen[d] {
			continue
		}
		seen[d] = true
		cmd := exec.Command("xdotool", "getdisplaygeometry")
		cmd.Env = append(os.Environ(), "DISPLAY="+d)
		if err := cmd.Run(); err == nil {
			return d
		}
	}
	return ""
}

// assertTitle tags every MATLAB-titled window of the UI process that does
// not yet carry the tag; a previously appended tag (" | ...") is replaced,
// never doubled.
func assertTitle(env []string, uiPID, tag string) {
	out, err := envRun(env, "xdotool", "search", "--pid", uiPID)
	if err != nil {
		return
	}
	for _, w := range strings.Fields(string(out)) {
		name, err := envRun(env, "xdotool", "getwindowname", w)
		if err != nil {
			continue
		}
		n := strings.TrimRight(string(name), "\n")
		if strings.Contains(n, "Connected to Agent") {
			continue
		}
		base := n
		if i := strings.Index(n, " | "); i >= 0 {
			base = strings.TrimRight(n[:i], " ") // older "| Session ID:" tag
		} else if !strings.HasPrefix(n, "MATLAB") {
			continue
		}
		_ = envCmd(env, "xdotool", "set_window", "--name", base+" "+tag, w).Run()
	}
}

// unhidePass clears the minimized/hidden window-manager state that XWayland
// or GNOME can leave on a freshly mapped MATLAB window (renders it without a
// titlebar). Bounded: the state can arrive after mapping, so keep polling
// while visible tagged windows report HIDDEN.
func unhidePass(env []string, uiPID, tag string) {
	deadline := time.Now().Add(8 * time.Second)
	for {
		out, err := envRun(env, "xdotool", "search", "--pid", uiPID)
		if err != nil {
			return
		}
		hidden := false
		for _, w := range strings.Fields(string(out)) {
			name, err := envRun(env, "xdotool", "getwindowname", w)
			if err != nil || !strings.Contains(string(name), "Connected to Agent") {
				continue
			}
			info, _ := envRun(env, "xwininfo", "-id", w)
			state, _ := envRun(env, "xprop", "-id", w, "_NET_WM_STATE")
			if strings.Contains(string(info), "Map State: IsViewable") && strings.Contains(string(state), "HIDDEN") {
				_ = envCmd(env, "xdotool", "windowactivate", w).Run()
				hidden = true
			}
		}
		if !hidden || time.Now().After(deadline) {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func envRun(env []string, name string, args ...string) ([]byte, error) {
	cmd := exec.Command(name, args...)
	cmd.Env = env
	return cmd.Output()
}

func envCmd(env []string, name string, args ...string) *exec.Cmd {
	cmd := exec.Command(name, args...)
	cmd.Env = env
	return cmd
}

// PROVENANCE: stop_matlab_session — upstream tools/multisession/
// stopmatlabsession (args: session_id).
func stopMATLABSessionCmd() entities.Command {
	return entities.Command{
		Name:    "stop_matlab_session",
		Summary: "Stop a MATLAB session (positional: s<n>)",
		Flags:   func(fs *pflag.FlagSet) {},
		Run: func(ctx context.Context, d *entities.Deps, fs *pflag.FlagSet, args []string) error {
			if len(args) != 1 {
				return fmt.Errorf("%w: usage: mat stop_matlab_session <s<n>>", entities.ErrUsage)
			}
			id, err := d.Manager.ResolveSessionID(args[0])
			if err != nil {
				return err
			}
			start := time.Now()
			if err := d.Manager.Stop(ctx, id); err != nil {
				return err
			}
			d.Out.Result(
				map[string]any{"response_text": fmt.Sprintf("MATLAB session s%d stopped", id)},
				fmt.Sprintf("s%d stopped in %.1fs", id, time.Since(start).Seconds()))
			return nil
		},
	}
}
