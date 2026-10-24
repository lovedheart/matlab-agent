package tools

import (
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/spf13/pflag"

	"github.com/lovedheart/matlab-agent/internal/entities"
)

// PROVENANCE: evaluate_matlab_code — upstream v0.15.0
// internal/usecases/evalmatlabcode + tools/{single,multi}session/evalmatlabcode.
// Flags mirror the tool JSON schema: code (positional), --project_path.
func evaluateMATLABCodeCmd() entities.Command {
	return entities.Command{
		Name:    "evaluate_matlab_code",
		Summary: "Evaluate MATLAB code in a session",
		Flags: func(fs *pflag.FlagSet) {
			fs.String("project_path", "", "Absolute path to set as MATLAB's current working folder before evaluating")
			fs.Bool("capture_output", true, "Capture command-window/figure output via Live Editor (mcpEval)")
			AddSessionFlag(fs)
		},
		Run: func(ctx context.Context, d *entities.Deps, fs *pflag.FlagSet, args []string) error {
			code := strings.TrimSpace(strings.Join(args, " "))
			if code == "" {
				return fmt.Errorf("%w: missing code argument", entities.ErrUsage)
			}
			c, err := resolveClient(ctx, d, fs)
			if err != nil {
				return err
			}
			if p, _ := fs.GetString("project_path"); p != "" {
				abs, err := filepath.Abs(p)
				if err != nil {
					return err
				}
				if _, err := c.Eval(ctx, entities.EvalRequest{
					Code: fmt.Sprintf("cd('%s')", escapeMATLABString(abs)),
				}); err != nil {
					return err
				}
			}
			cap_, _ := fs.GetBool("capture_output")
			var resp entities.EvalResponse
			if cap_ {
				resp, err = c.EvalWithCapture(ctx, entities.EvalRequest{Code: code})
			} else {
				resp, err = c.Eval(ctx, entities.EvalRequest{Code: code})
			}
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

// evalInMATLABSession is the multi-session variant with required session_id
// (upstream tools/multisession/evalmatlabcode: args session_id, project_path, code).
func evalInMATLABSessionCmd() entities.Command {
	return entities.Command{
		Name:    "eval_in_matlab_session",
		Summary: "Evaluate MATLAB code in a specific session (positional: s<n> code...)",
		Flags: func(fs *pflag.FlagSet) {
			fs.String("project_path", "", "Absolute path to set as MATLAB's current working folder before evaluating")
		},
		Run: func(ctx context.Context, d *entities.Deps, fs *pflag.FlagSet, args []string) error {
			if len(args) < 2 {
				return fmt.Errorf("%w: usage: mat eval_in_matlab_session <s<n>> <code>", entities.ErrUsage)
			}
			id, err := d.Manager.ResolveSessionID(args[0])
			if err != nil {
				return err
			}
			c, _, err := d.Manager.ClientFor(id)
			if err != nil {
				return err
			}
			code := strings.TrimSpace(strings.Join(args[1:], " "))
			if p, _ := fs.GetString("project_path"); p != "" {
				abs, _ := filepath.Abs(p)
				if _, err := c.Eval(ctx, entities.EvalRequest{
					Code: fmt.Sprintf("cd('%s')", escapeMATLABString(abs)),
				}); err != nil {
					return err
				}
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

var matlabScriptName = regexp.MustCompile(`^[A-Za-z]\w*\.(m|p)$`)

// validateScriptPath mirrors upstream pathvalidator rules for run tools.
func validateScriptPath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	base := filepath.Base(abs)
	if !matlabScriptName.MatchString(base) {
		return "", fmt.Errorf("%w: %q: must be an existing .m or .p file whose name starts with a letter (letters, digits, underscores)", entities.ErrUsage, base)
	}
	return abs, nil
}

var _ = fmt.Sprintf
