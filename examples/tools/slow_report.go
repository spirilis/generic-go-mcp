package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/spirilis/generic-go-mcp/mcp"
)

// SlowReportArguments represents the arguments for the slow_report tool.
type SlowReportArguments struct {
	Steps  int `json:"steps"`
	StepMs int `json:"step_ms"`
}

// slowReportState is what the first phase saves for its hook: the work's outcome, small,
// with nothing secret in it (the client can read it when it travels in an MRTR requestState).
type slowReportState struct {
	Steps   int      `json:"steps"`
	Samples []string `json:"samples"`
}

var includeRawSchema = json.RawMessage(`{
	"type": "object",
	"properties": {"include_raw": {"type": "boolean", "title": "Include the raw samples?"}},
	"required": ["include_raw"]
}`)

// SlowReportTool is the reference long-running tool. It works for every client:
//
//   - With the tasks extension, past two seconds it becomes a task. SetTaskStatus shows the
//     progress on tasks/get, and the question at the end arrives through tasks/get and
//     tasks/update.
//   - Without Tasks it runs blocking, as any tool did before; the question is an MRTR round trip.
//   - Without elicitation it never asks, and returns the summary.
//
// Either way the answer is handled by the "format" hook, with the state the work saved: the
// slow phase never runs twice. Register it as mcp.WithHooks(SlowReportTool, SlowReportHooks).
func SlowReportTool(ctx context.Context, req *mcp.ToolRequest) (mcp.Result, error) {
	args := SlowReportArguments{Steps: 5, StepMs: 1500}
	if err := req.BindArguments(&args); err != nil {
		return mcp.ErrorResultf("invalid arguments: %v", err), nil
	}
	if args.Steps < 1 || args.Steps > 50 || args.StepMs < 0 || args.StepMs > 60_000 {
		return mcp.ErrorResultf("steps must be 1-50 and step_ms 0-60000"), nil
	}

	st := slowReportState{Steps: args.Steps}
	for i := 1; i <= args.Steps; i++ {
		mcp.SetTaskStatus(ctx, fmt.Sprintf("Step %d of %d", i, args.Steps)) // no-op when blocking
		select {
		case <-ctx.Done():
			return nil, ctx.Err() // a task cancelled by tasks/cancel, or a client that went away
		case <-time.After(time.Duration(args.StepMs) * time.Millisecond):
		}
		st.Samples = append(st.Samples, fmt.Sprintf("sample-%02d", i))
	}

	// Decide whether asking is possible before asking: a client without elicitation would
	// get -32021, and the work above would be lost.
	if !req.ClientCapabilities.HasElicitation() {
		return slowReportResult(st, false), nil
	}
	return req.NeedInputThen("format", st, mcp.InputRequests{
		"raw": mcp.NewElicitRequest("form", fmt.Sprintf("The report over %d steps is ready. Include the raw samples?", st.Steps), includeRawSchema),
	})
}

// SlowReportHooks holds slow_report's continuation: it runs with the user's answer and the
// state the first phase saved.
var SlowReportHooks = mcp.Hooks{
	"format": func(ctx context.Context, req *mcp.ToolRequest) (mcp.Result, error) {
		var st slowReportState
		if err := req.BindState(&st); err != nil {
			return nil, err
		}
		raw := false
		if ans, ok := req.ElicitResponse("raw"); ok && ans.Accepted() {
			var content struct {
				IncludeRaw bool `json:"include_raw"`
			}
			_ = json.Unmarshal(ans.Content, &content)
			raw = content.IncludeRaw
		}
		return slowReportResult(st, raw), nil
	},
}

func slowReportResult(st slowReportState, raw bool) *mcp.ToolCallResult {
	text := fmt.Sprintf("Report: %d steps completed, %d samples collected.", st.Steps, len(st.Samples))
	if raw {
		text += "\nRaw samples: " + strings.Join(st.Samples, ", ")
	}
	return &mcp.ToolCallResult{Content: []mcp.Content{mcp.Text(text)}}
}

// GetSlowReportToolDefinition returns the MCP tool definition for slow_report. Task makes it
// eligible to run as a task; it never reaches the wire.
func GetSlowReportToolDefinition() mcp.Tool {
	return mcp.Tool{
		Name:  "slow_report",
		Title: "Slow Report (Tasks reference)",
		Description: "Builds a report in timed steps (default 5 steps of 1.5s), then asks whether to include " +
			"the raw samples. Reference implementation of a long-running tool that works as an MCP task " +
			"and as a plain blocking call.",
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"steps": {"type": "integer", "minimum": 1, "maximum": 50, "description": "Number of steps (default 5)"},
				"step_ms": {"type": "integer", "minimum": 0, "maximum": 60000, "description": "Milliseconds per step (default 1500)"}
			}
		}`),
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
		// MaxRunTime: nobody cancels an abandoned task, so say how long this tool may run. The
		// longest call its arguments allow is 50 steps of 60s.
		Task: &mcp.TaskOptions{PromoteAfter: 2 * time.Second, PollInterval: 2 * time.Second, MaxRunTime: time.Hour},
	}
}
