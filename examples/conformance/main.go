// Command conformance serves the fixture tools the official MCP conformance suite
// (@modelcontextprotocol/conformance) calls by name, so its server scenarios for the Tasks
// extension (tasks-*) and for Multi Round-Trip Requests (input-required-result-*) can run
// against this library:
//
//	go run ./examples/conformance -port 3001 &
//	npx @modelcontextprotocol/conformance@alpha server --url http://127.0.0.1:3001/mcp \
//	    --scenario tasks-lifecycle --force
//
// Test-only: no auth, tools that sleep, fail and panic on purpose. The Skills scenarios run
// against examples/go-mcp instead (see CLAUDE.md).
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/spirilis/generic-go-mcp/logging"
	"github.com/spirilis/generic-go-mcp/mcp"
	"github.com/spirilis/generic-go-mcp/transport"
)

var (
	object    = json.RawMessage(`{"type":"object"}`)
	nameForm  = json.RawMessage(`{"type":"object","properties":{"name":{"type":"string"}},"required":["name"]}`)
	colorForm = json.RawMessage(`{"type":"object","properties":{"color":{"type":"string"}},"required":["color"]}`)
	okForm    = json.RawMessage(`{"type":"object","properties":{"confirm":{"type":"boolean"}},"required":["confirm"]}`)
)

func text(format string, args ...interface{}) *mcp.ToolCallResult {
	return &mcp.ToolCallResult{Content: []mcp.Content{mcp.Text(fmt.Sprintf(format, args...))}}
}

