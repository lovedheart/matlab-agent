// Package assets embeds the vendored MATLAB helper files.
//
// PROVENANCE: copied verbatim from matlab-mcp-server v0.15.0 (d1ae560),
// internal/adaptors/matlabmanager/matlabservices/services/localmatlabsession/
// directory/matlabfiles/assets/+matlab_mcp/. See NOTICE.md.
package assets

import "embed"

//go:embed matlabfiles/+matlab_mcp/*.m
var matlabFiles embed.FS

// Files maps destination filename (under <sessionDir>/assets/+matlab_mcp/) to content.
func Files() map[string][]byte {
	m := map[string][]byte{}
	entries, err := matlabFiles.ReadDir("matlabfiles/+matlab_mcp")
	if err != nil {
		return m
	}
	for _, e := range entries {
		if data, err := matlabFiles.ReadFile("matlabfiles/+matlab_mcp/" + e.Name()); err == nil {
			m[e.Name()] = data
		}
	}
	return m
}
