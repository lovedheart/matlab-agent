package tools

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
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
			if show {
				// MATLAB inherits DISPLAY; an unusable value (Wayland
				// socket name, wedged server) makes it fall back to an
				// invisible self-hosted Xvfb. Point it at a display the
				// user can actually see when one is reachable.
				if d, a := workingDisplay(ctx); d != "" {
					if d != os.Getenv("DISPLAY") {
						_ = os.Setenv("DISPLAY", d)
					}
					if a != "" && a != "/dev/null" && a != os.Getenv("XAUTHORITY") {
						_ = os.Setenv("XAUTHORITY", a)
					}
				}
			}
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
				annotateDesktopTitle(ctx, s)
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

// annotateDesktopTitle tags a desktop session's windows (" | Connected to
// Agent (Session ID: N)") so several are tellable apart. R2026b renders the
// desktop chrome in a separate MATLABWindow child and model/figure windows
// in a catapult MATLAB sibling (the compute process's AWT sees zero frames,
// so there is no in-eval hook); we rename their X windows out-of-band. A
// detached watcher re-asserts titles for the session's lifetime (MATLAB
// retitles its own windows and new ones appear later). Everything here is
// best-effort and ctx-bounded: no usable DISPLAY, missing tools, or a wedged
// X server degrade to a no-op and must never hang or break start.
func annotateDesktopTitle(ctx context.Context, s entities.Session) {
	id, pid := s.ID, s.PID
	actx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for _, tool := range []string{"xdotool", "xprop", "xwininfo", "pgrep", "timeout"} {
		if _, err := exec.LookPath(tool); err != nil {
			fmt.Fprintf(os.Stderr, "mat: desktop title annotation skipped: %s not found\n", tool)
			return
		}
	}
	// Prefer the session's self-hosted X server (MATLAB spawns Xvfb+fluxbox
	// when it cannot open the inherited DISPLAY); else a user-visible one.
	private := false
	auth := "/dev/null"
	display := privateDisplay(actx, pid)
	if display == "" {
		display, auth = workingDisplay(actx)
	} else {
		private = true
	}
	if display == "" {
		return // no usable X11 display (headless, pure Wayland, or wedged)
	}
	env := displayEnv(display, auth)
	uiPID := ""
	// Gate on a live MATLABWindow child so headless/no-UI sessions exit early
	// — bounded at 10 s. On a private display the tree starts empty (the
	// desktop UI is still starting); the watcher catches windows as MATLAB
	// maps them, so skip the gate there.
	dctx, dcancel := context.WithTimeout(actx, 10*time.Second)
	for !private && dctx.Err() == nil && uiPID == "" {
		if out, err := envRun(dctx, env, "pgrep", "-P", strconv.Itoa(pid), "-f", "MATLABWindow"); err == nil && len(bytes.TrimSpace(out)) > 0 {
			uiPID = strings.Fields(string(out))[0]
			break
		}
		select {
		case <-dctx.Done():
		case <-time.After(500 * time.Millisecond):
		}
	}
	dcancel()
	if uiPID == "" && !private {
		return // no desktop UI process (headless, or a UI we cannot address)
	}
	tag := fmt.Sprintf("%s (Session ID: %d)", tagMarker, id)
	// One synchronous pass so the title is right when `start` returns...
	pids := windowPIDs(pid)
	assertTitle(actx, env, pids, tag)
	// An XWayland/GNOME race can leave a freshly mapped window minimized
	// (renders without a titlebar). Clear it here only — the watcher must
	// never activate windows, or a user-minimized window becomes
	// un-minimizable (focus stealing every cycle). Bounded: a WM that
	// ignores windowactivate must not stall `start` on the full budget.
	uctx, ucancel := context.WithTimeout(actx, 8*time.Second)
	unhidePass(uctx, env, pids)
	ucancel()
	// GNOME draws no titlebar for maximized windows, so a maximized restore
	// hides the tag entirely; start every desktop windowed. (Deliberately
	// discards a saved maximized state.)
	unmaximize(actx, env, pids)
	// ...then a detached loop: MATLAB rewrites its own titles and new
	// figure/model/app windows appear later, while this process (mat) is
	// about to exit. Every 5 s it re-walks the session's process tree
	// (compute pid + descendants 2 levels, capped) and re-tags windows whose
	// title is not exactly the expected one — replacing stale or foreign
	// session tags, never doubling. X clients run under `timeout` so a
	// wedged display cannot strand the loop past its own exit check; it
	// also exits when the guarded pid dies or stops being MATLAB (pid
	// reuse), or after 12 h.
	script := fmt.Sprintf(`%s (Session ID: %d)
tag=%q
base_of() {
  b=$1
  case $b in *' | Connected to Agent (Session ID: '*) b=${b%%" | Connected to Agent (Session ID: "*} ;; esac
  case $b in *'  |  Session ID: s'*) b=${b%%"  |  Session ID: s"*} ;; esac
  printf %%s "$b"
}
start=$(date +%%s)
while kill -0 %d 2>/dev/null && [ "$(cat /proc/%d/comm 2>/dev/null)" = MATLAB ]; do
  [ $(( $(date +%%s) - start )) -gt 43200 ] && exit 0
  kids=%d
  pids=$(for p in $kids; do pgrep -P $p 2>/dev/null; done; echo $kids | tr ' ' '\n')
  i=0
  while [ $i -lt 2 ]; do
    nk=$(for p in $(printf '%%s\n' $pids | sort -u); do pgrep -P $p 2>/dev/null; done)
    [ -z "$nk" ] && break
    pids="$pids $nk"
    i=$((i+1))
  done
  for p in $(printf '%%s\n' $pids | sort -u | head -48); do
    for w in $(timeout 2 xdotool search --pid $p 2>/dev/null); do
      n=$(timeout 2 xdotool getwindowname "$w" 2>/dev/null) || continue
      case $n in ""|*"Qt NET_WM User Time"*) continue ;; esac
      timeout 2 xwininfo -id "$w" 2>/dev/null | grep -q "Map State: IsViewable" || continue
      timeout 2 xprop -id "$w" WM_CLASS 2>/dev/null | grep -qi MATLAB || continue
      b=$(base_of "$n")
      [ -z "$b" ] && continue
      [ "$n" = "$b $tag" ] && continue
      timeout 2 xprop -id "$w" -f _NET_WM_NAME 8u -set _NET_WM_NAME "$b $tag" 2>/dev/null
      timeout 2 xprop -id "$w" -f WM_NAME 8s -set WM_NAME "$b $tag" 2>/dev/null
    done
  done
  sleep 5
done`, watcherSentinel, id, tag, pid, pid, pid)
	cmd := exec.Command("sh", "-c", script)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Env = env
	cmd.Stdout, cmd.Stderr, cmd.Stdin = nil, nil, nil
	if err := cmd.Start(); err == nil && s.Dir != "" {
		// Record the watcher pid so `stop` can kill exactly this process.
		_ = os.WriteFile(filepath.Join(s.Dir, watcherPIDFile), []byte(strconv.Itoa(cmd.Process.Pid)), 0o600)
	}
}

