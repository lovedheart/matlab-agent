// Package output implements entities.Out: compact text + --json modes with
// line truncation so an agent's tool-result stays small.
package output

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
)

type Writer struct {
	w        io.Writer
	asJSON   bool
	maxLines int
}

func New(asJSON bool) *Writer {
	return &Writer{w: os.Stdout, asJSON: asJSON, maxLines: maxLinesFromEnv()}
}

func maxLinesFromEnv() int {
	if v := os.Getenv("MATLAB_AGENT_MAX_LINES"); v != "" {
		var n int
		if _, err := fmt.Sscanf(v, "%d", &n); err == nil && n > 0 {
			return n
		}
	}
	return 200
}

func (o *Writer) Text(s string) {
	fmt.Fprintln(o.w, truncateLines(s, o.maxLines))
}

// Result prints jsonValue (indented) in --json mode, else the text form.
func (o *Writer) Result(jsonValue any, text string) {
	if o.asJSON {
		enc := json.NewEncoder(o.w)
		enc.SetIndent("", "  ")
		_ = enc.Encode(jsonValue)
		return
	}
	o.Text(text)
}

func truncateLines(s string, max int) string {
	lines := strings.Split(s, "\n")
	if len(lines) <= max {
		return s
	}
	kept := strings.Join(lines[:max], "\n")
	return fmt.Sprintf("%s\n...[truncated %d lines]", kept, len(lines)-max)
}
