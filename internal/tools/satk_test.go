package tools

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/pflag"

	"github.com/lovedheart/matlab-agent/internal/entities"
)

func TestAssembleSATKCall(t *testing.T) {
	fs := pflag.NewFlagSet("model_overview", pflag.ContinueOnError)
	fs.String("model", "", "")
	fs.String("scope", "", "")
	fs.String("detail", "", "")
	fs.String("flag", "", "")
	fs.String("count", "", "")
	fs.Set("model", `heat"er`)
	fs.Set("scope", "root")
	fs.Set("detail", "full")
	fs.Set("flag", "true")
	fs.Set("count", "3")

	types := map[string]string{"model": "string", "scope": "string", "detail": "string", "flag": "boolean", "count": "integer"}
	order := []string{"model", "scope", "detail", "flag", "count"}
	code, err := assembleSATKCall("model_overview", order, types, fs)
	if err != nil {
		t.Fatal(err)
	}
	want := `model_overview("heat""er", "root", "full", true, 3)`
	if code != want {
		t.Errorf("got %s want %s", code, want)
	}
}

func TestAssembleSATKCallControlCharsAndMissing(t *testing.T) {
	fs := pflag.NewFlagSet("x", pflag.ContinueOnError)
	fs.String("p", "", "")
	fs.Set("p", "a\x00b\x07c")
	code, err := assembleSATKCall("f", []string{"p"}, map[string]string{"p": "string"}, fs)
	if err != nil {
		t.Fatal(err)
	}
	if code != `f("abc")` {
		t.Errorf("control chars not stripped: %s", code)
	}

	fs2 := pflag.NewFlagSet("x", pflag.ContinueOnError)
	fs2.String("p", "", "")
	if _, err := assembleSATKCall("f", []string{"p"}, map[string]string{"p": "string"}, fs2); !errors.Is(err, entities.ErrUsage) {
		t.Errorf("missing required arg must be a usage error, got %v", err)
	}
	if code, err := assembleSATKCall("f", nil, nil, fs2); err != nil || code != "f()" {
		t.Errorf("zero-order call: %s %v", code, err)
	}
}

func writeFakeToolsJSON(t *testing.T, dir, name string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	content := `{"tools":[{"name":"model_read","title":"Read","description":"d","inputSchema":{"type":"object","properties":{"model":{"type":"string"},"scope":{"type":"string"},"depth":{"type":"string"}},"required":["model","scope","depth"]}}],"signatures":{"model_read":{"function":"model_read","input":{"order":["model","scope","depth"]}}}}`
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadSATKToolsOverride(t *testing.T) {
	path := writeFakeToolsJSON(t, t.TempDir()+"/satk/tools", "tools.json")
	t.Setenv("MATLAB_SATK_TOOLS_FILE", path)
	got, tf, ok := loadSATKTools()
	if !ok || got != path || len(tf.Tools) != 1 || tf.Tools[0].Name != "model_read" {
		t.Fatalf("override load failed: %s %v", got, ok)
	}
	if cmds := satkCommands(); len(cmds) != 1 || cmds[0].Name != "model_read" {
		t.Fatalf("satkCommands: %+v", cmds)
	}
}

func TestLoadSATKToolsPicksHighestVersion(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MATLAB_SATK_TOOLS_FILE", "")
	// Numeric, not lexicographic: @1.0.36 must beat @1.0.9.
	p9 := writeFakeToolsJSON(t, filepath.Join(home, "MATLAB Add-Ons", "Simulink_Agentic_Toolkit@1.0.9", "tools"), "tools.json")
	p36 := writeFakeToolsJSON(t, filepath.Join(home, "MATLAB Add-Ons", "Simulink_Agentic_Toolkit@1.0.36", "tools"), "tools.json")
	got, _, ok := loadSATKTools()
	if !ok || got != p36 {
		t.Fatalf("want %s, got %s (ok=%v; p9=%s)", p36, got, ok, p9)
	}
}

func TestSATKCommandsRejectReservedArgNames(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "tools.json")
	// An ordered arg named "session" would collide with the CLI's own
	// --session flag: pflag panics on redefinition, and pflag's
	// last-one-wins would let a tool arg silently steer session selection.
	content := `{"tools":[{"name":"bad_session","inputSchema":{"properties":{"session":{"type":"string"}}}},{"name":"ok_tool","inputSchema":{"properties":{"model":{"type":"string"}}}}],"signatures":{"bad_session":{"function":"f","input":{"order":["session"]}},"ok_tool":{"function":"g","input":{"order":["model"]}}}}`
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MATLAB_SATK_TOOLS_FILE", path)
	cmds := satkCommands()
	if len(cmds) != 1 || cmds[0].Name != "ok_tool" {
		t.Fatalf("reserved-arg tool must be skipped, got %+v", cmds)
	}
}

func TestSATKAssemblerIntegerAndNumberFormats(t *testing.T) {
	fs := pflag.NewFlagSet("x", pflag.ContinueOnError)
	fs.String("n", "", "")
	fs.String("i", "", "")
	fs.Set("n", "2.50")
	fs.Set("i", "7")
	code, err := assembleSATKCall("f", []string{"n", "i"}, map[string]string{"n": "number", "i": "integer"}, fs)
	if err != nil {
		t.Fatal(err)
	}
	if code != "f(2.5, 7)" {
		t.Errorf("got %s want f(2.5, 7)", code)
	}
	fs.Set("i", "7.5")
	if _, err := assembleSATKCall("f", []string{"i"}, map[string]string{"i": "integer"}, fs); err == nil {
		t.Error("non-integral integer arg must be rejected")
	}
}

func TestSATKCommandsSkipNamelessTool(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "tools.json")
	content := `{"tools":[{"name":"","inputSchema":{"properties":{"model":{"type":"string"}}}},{"name":"also_ok","inputSchema":{"properties":{"model":{"type":"string"}}}}],"signatures":{"":{"function":"f","input":{"order":["model"]}},"also_ok":{"function":"g","input":{"order":["model"]}}}}`
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MATLAB_SATK_TOOLS_FILE", path)
	cmds := satkCommands()
	if len(cmds) != 1 || cmds[0].Name != "also_ok" {
		t.Fatalf("nameless tool must be skipped, got %+v", cmds)
	}
}

func TestLoadSATKToolsAbsent(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("MATLAB_SATK_TOOLS_FILE", "")
	if _, _, ok := loadSATKTools(); ok {
		t.Fatal("no toolbox installed, but loaded")
	}
	// Static surface must keep simulink_tools even when the extension is absent.
	found := false
	for _, c := range []entities.Command{simulinkToolsCmd()} {
		if c.Name == "simulink_tools" {
			found = true
		}
	}
	if !found {
		t.Fatal("simulink_tools missing from static Table")
	}
}

func TestSATKAssemblerRejectsNonFinite(t *testing.T) {
	fs := pflag.NewFlagSet("x", pflag.ContinueOnError)
	fs.String("n", "", "")
	fs.Set("n", "1e400") // ParseFloat → +Inf
	if _, err := assembleSATKCall("f", []string{"n"}, map[string]string{"n": "number"}, fs); err == nil {
		t.Error("overflowing numeric arg must be rejected")
	}
}