// watcherSentinel is the first script line of the title watcher, matching
// which is how `stop` finds an orphaned watcher without pkill -f false
// positives on unrelated shells that merely mention the tag.
const (
	watcherSentinel = "# mat-desktop-watcher"
	watcherPIDFile  = "title-watcher.pid"
)

// procIsWatcher reports whether pid's own cmdline carries the watcher
// script: one argv element starting with the sentinel AND naming the
// session id. Contains-style matching over the joined cmdline is unsafe —
// separate args (a grep pattern, an editor buffer) can each contribute one
// string without the process being the watcher.
func procIsWatcher(pid int, sentinel, sid string) bool {
	cb, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline")
	if err != nil {
		return false
	}
	for _, arg := range strings.Split(string(cb), "\x00") {
		if strings.HasPrefix(arg, sentinel) && strings.Contains(arg, sid) {
			return true
		}
	}
	return false
}

// procPGID reads a process's real process group from /proc/<pid>/stat.
// comm (field 2) is parenthesized and may itself contain parens or spaces,
// so everything after the LAST ") " is fixed-field: state ppid pgrp.
func procPGID(pid int) int {
	st, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0
	}
	c := strings.LastIndex(string(st), ") ")
	if c < 0 {
		return 0
	}
	if f := strings.Fields(string(st)[c+2:]); len(f) > 2 {
		pg, _ := strconv.Atoi(f[2])
		return pg
	}
	return 0
}

