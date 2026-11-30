// PROVENANCE: mirrors upstream matlab-mcp-server v0.15.0 custom-tool
// extension: adaptors/mcp/tools/singlesession/custom/loader (tools.json
// {tools, signatures}), custom/tool.go (argumentTypes from inputSchema),
// usecases/evalcustomtool + functioncall/assembler (call assembly). We
// execute the same tool functions over our connector EvalWithCapture
// channel instead of running the upstream MCP server.
package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/spf13/pflag"

	"github.com/lovedheart/matlab-agent/internal/entities"
)

type satkToolsFile struct {
	Tools      []satkTool         `json:"tools"`
	Signatures map[string]satkSig `json:"signatures"`
}

type satkTool struct {
	Name        string         `json:"name"`
	Title       string         `json:"title"`
	Description string         `json:"description"`
	Annotations map[string]any `json:"annotations"`
	InputSchema struct {
		Properties map[string]struct {
			Type        string `json:"type"`
			Description string `json:"description"`
		} `json:"properties"`
		Required []string `json:"required"`
	} `json:"inputSchema"`
}

type satkSig struct {
	Function string `json:"function"`
	Input    struct {
		Order []string `json:"order"`
	} `json:"input"`
}

// loadSATKTools finds the Simulink Agentic Toolkit tools.json. Candidate
// order: explicit override → installed add-on (highest version wins) →
// upstream agentic-toolkit-installer layout. ok=false when none parses.
func loadSATKTools() (string, satkToolsFile, bool) {
	candidates := []string{}
	if p := os.Getenv("MATLAB_SATK_TOOLS_FILE"); p != "" {
		candidates = append(candidates, p)
	} else if home, err := os.UserHomeDir(); err == nil {
		matches, _ := filepath.Glob(filepath.Join(home, "MATLAB Add-Ons", "Simulink_Agentic_Toolkit*", "tools", "tools.json"))
		sort.Slice(matches, func(i, j int) bool { return toolboxVersionLess(matches[i], matches[j]) })
		for i := len(matches) - 1; i >= 0; i-- {
			candidates = append(candidates, matches[i])
		}
		candidates = append(candidates, filepath.Join(home, ".matlab", "agentic-toolkits", "simulink", "tools", "tools.json"))
	}
	for _, p := range candidates {
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var tf satkToolsFile
		if err := json.Unmarshal(data, &tf); err != nil || len(tf.Tools) == 0 {
			continue
		}
		return p, tf, true
	}
	return "", satkToolsFile{}, false
}

// toolboxVersionLess compares "@1.0.9" style suffixes numerically by segment.
func toolboxVersionLess(a, b string) bool {
	va, vb := addonVersion(a), addonVersion(b)
	for i := 0; i < len(va) && i < len(vb); i++ {
		if va[i] != vb[i] {
			return va[i] < vb[i]
		}
	}
	return len(va) < len(vb)
}

// addonVersion parses "@1.0.36" from the toolbox folder component of a
// tools.json path (.../Simulink_Agentic_Toolkit@1.0.36/tools/tools.json).
func addonVersion(path string) []int {
	dir := filepath.Base(filepath.Dir(filepath.Dir(path)))
	i := strings.LastIndex(dir, "@")
	if i < 0 {
		return nil
	}
	out := []int{}
	for _, seg := range strings.Split(dir[i+1:], ".") {
		n, err := strconv.Atoi(seg)
		if err != nil {
			break
		}
		out = append(out, n)
	}
	return out
}

