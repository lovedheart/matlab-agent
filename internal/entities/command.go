package entities

import (
	"context"

	"github.com/spf13/pflag"
)

// Deps are the collaborators injected into every command handler.
type Deps struct {
	Manager Manager
	Out     Out
}

// Out is the output sink (text or --json, with truncation).
type Out interface {
	// Text prints human-readable output (truncated by policy).
	Text(s string)
	// Result prints value as JSON when --json, otherwise falls back to text.
	Result(jsonValue any, text string)
}

// Command is one CLI subcommand whose Name is verbatim the upstream MCP tool
// name (provenance: internal/adaptors/mcp/tools/*). Provenance belongs in the
// implementation file.
type Command struct {
	Name    string
	Summary string
	// Flags declares the command's flags (may include AddSessionFlag).
	Flags func(fs *pflag.FlagSet)
	// Run executes. Positional args come after flag parsing.
	Run func(ctx context.Context, d *Deps, fs *pflag.FlagSet, args []string) error
}
