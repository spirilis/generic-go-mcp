package logging

import (
	"bytes"
	"strings"
	"testing"
)

// An attribute a caller happens to name "level" reaches ReplaceAttr too, carrying its own value,
// not a slog.Level. It must be logged, not panic the process.
func TestAttributeNamedLevelDoesNotPanic(t *testing.T) {
	for _, format := range []string{"text", "json"} {
		var buf bytes.Buffer
		Initialize("trace", format, &buf)
		Info("user attr", "level", "gold")
		Info("grouped attr", "g", map[string]any{"level": 3})
		Trace("trace line")
		out := buf.String()
		if !strings.Contains(out, "gold") {
			t.Errorf("%s: the caller's level attribute was lost: %s", format, out)
		}
		if !strings.Contains(out, "TRACE") {
			t.Errorf("%s: the trace level is no longer named TRACE: %s", format, out)
		}
	}
	Initialize("info", "text", nil)
}
