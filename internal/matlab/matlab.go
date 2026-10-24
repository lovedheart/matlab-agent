// Package matlab locates MATLAB installations on the host.
// Discovery mirrors upstream matlablocator's intent (installed roots with
// version strings); simplified for Linux/macOS desktop installs.
package matlab

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/lovedheart/matlab-agent/internal/entities"
)

const (
	linuxPrefix   = "/usr/local/MATLAB"
	linuxPrefix2  = "/usr/MATLAB"
	macPrefix     = "/Applications"
	versionMarker = "version.json"
)

// ExecutableName is the matlab launcher for the current OS.
func ExecutableName() string {
	if runtime.GOOS == "windows" {
		return "matlab.exe"
	}
	return "matlab"
}

// Discover returns installed MATLAB roots, newest version first.
// $MATLAB_ROOT (or MW_MCP_SERVER_MATLAB_ROOT, matching upstream env parity)
// pins the installation.
func Discover() ([]entities.EnvironmentInfo, error) {
	var out []entities.EnvironmentInfo
	seen := map[string]bool{}

	add := func(root string) {
		root = filepath.Clean(root)
		if seen[root] {
			return
		}
		if _, err := os.Stat(filepath.Join(root, "bin", ExecutableName())); err != nil {
			return
		}
		seen[root] = true
		out = append(out, entities.EnvironmentInfo{MATLABRoot: root, Version: version(root)})
	}

	if pinned := firstEnv("MATLAB_ROOT", "MW_MCP_SERVER_MATLAB_ROOT"); pinned != "" {
		add(pinned)
		return out, nil
	}

	switch runtime.GOOS {
	case "darwin":
		scanPrefix(macPrefix, "MATLAB", add)
	default: // linux & others
		scanPrefix(linuxPrefix, "", add)
		scanPrefix(linuxPrefix2, "", add)
		for _, r := range []string{"/opt/matlab", os.ExpandEnv("$HOME/matlab")} {
			add(r)
		}
	}

	// PATH fallback: .../<root>/bin/matlab
	if p, err := exec.LookPath("matlab"); err == nil {
		if abs, err := filepath.EvalSymlinks(p); err == nil {
			add(filepath.Dir(filepath.Dir(abs)))
		}
	}

	sort.Slice(out, func(i, j int) bool { return out[i].Version > out[j].Version })
	return out, nil
}

func scanPrefix(prefix, namePrefix string, add func(string)) {
	entries, err := os.ReadDir(prefix)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if namePrefix != "" && !strings.HasPrefix(e.Name(), namePrefix) {
			continue
		}
		add(filepath.Join(prefix, e.Name()))
	}
}

func version(root string) string {
	// version.json: {"version":"26.2", ...} or fall back to folder name (R2026b)
	if data, err := os.ReadFile(filepath.Join(root, versionMarker)); err == nil {
		if i := strings.Index(string(data), `"version"`); i >= 0 {
			rest := string(data)[i:]
			if a := strings.Index(rest, ":"); a >= 0 {
				rest = rest[a+1:]
				if b := strings.IndexByte(rest, '"'); b >= 0 {
					rest = rest[b+1:]
					if c := strings.IndexByte(rest, '"'); c >= 0 {
						return rest[:c]
					}
				}
			}
		}
	}
	return filepath.Base(root)
}

func firstEnv(keys ...string) string {
	for _, k := range keys {
		if v := os.Getenv(k); v != "" {
			return v
		}
	}
	return ""
}