// tagMarker identifies titles this CLI owns; the full tag is
// "<tagMarker> (Session ID: <n>)".
const tagMarker = "| Connected to Agent"

// StopDesktopTitles strips "(Session ID: n)" window titles and kills the
// title watcher when a desktop session ends. Assign to
// session.Manager.PreStopCleanup so it runs while the session row — the
// id-ownership proof — still exists.
func StopDesktopTitles(ctx context.Context, id int, dir string) {
	clearDesktopTitles(ctx, id, dir)
}

// clearDesktopTitles strips this session's title tags and kills its (possibly
// orphaned) title watcher on stop, so no tag outlives the session. Windows
// are matched by title, not pid: MATLABWindow children can outlive the
// compute process and get reparented out of the session tree. The watcher is
// killed by recorded pid, with an anchored sentinel pkill as fallback for
// watchers started by an older binary.
func clearDesktopTitles(ctx context.Context, id int, dir string) {
	actx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if dir != "" {
		pf := filepath.Join(dir, watcherPIDFile)
		if b, err := os.ReadFile(pf); err == nil {
			if wpid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && wpid > 0 {
				// Stale pidfiles survive session-dir reuse (ids recycle
				// once a row is removed, Remove leaves no dir now but
				// crashes can): only kill a process that is
				// verifiably THIS session's watcher.
				if procIsWatcher(wpid, watcherSentinel, fmt.Sprintf("(Session ID: %d)", id)) {
					// Group-kill (watcher is its setsid'd leader, so its
					// pgid is its pid) so in-flight `timeout ... xprop`
					// children cannot tag windows after the strip below.
					// Only trust the group kill while pgid == wpid — a
					// reused pid would not be a group leader.
					if procPGID(wpid) == wpid {
						_ = syscall.Kill(-wpid, syscall.SIGKILL)
					} else {
						_ = syscall.Kill(wpid, syscall.SIGKILL)
					}
				}
			}
			_ = os.Remove(pf)
		}
	}
	d, a := workingDisplay(actx)
	if d == "" {
		return
	}
	env := displayEnv(d, a)
	envDo(actx, env, "pkill", "-f", fmt.Sprintf(`^sh -c %s \(Session ID: %d\)`, watcherSentinel, id))
	out, err := envRun(actx, env, "xdotool", "search", "--name", fmt.Sprintf(`Connected to Agent \(Session ID: %d\)`, id))
	if err != nil {
		return
	}
	for _, w := range strings.Fields(string(out)) {
		name, err := envRun(actx, env, "xdotool", "getwindowname", w)
		n := strings.TrimSpace(string(name))
		if err != nil {
			continue
		}
		if base := stripTag(n); base != n && base != "" {
			setTitle(actx, env, w, base)
		}
	}
}

// stripTag removes a tag this CLI appended (current or first-generation
// format); it never touches other " | " content (e.g. "model.slx | Draft").
func stripTag(n string) string {
	if i := strings.LastIndex(n, tagMarker+" (Session ID: "); i >= 0 {
		return strings.TrimRight(n[:i], " ")
	}
	if i := strings.LastIndex(n, "  |  Session ID: s"); i >= 0 {
		return strings.TrimRight(n[:i], " ")
	}
	return n
}

