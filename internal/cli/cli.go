// Package cli binds the tools.Table command registry to pflag and maps errors
// to exit codes: 0 ok, 1 MATLAB error, 2 usage, 3 no/lost session.
package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/spf13/pflag"

	"github.com/lovedheart/matlab-agent/internal/entities"
	"github.com/lovedheart/matlab-agent/internal/output"
	"github.com/lovedheart/matlab-agent/internal/session"
	"github.com/lovedheart/matlab-agent/internal/tools"
)

const version = "0.2.0"

func Execute(argv []string) int {
	fs := pflag.NewFlagSet("mat", pflag.ContinueOnError)
	jsonFlag := fs.Bool("json", false, "machine-readable JSON output")
	helpFlag := fs.Bool("help", false, "show help")
	versionFlag := fs.Bool("version", false, "show version")
	fs.SortFlags = false
	fs.SetInterspersed(false) // command-specific flags belong to the subcommand

	if err := fs.Parse(argv); err != nil {
		fmt.Fprintln(os.Stderr, "mat:", err)
		return 2
	}
	rest := fs.Args()
	out := output.New(*jsonFlag)

	if *versionFlag {
		fmt.Fprintf(os.Stdout, "mat %s (mimics matlab-mcp-server %s)\n", version, "v0.15.0")
		return 0
	}

	mgr, err := session.NewManager()
	if err != nil {
		fmt.Fprintln(os.Stderr, "mat:", err)
		return 3
	}
	d := &entities.Deps{Manager: mgr, Out: out}
	// Desktop title cleanup runs inside Stop while the session row (the
	// id-ownership proof) still exists.
	mgr.PreStopCleanup = tools.StopDesktopTitles

	if len(rest) == 0 || rest[0] == "help" || *helpFlag {
		usage(os.Stdout)
		return 0
	}

	name := rest[0]
	switch name {
	case "tools":
		for _, c := range tools.Table() {
			fmt.Printf("%s\t%s\n", c.Name, c.Summary)
		}
		return 0
	case "doctor":
		return doctor(d, rest[1:])
	case "list_sessions":
		return listSessions(d, *jsonFlag)
	}

	for _, c := range tools.Table() {
		if c.Name != name {
			continue
		}
		cfs := pflag.NewFlagSet(name, pflag.ContinueOnError)
		cfs.SortFlags = false
		if c.Flags != nil {
			c.Flags(cfs)
		}
		if err := cfs.Parse(rest[1:]); err != nil {
			fmt.Fprintf(os.Stderr, "mat %s: %v\n", name, err)
			return 2
		}
		if err := c.Run(context.Background(), d, cfs, cfs.Args()); err != nil {
			return report(err)
		}
		return 0
	}

	fmt.Fprintf(os.Stderr, "mat: unknown command %q (try: mat --help)\n", name)
	return 2
}

// listSessions duplicates the sessions half of list_available_matlabs without
// probing installed MATLABs; kept as the lean status command.
func listSessions(d *entities.Deps, jsonOut bool) int {
	sessions, err := d.Manager.List(context.Background())
	if err != nil {
		return report(err)
	}
	lines := make([]string, 0, len(sessions))
	for _, s := range sessions {
		lines = append(lines, fmt.Sprintf("s%d  %-7s pid=%-7d %s", s.ID, s.State, s.PID, s.MATLABRoot))
	}
	if len(lines) == 0 {
		lines = append(lines, "no sessions (start one: mat start_matlab_session)")
	}
	d.Out.Result(map[string]any{"sessions": sessions}, strings.Join(lines, "\n"))
	return 0
}

func doctor(d *entities.Deps, args []string) int {
	prune := len(args) > 0 && args[0] == "--prune"
	m := d.Manager.(*session.Manager)
	if prune {
		if err := m.Prune(); err != nil {
			return report(err)
		}
		d.Out.Text("pruned dead sessions")
		return 0
	}
	pruned, alive, err := m.Doctor()
	if err != nil {
		return report(err)
	}
	lines := []string{}
	for _, s := range alive {
		lines = append(lines, fmt.Sprintf("s%d alive pid=%d", s.ID, s.PID))
	}
	for _, id := range pruned {
		lines = append(lines, fmt.Sprintf("s%d DEAD — remove with: mat doctor --prune", id))
	}
	if len(lines) == 0 {
		lines = append(lines, "no registered sessions")
	}
	d.Out.Text(strings.Join(lines, "\n"))
	return 0
}

func report(err error) int {
	switch {
	case errors.Is(err, entities.ErrUsage):
		fmt.Fprintln(os.Stderr, "mat: usage:", inner(err))
		return 2
	case errors.Is(err, entities.ErrNoSession):
		fmt.Fprintln(os.Stderr, "mat:", inner(err))
		return 3
	}
	var me *entities.MATLABError
	if errors.As(err, &me) {
		fmt.Fprint(os.Stderr, me.Msg)
		return 1
	}
	fmt.Fprintln(os.Stderr, "mat:", err)
	return 1
}

// inner strips the sentinel wrapper from fmt.Errorf("%w: detail", ErrX).
func inner(err error) string {
	msg := err.Error()
	for _, s := range []string{entities.ErrUsage.Error() + ": ", entities.ErrNoSession.Error() + ": ", entities.ErrNoSession.Error()} {
		if i := strings.Index(msg, s); i >= 0 {
			rest := strings.TrimSpace(msg[:i] + msg[i+len(s):])
			if rest != "" {
				return rest
			}
		}
	}
	return msg
}

func usage(w *os.File) {
	names := []string{}
	for _, c := range tools.Table() {
		names = append(names, c.Name)
	}
	sort.Strings(names)
	fmt.Fprint(w, `mat — token-lean MATLAB agent CLI (mimics matlab-mcp-server)

usage: mat [--json] <command> [flags] [args]

commands (1:1 with upstream MCP tool names):
`)
	for _, n := range names {
		for _, c := range tools.Table() {
			if c.Name == n {
				fmt.Fprintf(w, "  %-26s %s\n", c.Name, c.Summary)
			}
		}
	}
	fmt.Fprint(w, `
  list_sessions              quick session status (registry + liveness)
  doctor [--prune]           report/reap dead sessions
  tools                      tool names only
  help                       this text

sessions: mat start_matlab_session → s<n>; target with --session s<n>.
env: MATLAB_ROOT pins MATLAB; MATLAB_AGENT_HOME state dir; MATLAB_AGENT_MAX_LINES truncation.
`)
}
