package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/spirilis/generic-go-mcp/mcp"
	"github.com/spirilis/generic-go-mcp/transport"
)

type envelope struct {
	Result json.RawMessage     `json:"result"`
	Error  *transport.RPCError `json:"error"`
}

func rpc(t *testing.T, srv *mcp.Server, method string, params map[string]interface{}) map[string]interface{} {
	t.Helper()
	body, _ := json.Marshal(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	w := transport.NewBufferedResponseWriter()
	srv.HandleMessage(context.Background(), body, w)
	var env envelope
	if err := json.Unmarshal(w.Message(), &env); err != nil || env.Error != nil {
		t.Fatalf("%s: %v %+v (%s)", method, err, env.Error, w.Message())
	}
	var out map[string]interface{}
	_ = json.Unmarshal(env.Result, &out)
	return out
}

func meta(caps map[string]interface{}) map[string]interface{} {
	return map[string]interface{}{
		"io.modelcontextprotocol/protocolVersion":    mcp.ProtocolVersion,
		"io.modelcontextprotocol/clientCapabilities": caps,
	}
}

func text(t *testing.T, res map[string]interface{}) string {
	t.Helper()
	content, _ := res["content"].([]interface{})
	if len(content) != 1 {
		t.Fatalf("no single content in %v", res)
	}
	s, _ := content[0].(map[string]interface{})["text"].(string)
	return s
}

func newSlowReportServer(t *testing.T, promoteAfter time.Duration) *mcp.Server {
	t.Helper()
	reg := mcp.NewToolRegistry()
	def := GetSlowReportToolDefinition()
	def.Task.PromoteAfter = promoteAfter
	reg.Register(def, mcp.WithHooks(SlowReportTool, SlowReportHooks))
	srv := mcp.NewServer(reg, mcp.NewResourceRegistry(), &mcp.ServerConfig{Tasks: &mcp.TaskConfig{}})
	t.Cleanup(func() { _ = srv.Close(context.Background()) })
	return srv
}

var (
	elicitation = map[string]interface{}{"elicitation": map[string]interface{}{}}
	withTasks   = map[string]interface{}{
		"elicitation": map[string]interface{}{},
		"extensions":  map[string]interface{}{mcp.TasksExtensionID: map[string]interface{}{}},
	}
	args       = map[string]interface{}{"steps": 2, "step_ms": 1}
	includeRaw = map[string]interface{}{"raw": map[string]interface{}{"action": "accept", "content": map[string]interface{}{"include_raw": true}}}
)

func TestSlowReportWithNeitherTasksNorElicitation(t *testing.T) {
	srv := newSlowReportServer(t, time.Hour)
	res := rpc(t, srv, "tools/call", map[string]interface{}{"_meta": meta(map[string]interface{}{}), "name": "slow_report", "arguments": args})
	if got := text(t, res); got != "Report: 2 steps completed, 2 samples collected." {
		t.Errorf("got %q", got)
	}
}

func TestSlowReportBlockingWithElicitation(t *testing.T) {
	srv := newSlowReportServer(t, time.Hour)
	ask := rpc(t, srv, "tools/call", map[string]interface{}{"_meta": meta(elicitation), "name": "slow_report", "arguments": args})
	if ask["resultType"] != mcp.ResultTypeInputRequired {
		t.Fatalf("want input_required, got %v", ask)
	}
	res := rpc(t, srv, "tools/call", map[string]interface{}{
		"_meta": meta(elicitation), "name": "slow_report", "arguments": args,
		"inputResponses": includeRaw, "requestState": ask["requestState"],
	})
	if got := text(t, res); !strings.Contains(got, "Raw samples: sample-01, sample-02") {
		t.Errorf("got %q", got)
	}
}

func TestSlowReportAsTask(t *testing.T) {
	srv := newSlowReportServer(t, 0)
	handle := rpc(t, srv, "tools/call", map[string]interface{}{"_meta": meta(withTasks), "name": "slow_report", "arguments": args})
	id, _ := handle["taskId"].(string)
	if handle["resultType"] != mcp.ResultTypeTask || id == "" {
		t.Fatalf("want a task handle, got %v", handle)
	}
	poll := func() map[string]interface{} {
		deadline := time.Now().Add(5 * time.Second)
		for {
			got := rpc(t, srv, "tasks/get", map[string]interface{}{"_meta": meta(withTasks), "taskId": id})
			if got["status"] != mcp.TaskStatusWorking || time.Now().After(deadline) {
				return got
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	if got := poll(); got["status"] != mcp.TaskStatusInputRequired {
		t.Fatalf("want input_required, got %v", got)
	}
	rpc(t, srv, "tasks/update", map[string]interface{}{"_meta": meta(withTasks), "taskId": id, "inputResponses": includeRaw})
	got := poll()
	result, _ := got["result"].(map[string]interface{})
	if got["status"] != mcp.TaskStatusCompleted || !strings.Contains(text(t, result), "Raw samples") {
		t.Errorf("finished task: %v", got)
	}
}