// satkAccepted is the ONE accept-predicate for the extension: it decides
// whether a tools.json entry is safe to expose and returns its usable
// argument order. satkCommands and simulinkToolsCmd must both run tools
// through it — a tool listed but not dispatchable (or the reverse) lets the
// plugin register a command that then dies with "unknown command".
// Rejections: non-identifier tool name, an ordered arg whose name would
// collide with the CLI's own flags (pflag panics on redefinition and
// last-wins would hijack session selection), non-identifier or duplicate
// order keys (duplicate fs.String panics too), and properties the schema
// doesn't declare (the flag would carry an empty description and the
// assembler would send an empty string).
func satkAccepted(t satkTool, sig satkSig) ([]string, bool) {
	if t.Name == "" || !validSATKName(t.Name) || validSATKName(sig.Function) == false {
		return nil, false
	}
	seen := map[string]bool{}
	order := make([]string, 0, len(sig.Input.Order))
	for _, k := range sig.Input.Order {
		if k == "session" || k == "session_id" || !validSATKName(k) {
			return nil, false
		}
		if seen[k] {
			continue // duplicate would panic fs.String; calling twice is meaningless
		}
		if _, ok := t.InputSchema.Properties[k]; !ok {
			return nil, false
		}
		seen[k] = true
		order = append(order, k)
	}
	return order, true
}

// acceptedSATKTools filters the whole file through satkCommands' predicate,
// so the simulink_tools listing and the dispatchable commands agree by
// construction.
func acceptedSATKTools(tf satkToolsFile) ([]satkTool, map[string]satkSig, map[string][]string) {
	tools := []satkTool{}
	sigs := map[string]satkSig{}
	orders := map[string][]string{}
	for _, t := range tf.Tools {
		sig, has := tf.Signatures[t.Name]
		if !has {
			continue
		}
		order, ok := satkAccepted(t, sig)
		if !ok {
			continue
		}
		tools = append(tools, t)
		sigs[t.Name] = sig
		orders[t.Name] = order
	}
	return tools, sigs, orders
}

// satkCommands builds one command per installed Simulink Agentic Toolkit
// tool; empty when the toolbox is absent (the CLI then mirrors upstream
// without the extension).
func satkCommands() []entities.Command {
	_, tf, ok := loadSATKTools()
	if !ok {
		return nil
	}
	tools, sigs, orders := acceptedSATKTools(tf)
	cmds := make([]entities.Command, 0, len(tools))
	for _, t := range tools {
		cmds = append(cmds, satkToolCmd(t, sigs[t.Name], orders[t.Name]))
	}
	return cmds
}

var satkNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func validSATKName(s string) bool { return satkNameRe.MatchString(s) }

func satkToolCmd(t satkTool, sig satkSig, order []string) entities.Command {
	return entities.Command{
		Name:    t.Name,
		Summary: fmt.Sprintf("[SATK] %s", t.Title),
		Flags: func(fs *pflag.FlagSet) {
			AddSessionFlag(fs)
			for _, p := range order {
				prop := t.InputSchema.Properties[p]
				fs.String(p, "", prop.Description)
			}
		},
		Run: func(ctx context.Context, d *entities.Deps, fs *pflag.FlagSet, _ []string) error {
			types := map[string]string{}
			for name, prop := range t.InputSchema.Properties {
				types[name] = prop.Type
			}
			code, err := assembleSATKCall(sig.Function, order, types, fs)
			if err != nil {
				return err
			}
			c, err := resolveClient(ctx, d, fs)
			if err != nil {
				return err
			}
			resp, err := c.EvalWithCapture(ctx, entities.EvalRequest{Code: code})
			if err != nil {
				return err
			}
			if resp.Err != "" {
				return entities.AsMATLABError(resp.Err)
			}
			d.Out.Text(strings.TrimRight(resp.ConsoleOutput, "\n"))
			return nil
		},
	}
}