func schema(props string) json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{` + props + `}}`)
}

// answeredName reads content.name from an accepted elicitation answer.
func answeredName(req *mcp.ToolRequest, key string) (string, bool) {
	ans, ok := req.ElicitResponse(key)
	if !ok || !ans.Accepted() {
		return "", false
	}
	var c struct {
		Name string `json:"name"`
	}
	_ = json.Unmarshal(ans.Content, &c)
	return c.Name, c.Name != ""
}

func samplingRequest(question string) json.RawMessage {
	raw, _ := json.Marshal(map[string]interface{}{
		"method": "sampling/createMessage",
		"params": map[string]interface{}{
			"messages":  []interface{}{map[string]interface{}{"role": "user", "content": map[string]string{"type": "text", "text": question}}},
			"maxTokens": 50,
		},
	})
	return raw
}

var rootsRequest = json.RawMessage(`{"method":"roots/list","params":{}}`)

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-time.After(d):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func register(reg *mcp.ToolRegistry) {
	// --- Tasks extension fixtures (tasks-* scenarios) ---
	reg.Register(mcp.Tool{Name: "greet", Description: "Sync-only: Hello, {name}!", InputSchema: schema(`"name":{"type":"string"}`)},
		func(ctx context.Context, req *mcp.ToolRequest) (mcp.Result, error) {
			var a struct{ Name string }
			_ = req.BindArguments(&a)
			return text("Hello, %s!", a.Name), nil
		})
	reg.Register(mcp.Tool{Name: "slow_compute", Description: "Sleeps `seconds`, then answers.",
		InputSchema: schema(`"seconds":{"type":"number"},"label":{"type":"string"}`), Task: &mcp.TaskOptions{PollInterval: 200 * time.Millisecond}},
		func(ctx context.Context, req *mcp.ToolRequest) (mcp.Result, error) {
			var a struct {
				Seconds float64
				Label   string
			}
			_ = req.BindArguments(&a)
			mcp.SetTaskStatus(ctx, "computing "+a.Label)
			if err := sleep(ctx, time.Duration(a.Seconds*float64(time.Second))); err != nil {
				return nil, err
			}
			return text("computed %s after %gs", a.Label, a.Seconds), nil
		})
	reg.Register(mcp.Tool{Name: "failing_job", Description: "Returns a tool execution error after ~1s.", InputSchema: object,
		Task: &mcp.TaskOptions{PollInterval: 200 * time.Millisecond}},
		func(ctx context.Context, req *mcp.ToolRequest) (mcp.Result, error) {
			if err := sleep(ctx, time.Second); err != nil {
				return nil, err
			}
			return mcp.ErrorResultf("the job failed, as it always does"), nil
		})
	reg.Register(mcp.Tool{Name: "protocol_error_job", Description: "Panics into a protocol error.", InputSchema: object,
		Task: &mcp.TaskOptions{PollInterval: 200 * time.Millisecond}},
		func(ctx context.Context, req *mcp.ToolRequest) (mcp.Result, error) {
			panic("protocol_error_job panics on purpose")
		})
	reg.Register(mcp.Tool{Name: "confirm_delete", Description: "Asks to confirm, then deletes `filename`.",
		InputSchema: schema(`"filename":{"type":"string"}`), Task: &mcp.TaskOptions{PollInterval: 200 * time.Millisecond}},
		mcp.WithHooks(func(ctx context.Context, req *mcp.ToolRequest) (mcp.Result, error) {
			var a struct{ Filename string }
			_ = req.BindArguments(&a)
			return req.NeedInputThen("confirm", a.Filename, mcp.InputRequests{
				"confirm": mcp.NewElicitRequest("form", "Delete "+a.Filename+"?", okForm)})
		}, mcp.Hooks{"confirm": func(ctx context.Context, req *mcp.ToolRequest) (mcp.Result, error) {
			var file string
			_ = req.BindState(&file)
			if ans, ok := req.ElicitResponse("confirm"); !ok || !ans.Accepted() {
				return mcp.ErrorResultf("not deleted"), nil
			}
			return text("deleted %s", file), nil
		}}))
	reg.Register(mcp.Tool{Name: "multi_input", Description: "Asks two questions at once.", InputSchema: object,
		Task: &mcp.TaskOptions{PollInterval: 200 * time.Millisecond}},
		mcp.WithHooks(func(ctx context.Context, req *mcp.ToolRequest) (mcp.Result, error) {
			return req.NeedInputThen("both", nil, mcp.InputRequests{
				"first":  mcp.NewElicitRequest("form", "First?", nameForm),
				"second": mcp.NewElicitRequest("form", "Second?", nameForm)})
		}, mcp.Hooks{"both": func(ctx context.Context, req *mcp.ToolRequest) (mcp.Result, error) {
			a, _ := answeredName(req, "first")
			b, _ := answeredName(req, "second")
			return text("got %s and %s", a, b), nil
		}}))
	// MRTR first, then a task: round 1 asks inline (inside PromoteAfter); the hook outlives
	// PromoteAfter, so round 2 answers with a task handle.
	reg.Register(mcp.Tool{Name: "test_tool_with_task", Description: "Asks a name, then works as a task.", InputSchema: object,
		Task: &mcp.TaskOptions{PromoteAfter: 300 * time.Millisecond, PollInterval: 200 * time.Millisecond}},
		mcp.WithHooks(func(ctx context.Context, req *mcp.ToolRequest) (mcp.Result, error) {
			if !req.ClientCapabilities.HasElicitation() {
				return mcp.ErrorResultf("this tool asks for your name and needs elicitation"), nil
			}
			return req.NeedInputThen("work", nil, mcp.InputRequests{"user_name": mcp.NewElicitRequest("form", "What is your name?", nameForm)})
		}, mcp.Hooks{"work": func(ctx context.Context, req *mcp.ToolRequest) (mcp.Result, error) {
			name, ok := answeredName(req, "user_name")
			if !ok {
				return mcp.ErrorResultf("no name given"), nil
			}
			if err := sleep(ctx, time.Second); err != nil {
				return nil, err
			}
			return text("Hello, %s! (finished as a task)", name), nil
		}}))

	// --- server-stateless diagnostic fixtures ---
	// Needs sampling the client never declares: -32021 with requiredCapabilities {"sampling":{}}.
	reg.Register(mcp.Tool{Name: "test_missing_capability", InputSchema: object},
		func(ctx context.Context, req *mcp.ToolRequest) (mcp.Result, error) {
			return req.NeedInput(mcp.InputRequests{"answer": samplingRequest("Say hello.")})
		})
	reg.Register(mcp.Tool{Name: "test_streaming_elicitation", InputSchema: object},
		func(ctx context.Context, req *mcp.ToolRequest) (mcp.Result, error) {
			if name, ok := answeredName(req, "user_name"); ok {
				return text("Hello, %s!", name), nil
			}
			return req.NeedInput(mcp.InputRequests{"user_name": mcp.NewElicitRequest("form", "What is your name?", nameForm)})
		})
	reg.Register(mcp.Tool{Name: "test_logging_tool", InputSchema: object},
		func(ctx context.Context, req *mcp.ToolRequest) (mcp.Result, error) {
			return text("did some work; this library never sends notifications/message"), nil
		})
	reg.Register(mcp.Tool{Name: "test_trigger_tool_change", InputSchema: object},
		func(ctx context.Context, req *mcp.ToolRequest) (mcp.Result, error) {
			if !reg.Unregister("test_dynamic_tool") {
				reg.Register(mcp.Tool{Name: "test_dynamic_tool", InputSchema: object},
					func(context.Context, *mcp.ToolRequest) (mcp.Result, error) { return text("dynamic"), nil })
			}
			return text("tool list changed"), nil
		})

	// --- MRTR fixtures (input-required-result-* scenarios) ---
	reg.Register(mcp.Tool{Name: "test_input_required_result_elicitation", InputSchema: object},
		func(ctx context.Context, req *mcp.ToolRequest) (mcp.Result, error) {
			if name, ok := answeredName(req, "user_name"); ok {
				return text("Hello, %s!", name), nil
			}
			return req.NeedInput(mcp.InputRequests{"user_name": mcp.NewElicitRequest("form", "What is your name?", nameForm)})
		})
	reg.Register(mcp.Tool{Name: "test_input_required_result_sampling", InputSchema: object},
		func(ctx context.Context, req *mcp.ToolRequest) (mcp.Result, error) {
			if raw, ok := req.InputResponses["answer"]; ok {
				var m struct {
					Content struct{ Text string } `json:"content"`
				}
				_ = json.Unmarshal(raw, &m)
				return text("The model said: %s", m.Content.Text), nil
			}
			return req.NeedInput(mcp.InputRequests{"answer": samplingRequest("What is the capital of France?")})
		})
	reg.Register(mcp.Tool{Name: "test_input_required_result_list_roots", InputSchema: object},
		func(ctx context.Context, req *mcp.ToolRequest) (mcp.Result, error) {
			if raw, ok := req.InputResponses["roots"]; ok {
				var r struct {
					Roots []struct{ URI string } `json:"roots"`
				}
				_ = json.Unmarshal(raw, &r)
				return text("%d root(s)", len(r.Roots)), nil
			}
			return req.NeedInput(mcp.InputRequests{"roots": rootsRequest})
		})
	reg.Register(mcp.Tool{Name: "test_input_required_result_request_state", InputSchema: object},
		func(ctx context.Context, req *mcp.ToolRequest) (mcp.Result, error) {
			if ans, ok := req.ElicitResponse("confirm"); ok && ans.Accepted() {
				return text("confirmed"), nil
			}
			return req.NeedInput(mcp.InputRequests{"confirm": mcp.NewElicitRequest("form", "Continue?", okForm)})
		})
	reg.Register(mcp.Tool{Name: "test_input_required_result_tampered_state", InputSchema: object},
		func(ctx context.Context, req *mcp.ToolRequest) (mcp.Result, error) {
			if ans, ok := req.ElicitResponse("confirm"); ok && ans.Accepted() {
				return text("confirmed"), nil
			}
			return req.NeedInput(mcp.InputRequests{"confirm": mcp.NewElicitRequest("form", "Continue?", okForm)})
		})
	reg.Register(mcp.Tool{Name: "test_input_required_result_multiple_inputs", InputSchema: object},
		func(ctx context.Context, req *mcp.ToolRequest) (mcp.Result, error) {
			_, a := req.InputResponses["name"]
			_, b := req.InputResponses["answer"]
			_, c := req.InputResponses["roots"]
			if a && b && c {
				return text("all three answered"), nil
			}
			return req.NeedInput(mcp.InputRequests{
				"name":   mcp.NewElicitRequest("form", "What is your name?", nameForm),
				"answer": samplingRequest("Say hello."),
				"roots":  rootsRequest,
			})
		})
	// Three rounds. Each MRTR retry carries only the latest answers, so the name gathered in
	// round 2 rides in the continuation's state to round 3 (and every continuation's
	// requestState is fresh: it carries a nonce).
	reg.Register(mcp.Tool{Name: "test_input_required_result_multi_round", InputSchema: object},
		mcp.WithHooks(func(ctx context.Context, req *mcp.ToolRequest) (mcp.Result, error) {
			return req.NeedInputThen("name", nil, mcp.InputRequests{"name": mcp.NewElicitRequest("form", "What is your name?", nameForm)})
		}, mcp.Hooks{
			"name": func(ctx context.Context, req *mcp.ToolRequest) (mcp.Result, error) {
				name, ok := answeredName(req, "name")
				if !ok {
					return mcp.ErrorResultf("no name given"), nil
				}
				return req.NeedInputThen("color", name, mcp.InputRequests{"color": mcp.NewElicitRequest("form", "Favourite color?", colorForm)})
			},
			"color": func(ctx context.Context, req *mcp.ToolRequest) (mcp.Result, error) {
				var name string
				_ = req.BindState(&name)
				ans, ok := req.ElicitResponse("color")
				if !ok || !ans.Accepted() {
					return mcp.ErrorResultf("no color given"), nil
				}
				var c struct{ Color string }
				_ = json.Unmarshal(ans.Content, &c)
				return text("%s likes %s", name, c.Color), nil
			},
		}))
	// Asks through whatever the request declared: elicitation if it can, else sampling.
	reg.Register(mcp.Tool{Name: "test_input_required_result_capabilities", InputSchema: object},
		func(ctx context.Context, req *mcp.ToolRequest) (mcp.Result, error) {
			if len(req.InputResponses) > 0 {
				return text("answered"), nil
			}
			switch {
			case req.ClientCapabilities.HasElicitation():
				return req.NeedInput(mcp.InputRequests{"name": mcp.NewElicitRequest("form", "What is your name?", nameForm)})
			case req.ClientCapabilities.HasSampling():
				return req.NeedInput(mcp.InputRequests{"answer": samplingRequest("Say hello.")})
			}
			return mcp.ErrorResultf("this tool needs elicitation or sampling"), nil
		})
}

func main() {
	host := flag.String("host", "127.0.0.1", "bind address")
	port := flag.Int("port", 3001, "port")
	flag.Parse()
	logging.Initialize("info", "text", os.Stderr)

	reg := mcp.NewToolRegistry()
	register(reg)
	srv := mcp.NewServer(reg, mcp.NewResourceRegistry(), &mcp.ServerConfig{
		Name: "generic-go-mcp-conformance", Version: "0.0.0",
		Tasks: &mcp.TaskConfig{PollInterval: 200 * time.Millisecond},
	})
	trans := transport.NewHTTPTransport(transport.HTTPTransportConfig{Host: *host, Port: *port})
	if err := trans.Start(srv); err != nil {
		logging.Error("start", "error", err)
		os.Exit(1)
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	<-sig
	_ = trans.Stop()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Close(ctx)
}