// displayEnv returns the process environment with DISPLAY set to d and
// XAUTHORITY set to auth. Simply appending is wrong: with a pre-existing
// (even empty) entry, glibc's getenv returns the first match and X clients
// see "(null)".
func displayEnv(d, auth string) []string {
	env := make([]string, 0, len(os.Environ())+2)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "DISPLAY=") && !strings.HasPrefix(kv, "XAUTHORITY=") {
			env = append(env, kv)
		}
	}
	return append(env, "DISPLAY="+d, "XAUTHORITY="+auth)
}

// authCandidates lists X authority files worth probing, most-likely first:
// the inherited one, GNOME/Xwayland's per-login cookies under
// $XDG_RUNTIME_DIR (newest first — a GNOME restart mints a fresh one and
// stale files yield "Invalid MIT-MAGIC-COOKIE-1 key"), then the default.
// "/dev/null" (no auth) leads, for servers without access control.
func authCandidates() []string {
	out := []string{"/dev/null"}
	seen := map[string]bool{}
	add := func(a string) {
		if a == "" || seen[a] {
			return
		}
		seen[a] = true
		out = append(out, a)
	}
	add(os.Getenv("XAUTHORITY"))
	if rt := os.Getenv("XDG_RUNTIME_DIR"); rt != "" && filepath.IsAbs(rt) { // never Glob in CWD
		if g, err := filepath.Glob(filepath.Join(rt, ".mutter-Xwaylandauth.*")); err == nil {
			sort.Slice(g, func(i, j int) bool { return fileMTime(g[i]).After(fileMTime(g[j])) })
			for i, a := range g {
				if i >= 4 {
					break // a long list of stale cookies must not stretch the probe
				}
				add(a)
			}
		}
	}
	if h, err := os.UserHomeDir(); err == nil {
		add(filepath.Join(h, ".Xauthority"))
	}
	return out
}

func fileMTime(p string) time.Time {
	st, err := os.Stat(p)
	if err != nil {
		return time.Time{}
	}
	return st.ModTime()
}

// workingDisplay finds an X11 DISPLAY + XAUTHORITY pair an X client can
// actually open (desktop environments export values X clients reject, and a
// restarted display server's old cookie no longer authenticates). Result is
// cached per process; "" means no usable X11 (headless, pure Wayland, wedged).
var (
	wdOnce    sync.Once
	wdDisplay string
	wdAuth    string
)

func workingDisplay(ctx context.Context) (string, string) {
	wdOnce.Do(func() {
		// One overall cap: per-call 2 s probes times displays times auths
		// could otherwise stall `start` for tens of seconds on wedged
		// servers or stale cookies.
		pctx, pcancel := context.WithTimeout(ctx, 6*time.Second)
		defer pcancel()
		auths := authCandidates()
		seen := map[string]bool{}
		for _, d := range []string{os.Getenv("DISPLAY"), ":0", ":1"} {
			if d == "" || seen[d] {
				continue
			}
			seen[d] = true
			for _, a := range auths {
				if pctx.Err() != nil {
					return
				}
				cctx, cancel := context.WithTimeout(pctx, 2*time.Second)
				cmd := exec.CommandContext(cctx, "xdotool", "getdisplaygeometry")
				cmd.Env = displayEnv(d, a)
				err := cmd.Run()
				cancel()
				if err == nil {
					wdDisplay, wdAuth = d, a
					return
				}
			}
		}
	})
	return wdDisplay, wdAuth
}