// assembleSATKCall replicates upstream functioncall/assembler.go: ordered
// positional call; strings quoted with control chars stripped and "
// doubled; numbers %g-style; booleans true/false; missing args rejected.
func assembleSATKCall(function string, order []string, types map[string]string, fs *pflag.FlagSet) (string, error) {
	if len(order) == 0 {
		return function + "()", nil
	}
	parts := make([]string, 0, len(order))
	for _, p := range order {
		argType := types[p]
		if !fs.Changed(p) {
			return "", fmt.Errorf("%w: missing required --%s", entities.ErrUsage, p)
		}
		raw, err := fs.GetString(p)
		if err != nil {
			return "", err
		}
		switch argType {
		case "boolean":
			b, err := strconv.ParseBool(raw)
			if err != nil {
				return "", fmt.Errorf("%w: --%s expects a boolean", entities.ErrUsage, p)
			}
			parts = append(parts, strconv.FormatBool(b))
		case "number", "integer":
			if argType == "integer" {
				// Exact decimal path first: float64 cannot hold int64, so a
				// 19-digit literal rounds ONTO the boundary (both
				// 9223372036854775807 and ...809 become 2^63) and a pure
				// float compare would silently mutate it. ErrRange is a real
				// out-of-int64 value; ErrSyntax means float-formatted
				// ("7.0", "1e3") and belongs to the float path below.
				s := strings.TrimSpace(raw)
				if i, err := strconv.ParseInt(s, 10, 64); err == nil {
					parts = append(parts, strconv.FormatInt(i, 10))
					continue
				} else if errors.Is(err, strconv.ErrRange) {
					return "", fmt.Errorf("%w: --%s: integer value %s is outside int64", entities.ErrUsage, p, s)
				}
			}
			f, err := strconv.ParseFloat(raw, 64)
			if err != nil {
				return "", fmt.Errorf("%w: --%s expects a number", entities.ErrUsage, p)
			}
			// JSON (upstream's only source) cannot carry NaN/±Inf; a string
			// that parses to one (e.g. "1e400" → +Inf) must not %g-print as
			// "+Inf" into the MATLAB call.
			if math.IsNaN(f) || math.IsInf(f, 0) {
				return "", fmt.Errorf("%w: --%s: non-finite number", entities.ErrUsage, p)
			}
			if argType == "integer" {
				// Mirror upstream assembler.go: whole numbers only, and the
				// bounds are EXCLUSIVE because float64(2^63-1) rounds up to
				// 2^63, which int64() would wrap to MinInt64.
				if f != math.Trunc(f) || f >= 1<<63 || f < -(1<<63) {
					return "", fmt.Errorf("%w: --%s: integer value %g is not a whole number in int64 range", entities.ErrUsage, p, f)
				}
				parts = append(parts, strconv.FormatInt(int64(f), 10))
			} else {
				parts = append(parts, fmt.Sprintf("%g", f))
			}
		case "string", "":
			parts = append(parts, `"`+strings.ReplaceAll(stripControlChars(raw), `"`, `""`)+`"`)
		default:
			return "", fmt.Errorf("%w: --%s: unsupported SATK argument type %q", entities.ErrUsage, p, argType)
		}
	}
	return function + "(" + strings.Join(parts, ", ") + ")", nil
}

func stripControlChars(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
}

// simulinkToolsCmd reports the extension surface for agent/plugin startup:
// verbatim tools.json when installed, so registration needs no re-derivation.
func simulinkToolsCmd() entities.Command {
	return entities.Command{
		Name:    "simulink_tools",
		Summary: "List Simulink Agentic Toolkit tools (when the toolbox is installed)",
		Run: func(ctx context.Context, d *entities.Deps, fs *pflag.FlagSet, _ []string) error {
			path, tf, ok := loadSATKTools()
			if !ok {
				d.Out.Result(map[string]any{"tools": []any{}}, "Simulink Agentic Toolkit not installed (install simulink-agentic-toolkit.mltbx)")
				return nil
			}
			// Same predicate as satkCommands: the plugin registers from this
			// listing, so rejected entries must be absent here too.
			tools, sigs, _ := acceptedSATKTools(tf)
			payload := map[string]any{"source": path, "tools": tools, "signatures": sigs}
			lines := make([]string, 0, len(tools))
			for _, t := range tools {
				lines = append(lines, fmt.Sprintf("%s\t%s", t.Name, t.Title))
			}
			d.Out.Result(payload, strings.Join(lines, "\n"))
			return nil
		},
	}
}
