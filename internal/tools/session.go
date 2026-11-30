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
// window names over X11/XWayland via xdotool. Best-effort: no DISPLAY, no
// xdotool, or a pure-Wayland UI degrades to a silent no-op.
func annotateDesktopTitle(id, pid int) {
	if os.Getenv("DISPLAY") == "" {
		return
	}
	if _, err := exec.LookPath("xdotool"); err != nil {
		return
	}
	deadline := time.Now().Add(20 * time.Second)
	child := ""
	for child == "" && time.Now().Before(deadline) {
		if out, err := exec.Command("pgrep", "-P", strconv.Itoa(pid), "-f", "MATLABWindow").Output(); err == nil && len(bytes.TrimSpace(out)) > 0 {
			child = strings.Fields(string(out))[0]
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if child == "" {
		return // no desktop UI process (e.g. headless, or Wayland-native UI)
	}
	tag := fmt.Sprintf("  |  Session ID: s%d", id)
	for time.Now().Before(deadline) {
		out, err := exec.Command("xdotool", "search", "--pid", child, "--name", "^MATLAB").Output()
		if err == nil && strings.TrimSpace(string(out)) != "" {
			for _, w := range strings.Fields(string(out)) {
				name, err := exec.Command("xdotool", "getwindowname", w).Output()
				if err != nil || strings.Contains(string(name), "Session ID:") {
					continue
				}
				_ = exec.Command("xdotool", "set_window", "--name", strings.TrimSpace(string(name))+tag, w).Run()
			}
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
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
