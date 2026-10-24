package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/spf13/pflag"

	"github.com/lovedheart/matlab-agent/internal/entities"
)

// PROVENANCE: check_matlab_code — upstream v0.15.0
// internal/adaptors/matlab/codeanalyzer/codeanalyzer.go (method selection via
// isMATLABReleaseOlderThan, expression disp(jsonencode(<method>('<path>')))).
type codeIssue struct {
	Description string `json:"description"`
	Line        int    `json:"line"`
	StartColumn int    `json:"start_column"`
	EndColumn   int    `json:"end_column"`
	Severity    string `json:"severity"`
	Fixable     bool   `json:"fixable"`
}

func checkMATLABCodeCmd() entities.Command {
	return entities.Command{
		Name:    "check_matlab_code",
		Summary: "Static code analysis of a .m file (line-level issues)",
		Flags:   func(fs *pflag.FlagSet) { AddSessionFlag(fs) },
		Run: func(ctx context.Context, d *entities.Deps, fs *pflag.FlagSet, args []string) error {
			if len(args) != 1 {
				return fmt.Errorf("%w: usage: mat check_matlab_code <file.m>", entities.ErrUsage)
			}
			abs, err := filepath.Abs(args[0])
			if err != nil {
				return err
			}
			c, err := resolveClient(ctx, d, fs)
			if err != nil {
				return err
			}
			method := "codeIssues"
			if r, ferr := c.FEval(ctx, entities.FEvalRequest{
				Function: "isMATLABReleaseOlderThan", Arguments: []string{"R2022b"}, NumOutputs: 1,
			}); ferr == nil && len(r.Outputs) == 1 {
				if older, ok := r.Outputs[0].(bool); ok && older {
					method = "checkcode"
				}
			}
			resp, err := c.EvalWithCapture(ctx, entities.EvalRequest{
				Code: fmt.Sprintf("disp(jsonencode(%s('%s')))", method, escapeMATLABString(abs)),
			})
			if err != nil {
				return err
			}
			if resp.Err != "" {
				return entities.AsMATLABError(resp.Err)
			}
			issues, err := parseCodeIssues(method, resp.ConsoleOutput)
			if err != nil {
				return err
			}
			lines := make([]string, 0, len(issues))
			for _, i := range issues {
				fix := map[bool]string{true: " (fixable)", false: ""}[i.Fixable]
				lines = append(lines, fmt.Sprintf("%d:%d-%d [%s] %s%s",
					i.Line, i.StartColumn, i.EndColumn, i.Severity, i.Description, fix))
			}
			d.Out.Result(map[string]any{"code_issues": issues}, strings.Join(lines, "\n"))
			return nil
		},
	}
}

type rawIssue struct {
	Description string `json:"Description"`
	LineStart   int    `json:"LineStart"`
	ColumnStart int    `json:"ColumnStart"`
	ColumnEnd   int    `json:"ColumnEnd"`
	Severity    string `json:"Severity"`
	Fixability  string `json:"Fixability"`
	Message     string `json:"message"`
	Fix         int    `json:"fix"`
	Line        int    `json:"line"`
	Column      []int  `json:"column"`
}

func parseCodeIssues(method, out string) ([]codeIssue, error) {
	out = strings.TrimSpace(out)
	if method == "codeIssues" {
		var r struct {
			Issues []rawIssue `json:"Issues"`
		}
		if err := json.Unmarshal([]byte(out), &r); err != nil {
			return nil, fmt.Errorf("failed to parse codeIssues output: %w", err)
		}
		issues := make([]codeIssue, 0, len(r.Issues))
		for _, m := range r.Issues {
			issues = append(issues, codeIssue{
				Description: m.Description, Line: m.LineStart,
				StartColumn: m.ColumnStart, EndColumn: m.ColumnEnd,
				Severity: m.Severity, Fixable: strings.EqualFold(m.Fixability, "auto"),
			})
		}
		return issues, nil
	}
	var items []rawIssue
	if err := json.Unmarshal([]byte(out), &items); err != nil {
		return nil, fmt.Errorf("failed to parse checkcode output: %w", err)
	}
	issues := make([]codeIssue, 0, len(items))
	for _, m := range items {
		start, end := 1, 1
		switch len(m.Column) {
		case 1:
			start, end = m.Column[0], m.Column[0]
		case 2:
			start, end = m.Column[0], m.Column[1]
		}
		issues = append(issues, codeIssue{
			Description: m.Message, Line: m.Line, StartColumn: start, EndColumn: end,
			Severity: "unknown", Fixable: m.Fix == 1,
		})
	}
	return issues, nil
}

// PROVENANCE: run_matlab_file — upstream internal/usecases/runmatlabfile:
// cd(<scriptDir>) then run the script by name.
func runMATLABFileCmd() entities.Command {
	return entities.Command{
		Name:    "run_matlab_file",
		Summary: "Execute a MATLAB script (.m/.p) by absolute path",
		Flags:   func(fs *pflag.FlagSet) { AddSessionFlag(fs) },
		Run: func(ctx context.Context, d *entities.Deps, fs *pflag.FlagSet, args []string) error {
			if len(args) != 1 {
				return fmt.Errorf("%w: usage: mat run_matlab_file <file.m>", entities.ErrUsage)
			}
			abs, err := validateScriptPath(args[0])
			if err != nil {
				return err
			}
			c, err := resolveClient(ctx, d, fs)
			if err != nil {
				return err
			}
			if _, err := c.Eval(ctx, entities.EvalRequest{
				Code: fmt.Sprintf("cd('%s')", escapeMATLABString(filepath.Dir(abs))),
			}); err != nil {
				return err
			}
			name := strings.TrimSuffix(filepath.Base(abs), filepath.Ext(abs))
			resp, err := c.EvalWithCapture(ctx, entities.EvalRequest{Code: name})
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

// PROVENANCE: run_matlab_test_file — upstream internal/usecases/runmatlabtestfile:
// EvalWithCapture runtests('<abs path>').
func runMATLABTestFileCmd() entities.Command {
	return entities.Command{
		Name:    "run_matlab_test_file",
		Summary: "Run MATLAB tests in a file via runtests",
		Flags:   func(fs *pflag.FlagSet) { AddSessionFlag(fs) },
		Run: func(ctx context.Context, d *entities.Deps, fs *pflag.FlagSet, args []string) error {
			if len(args) != 1 {
				return fmt.Errorf("%w: usage: mat run_matlab_test_file <file.m>", entities.ErrUsage)
			}
			abs, err := validateScriptPath(args[0])
			if err != nil {
				return err
			}
			c, err := resolveClient(ctx, d, fs)
			if err != nil {
				return err
			}
			resp, err := c.EvalWithCapture(ctx, entities.EvalRequest{
				Code: fmt.Sprintf("runtests('%s')", escapeMATLABString(abs)),
			})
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

// PROVENANCE: detect_matlab_toolboxes — upstream internal/usecases/
// detectmatlabtoolboxes: plain Eval "ver".
func detectMATLABToolboxesCmd() entities.Command {
	return entities.Command{
		Name:    "detect_matlab_toolboxes",
		Summary: "List installed MATLAB toolboxes (ver output)",
		Flags:   func(fs *pflag.FlagSet) { AddSessionFlag(fs) },
		Run: func(ctx context.Context, d *entities.Deps, fs *pflag.FlagSet, args []string) error {
			c, err := resolveClient(ctx, d, fs)
			if err != nil {
				return err
			}
			return codeResult(ctx, d, c, "ver")
		},
	}
}
