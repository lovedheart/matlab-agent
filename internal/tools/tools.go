// Package tools implements one file per command; every Name is the verbatim
// upstream MCP tool name (provenance comments per file).
package tools

import (
	"context"
	"fmt"
	"strings"

	"github.com/spf13/pflag"

	"github.com/lovedheart/matlab-agent/internal/entities"
)

// Table is the single registry binding tool names → commands. Absorb an
// upstream release by adding/removing one row + one file here.
func Table() []entities.Command {
	cmds := []entities.Command{
		evaluateMATLABCodeCmd(),
		checkMATLABCodeCmd(),
		runMATLABFileCmd(),
		runMATLABTestFileCmd(),
		detectMATLABToolboxesCmd(),
		listAvailableMATLABsCmd(),
		startMATLABSessionCmd(),
		stopMATLABSessionCmd(),
		evalInMATLABSessionCmd(),
		simulinkToolsCmd(),
	}
	return append(cmds, satkCommands()...)
}

// AddSessionFlag registers the optional --session flag on exec commands.
func AddSessionFlag(fs *pflag.FlagSet) *string {
	return fs.String("session", "", "target session (s<n>); defaults to the sole running session")
}

// resolveClient picks the session from --session or the default.
func resolveClient(ctx context.Context, d *entities.Deps, fs *pflag.FlagSet) (entities.SessionClient, error) {
	if v, _ := fs.GetString("session"); v != "" {
		id, err := d.Manager.ResolveSessionID(v)
		if err != nil {
			return nil, err
		}
		c, _, err := d.Manager.ClientFor(id)
		return c, err
	}
	c, _, err := d.Manager.DefaultClient()
	return c, err
}

// escapeMATLABString mirrors upstream matlabstring.EscapeSingleQuotes.
func escapeMATLABString(s string) string { return strings.ReplaceAll(s, "'", "''") }

// codeResult evaluates code (plain Eval channel) and prints it.
func codeResult(ctx context.Context, d *entities.Deps, c entities.SessionClient, code string) error {
	resp, err := c.Eval(ctx, entities.EvalRequest{Code: code})
	if err != nil {
		return err
	}
	d.Out.Text(strings.TrimRight(resp.ConsoleOutput, "\n"))
	return err
}

var _ = fmt.Sprintf
var _ context.Context