// privateDisplay finds a session's self-hosted X server: when MATLAB cannot
// open the inherited DISPLAY it spawns its own Xvfb (+fluxbox) and renders
// there, invisible to the user. Returns its ":NNNN" if X clients can reach
// it, "" otherwise.
func privateDisplay(ctx context.Context, pid int) string {
	for _, p := range windowPIDs(pid) {
		b, err := os.ReadFile("/proc/" + p + "/cmdline")
		if err != nil {
			continue
		}
		args := strings.Split(string(b), "\x00")
		if len(args) == 0 || filepath.Base(args[0]) != "Xvfb" {
			continue
		}
		for _, a := range args[1:] {
			if !strings.HasPrefix(a, ":") {
				continue
			}
			dctx, cancel := context.WithTimeout(ctx, 2*time.Second)
			c := exec.CommandContext(dctx, "xdotool", "getdisplaygeometry")
			c.Env = displayEnv(a, "/dev/null")
			err := c.Run()
			cancel()
			if err == nil {
				return a
			}
		}
	}
	return ""
}

// windowPIDs lists the compute pid plus its descendants two levels down,
// capped — the desktop (MATLABWindow), figure/model windows (catapult MATLAB
// child) and any future UI helper all own X windows from different
// processes.
func windowPIDs(root int) []string {
	pids := []string{strconv.Itoa(root)}
	frontier := pids
	for depth := 0; depth < 2 && len(frontier) > 0 && len(pids) < 48; depth++ {
		var next []string
		for _, p := range frontier {
			out, err := exec.Command("pgrep", "-P", p).Output()
			if err != nil {
				continue
			}
			for _, c := range strings.Fields(string(out)) {
				if len(pids)+len(next) >= 48 {
					break
				}
				next = append(next, c)
			}
		}
		pids = append(pids, next...)
		frontier = next
	}
	return pids
}

// assertTitle ensures every mapped MATLAB window of the given processes
// carries exactly this session's tag (figures, Simulink models, apps, the
// desktop), correcting stale or foreign session ids. Renaming goes through
// xprop, NOT xdotool: Mutter reads the title from _NET_WM_NAME typed
// UTF8_STRING, and xdotool's WM_NAME-only (or wrongly typed) rename leaves
// an empty titlebar.
func assertTitle(ctx context.Context, env []string, pids []string, tag string) {
	for _, p := range pids {
		out, err := envRun(ctx, env, "xdotool", "search", "--pid", p)
		if err != nil {
			continue
		}
		for _, w := range strings.Fields(string(out)) {
			name, err := envRun(ctx, env, "xdotool", "getwindowname", w)
			if err != nil {
				continue
			}
			n := strings.TrimSpace(string(name))
			if n == "" || strings.Contains(n, "Qt NET_WM User Time") {
				continue
			}
			if info, _ := envRun(ctx, env, "xwininfo", "-id", w); !strings.Contains(string(info), "Map State: IsViewable") {
				continue
			}
			// Only MATLAB's own windows: don't tag third-party GUIs the
			// session happens to launch.
			if class, _ := envRun(ctx, env, "xprop", "-id", w, "WM_CLASS"); !strings.Contains(strings.ToLower(string(class)), "matlab") {
				continue
			}
			base := stripTag(n)
			if base == "" || base+" "+tag == n {
				continue
			}
			setTitle(ctx, env, w, base+" "+tag)
		}
	}
}

// setTitle writes the window title the way EWMH wants it: _NET_WM_NAME as
// UTF8_STRING plus WM_NAME (COMPOUND_TEXT), both via xprop.
func setTitle(ctx context.Context, env []string, w, title string) {
	envDo(ctx, env, "xprop", "-id", w, "-f", "_NET_WM_NAME", "8u", "-set", "_NET_WM_NAME", title)
	envDo(ctx, env, "xprop", "-id", w, "-f", "WM_NAME", "8s", "-set", "WM_NAME", title)
}

