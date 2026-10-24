package session

import (
	"os"
	"path/filepath"

	"github.com/lovedheart/matlab-agent/assets"
)

// writeAssets stages vendored +matlab_mcp package into dst/+matlab_mcp/.
func writeAssets(dst string) error {
	pkg := filepath.Join(dst, "+matlab_mcp")
	if err := os.MkdirAll(pkg, 0o700); err != nil {
		return err
	}
	for name, data := range assets.Files() {
		if err := os.WriteFile(filepath.Join(pkg, name), data, 0o600); err != nil {
			return err
		}
	}
	return nil
}
