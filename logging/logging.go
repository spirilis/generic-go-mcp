package logging

import (
	"context"
	"io"
	"log/slog"
	"os"
	"strings"
)

// Custom log level for TRACE (below DEBUG)
const LevelTrace = slog.Level(-8)

var (
	logger *slog.Logger
	level  slog.Level
)

// Initialize configures the global logger. levelStr is one of trace/debug/info/warn/error
// (case-insensitive, default info); formatStr is "json" or anything else for text; out is
// where log lines are written — pass nil to default to os.Stderr.
//
// This takes plain strings rather than *config.LoggingConfig so that logging — and
// everything that depends on it, including transport and mcp — stays free of the config
// package (and its yaml.v3 dependency). A stdio-only consumer that never touches this
// library's config or auth layers ends up with a pure-stdlib dependency graph.
func Initialize(levelStr, formatStr string, out io.Writer) {
	if out == nil {
		out = os.Stderr
	}

	// Parse log level
	level = parseLevel(levelStr)

	// Create handler options
	opts := &slog.HandlerOptions{
		Level: level,
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			// Rename custom TRACE level. A caller's own attribute named "level" arrives here
			// too, with its own value, so check both the position and the type.
			if len(groups) == 0 && a.Key == slog.LevelKey {
				if lvl, ok := a.Value.Any().(slog.Level); ok && lvl == LevelTrace {
					a.Value = slog.StringValue("TRACE")
				}
			}
			return a
		},
	}

	// Create handler based on format
	var handler slog.Handler
	if formatStr == "json" {
		handler = slog.NewJSONHandler(out, opts)
	} else {
		handler = slog.NewTextHandler(out, opts)
	}

	logger = slog.New(handler)
}

// parseLevel converts a string level to slog.Level
func parseLevel(levelStr string) slog.Level {
	switch strings.ToLower(levelStr) {
	case "trace":
		return LevelTrace
	case "debug":
		return slog.LevelDebug
	case "info":
		return slog.LevelInfo
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// Trace logs a trace-level message
func Trace(msg string, args ...any) {
	if logger != nil {
		logger.Log(context.TODO(), LevelTrace, msg, args...)
	}
}

// Debug logs a debug-level message
func Debug(msg string, args ...any) {
	if logger != nil {
		logger.Debug(msg, args...)
	}
}

// Info logs an info-level message
func Info(msg string, args ...any) {
	if logger != nil {
		logger.Info(msg, args...)
	}
}

// Warn logs a warning-level message
func Warn(msg string, args ...any) {
	if logger != nil {
		logger.Warn(msg, args...)
	}
}

// Error logs an error-level message
func Error(msg string, args ...any) {
	if logger != nil {
		logger.Error(msg, args...)
	}
}

// IsTraceEnabled returns true if trace logging is enabled
func IsTraceEnabled() bool {
	return level <= LevelTrace
}

// IsDebugEnabled returns true if debug logging is enabled
func IsDebugEnabled() bool {
	return level <= slog.LevelDebug
}

// SanitizeHeaders returns a copy of headers with sensitive values redacted
func SanitizeHeaders(headers map[string][]string) map[string]string {
	sanitized := make(map[string]string)
	sensitiveHeaders := map[string]bool{
		"authorization": true,
		"cookie":        true,
		"set-cookie":    true,
		"x-api-key":     true,
		"x-auth-token":  true,
	}

	for key, values := range headers {
		lowerKey := strings.ToLower(key)
		if sensitiveHeaders[lowerKey] {
			sanitized[key] = "[REDACTED]"
		} else if len(values) > 0 {
			sanitized[key] = values[0]
		}
	}

	return sanitized
}