// unhidePass clears the minimized/hidden window-manager state that XWayland
// or GNOME can leave on a freshly mapped MATLAB window (renders it without a
// titlebar). Only used synchronously at start; the watcher must not
// re-activate (focus stealing). Bounded by ctx.
func unhidePass(ctx context.Context, env []string, pids []string) {
	for ctx.Err() == nil {
		hidden := false
		for _, p := range pids {
			out, err := envRun(ctx, env, "xdotool", "search", "--pid", p)
			if err != nil {
				continue
			}
			for _, w := range strings.Fields(string(out)) {
				name, err := envRun(ctx, env, "xdotool", "getwindowname", w)
				if err != nil || !strings.Contains(string(name), tagMarker) {
					continue
				}
				info, _ := envRun(ctx, env, "xwininfo", "-id", w)
				state, _ := envRun(ctx, env, "xprop", "-id", w, "_NET_WM_STATE")
				if strings.Contains(string(info), "Map State: IsViewable") && strings.Contains(string(state), "HIDDEN") {
					envDo(ctx, env, "xdotool", "windowactivate", w)
					hidden = true
				}
			}
		}
		if !hidden {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// unmaximize asks the window manager (EWMH _NET_WM_STATE client message) to
// un-maximize the given processes' visible windows — GNOME hides the
// titlebar of maximized windows entirely, so the tag would be set but
// unrenderable. Needs the tiny wm_state helper (compiled once into the user
// cache dir); silently skipped without a C compiler.
func unmaximize(ctx context.Context, env []string, pids []string) {
	helper := wmStateHelper(ctx)
	if helper == "" {
		return
	}
	for _, p := range pids {
		out, err := envRun(ctx, env, "xdotool", "search", "--pid", p)
		if err != nil {
			continue
		}
		for _, w := range strings.Fields(string(out)) {
			info, _ := envRun(ctx, env, "xwininfo", "-id", w)
			if !strings.Contains(string(info), "Map State: IsViewable") {
				continue
			}
			state, _ := envRun(ctx, env, "xprop", "-id", w, "_NET_WM_STATE")
			if !strings.Contains(string(state), "MAXIMIZED") {
				continue
			}
			envDo(ctx, env, helper, w, "remove", "_NET_WM_STATE_MAXIMIZED_HORZ", "_NET_WM_STATE_MAXIMIZED_VERT")
		}
	}
}

const wmStateC = `/* usage: wm_state <winid> <add|remove> <ATOM>... — EWMH _NET_WM_STATE sender */
#include <X11/Xlib.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
int main(int argc, char **argv) {
  Display *d = XOpenDisplay(NULL);
  if (!d || argc < 4) { fprintf(stderr, "usage: wm_state <win> <add|remove> <atom>...\n"); return 1; }
  Window w = (Window)strtoul(argv[1], NULL, 0);
  int remove = strcmp(argv[2], "remove") == 0;
  Atom ns = XInternAtom(d, "_NET_WM_STATE", False);
  for (int i = 3; i < argc; i++) {
    XEvent e = {0};
    e.xclient.type = ClientMessage;
    e.xclient.window = w;
    e.xclient.message_type = ns;
    e.xclient.format = 32;
    e.xclient.data.l[0] = remove ? 0 : 1;
    e.xclient.data.l[1] = XInternAtom(d, argv[i], False);
    e.xclient.data.l[3] = 1;
    XSendEvent(d, DefaultRootWindow(d), False, SubstructureRedirectMask | SubstructureNotifyMask, &e);
  }
  XFlush(d); XCloseDisplay(d); return 0;
}`

// wmStateHelper compiles the EWMH sender once into the user cache dir and
// returns its path ("" if impossible). Compilation is atomic (temp file +
// rename, like the rename itself) so a concurrent start can never exec a
// partially written binary, and failure is remembered so a machine without a
// C compiler does not retry on every start.
func wmStateHelper(ctx context.Context) string {
	dir, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	dir = filepath.Join(dir, "matlab-agent")
	bin := filepath.Join(dir, "wm_state")
	if st, err := os.Stat(bin); err == nil && st.Mode().IsRegular() && st.Size() > 1024 && st.Mode().Perm()&0o111 != 0 {
		return bin
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return ""
	}
	// A remembered failure suppresses retries — but only genuine "no
	// compiler here" outcomes, and it expires: a build environment can gain
	// gcc, and a transient failure (killed by the caller's deadline) must
	// not disable unmaximize forever.
	if st, err := os.Stat(filepath.Join(dir, "wm_state.failed")); err == nil && time.Since(st.ModTime()) < 24*time.Hour {
		return ""
	}
	// PATH-relative outcome: short TTL by design (see writer below).
	if st, err := os.Stat(filepath.Join(dir, "wm_state.nocc")); err == nil && time.Since(st.ModTime()) < 10*time.Minute {
		return ""
	}
	_ = os.Remove(filepath.Join(dir, "wm_state.failed"))
	// GC leftovers of killed compiles; only stale ones, so a concurrent
	// start's in-flight temps (seconds old) are never yanked.
	if old, gerr := filepath.Glob(filepath.Join(dir, "wm_state-*")); gerr == nil {
		for _, f := range old {
			if fi, serr := os.Stat(f); serr == nil && time.Since(fi.ModTime()) > time.Hour {
				_ = os.Remove(f)
			}
		}
	}
	_ = os.Remove(filepath.Join(dir, "wm_state.c")) // pre-unique-temp legacy name
	// Unique source path too: two concurrent starts must not let one
	// compiler read the .c while the other rewrites it.
	sf, err := os.CreateTemp(dir, "wm_state-*.c")
	if err != nil {
		return ""
	}
	src := sf.Name()
	if _, err := sf.WriteString(wmStateC); err != nil {
		sf.Close()
		os.Remove(src)
		return ""
	}
	_ = sf.Close()
	var realFailure, noCompiler bool = false, true
	for _, cc := range []string{"cc", "gcc", "clang"} {
		if _, err := exec.LookPath(cc); err != nil {
			continue
		}
		noCompiler = false
		// Per-process unique temp: two concurrent starts must not feed the
		// same path to their compilers.
		out, terr := os.CreateTemp(dir, "wm_state-*")
		if terr != nil {
			continue
		}
		tmp := out.Name()
		_ = out.Close()
		cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		c := exec.CommandContext(cctx, cc, "-O2", "-o", tmp, src, "-lX11")
		err := c.Run()
		cancel()
		ee, ran := err.(*exec.ExitError)
		if err == nil {
			if err := os.Chmod(tmp, 0o755); err == nil && os.Rename(tmp, bin) == nil {
				_ = os.Remove(src)
				return bin
			}
		} else if ran && ee.ExitCode() != -1 { // compiler ran and genuinely failed (missing X headers)
			realFailure = true
		}
		_ = os.Remove(tmp)
	}
	_ = os.Remove(src)
	// Remember outcomes with the right lifetime. "Compiler ran and failed"
	// (missing X headers) is a durable property of this machine: 24 h.
	// "No compiler visible" is only a property of THIS process's PATH — a
	// systemd/CI run with a stripped PATH must not silence the desktop
	// unmaximize pass on a machine that has gcc, so that marker expires in
	// minutes. A ctx-killed probe is transient and latches nothing.
	if realFailure && ctx.Err() == nil {
		_ = os.WriteFile(filepath.Join(dir, "wm_state.failed"), []byte("wm_state compile failed\n"), 0o600)
	}
	if noCompiler && ctx.Err() == nil {
		_ = os.WriteFile(filepath.Join(dir, "wm_state.nocc"), []byte("no compiler on PATH\n"), 0o600)
	}
	return ""
}

func envRun(ctx context.Context, env []string, name string, args ...string) ([]byte, error) {
	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cctx, name, args...)
	cmd.Env = env
	return cmd.Output()
}

// envDo runs a UI helper with a bounded deadline and ignores the outcome —
// every title call is best-effort.
func envDo(ctx context.Context, env []string, name string, args ...string) {
	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cctx, name, args...)
	cmd.Env = env
	_ = cmd.Run()
}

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
