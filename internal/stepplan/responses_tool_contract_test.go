package stepplan

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wenbaolu6666-design/cpa-plugin-step-plan/internal/pluginabi"
	"github.com/wenbaolu6666-design/cpa-plugin-step-plan/internal/pluginapi"
)

const fixtureNamespaceTool = `{"type":"namespace","name":"diag_fixture","description":"A synthetic fixture only","tools":[{"type":"function","name":"read_fixture_value","description":"Read a fixed fixture","parameters":{"type":"object","properties":{},"additionalProperties":false}}]}`
const fixtureNamespaceChoice = `{"type":"function","name":"read_fixture_value","namespace":"diag_fixture"}`
const fixtureChatName = "diag_fixture__read_fixture_value"

func TestOfficialResponsesToolCatalogWireFormats(t *testing.T) {
	const user = `{"type":"message","role":"user","content":[{"type":"input_text","text":"test"}]}`
	for _, tc := range []struct {
		name, request, wantTool, wantChoice string
	}{
		{"namespace declaration", `{"tools":[` + fixtureNamespaceTool + `],"tool_choice":` + fixtureNamespaceChoice + `,"input":[` + user + `]}`, fixtureChatName, fixtureChatName},
		{"Responses Lite additional tools", `{"input":[{"type":"additional_tools","tools":[` + fixtureNamespaceTool + `]},` + user + `],"tool_choice":` + fixtureNamespaceChoice + `}`, fixtureChatName, fixtureChatName},
		{"legacy flat tool", `{"tools":[{"type":"function","name":"fixture_flat","parameters":{"type":"object"}}],"tool_choice":"auto","input":[` + user + `]}`, "fixture_flat", ""},
		{"flat named tool choice", `{"tools":[{"type":"function","name":"fixture_flat","parameters":{"type":"object"}}],"tool_choice":{"type":"function","name":"fixture_flat"},"input":[` + user + `]}`, "fixture_flat", "fixture_flat"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, err := responsesToChatRequestBody([]byte(tc.request), "step-5", true)
			if err != nil {
				t.Fatal(err)
			}
			var request struct {
				Tools []struct {
					Function struct{ Name string } `json:"function"`
				} `json:"tools"`
				Choice  json.RawMessage `json:"tool_choice"`
				Options struct {
					Usage bool `json:"include_usage"`
				} `json:"stream_options"`
			}
			if err := json.Unmarshal(data, &request); err != nil || len(request.Tools) != 1 || request.Tools[0].Function.Name != tc.wantTool || !request.Options.Usage {
				t.Fatalf("incorrect official wire tool or streaming options: %s, %v", data, err)
			}
			if tc.wantChoice == "" {
				if string(request.Choice) != `"auto"` {
					t.Fatalf("legacy tool choice changed: %s", request.Choice)
				}
			} else {
				var choice struct {
					Type     string
					Function struct{ Name string }
				}
				if err := json.Unmarshal(request.Choice, &choice); err != nil || choice.Type != "function" || choice.Function.Name != tc.wantChoice {
					t.Fatalf("incorrect named tool choice: %s, %v", request.Choice, err)
				}
			}
		})
	}
}

func TestOfficialResponsesNamespaceStreamsCommentaryThenContinues(t *testing.T) {
	var requestCount atomic.Int32
	release := make(chan struct{})
	var once sync.Once
	advance := func() { once.Do(func() { close(release) }) }
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/step_plan/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		requestNum := requestCount.Add(1)
		var req struct {
			Tools    []struct{ Function struct{ Name string } }
			Messages []struct {
				Role       string
				Content    json.RawMessage
				ToolCallID string `json:"tool_call_id"`
				ToolCalls  []struct {
					ID       string
					Function struct {
						Name      string
						Arguments string
					}
				} `json:"tool_calls"`
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Tools) != 1 || req.Tools[0].Function.Name != fixtureChatName {
			t.Errorf("Step upstream did not receive declared namespace function: %+v %v", req.Tools, err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if requestNum == 1 {
			fmt.Fprint(w, chatFixturePrefix+`"choices":[{"index":0,"delta":{"content":"I will check."},"finish_reason":null}]}`+"\n\n")
			w.(http.Flusher).Flush()
			select {
			case <-release:
			case <-r.Context().Done():
				return
			case <-time.After(3 * time.Second):
				t.Error("commentary was not emitted before the next upstream chunk")
				return
			}
			fmt.Fprint(w, chatFixturePrefix+`"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_fixture","type":"function","function":{"name":"`+fixtureChatName+`","arguments":"{"}}]},"finish_reason":null}]}`+"\n\n")
			fmt.Fprint(w, chatFixturePrefix+`"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"}"}}]},"finish_reason":"tool_calls"}]}`+"\n\n")
		} else {
			var foundCall, foundOutput bool
			for _, msg := range req.Messages {
				for _, call := range msg.ToolCalls {
					foundCall = foundCall || (msg.Role == "assistant" && call.ID == "call_fixture" && call.Function.Name == fixtureChatName && call.Function.Arguments == "{}")
				}
				foundOutput = foundOutput || (msg.Role == "tool" && msg.ToolCallID == "call_fixture" && string(msg.Content) == `"SYNTHETIC-VALUE"`)
			}
			if !foundCall || !foundOutput {
				t.Errorf("namespace call or its result absent from follow-up: %+v", req.Messages)
			}
			fmt.Fprint(w, chatFixturePrefix+`"choices":[{"index":0,"delta":{"content":"SYNTHETIC-VALUE"},"finish_reason":"stop"}]}`+"\n\n")
		}
		fmt.Fprint(w, chatFixtureUsage+chatFixtureDone)
	}))
	defer h.Close()
	defer advance()
	type callback struct {
		Method, StreamID, Error string
		Frame                   []byte
	}
	callbacks := make(chan callback, 96)
	p := NewPlugin(func(method string, data []byte) ([]byte, error) {
		var frame struct {
			StreamID string `json:"stream_id"`
			Error    string `json:"error"`
			Payload  []byte `json:"payload"`
		}
		if err := json.Unmarshal(data, &frame); err != nil {
			return nil, err
		}
		callbacks <- callback{method, frame.StreamID, frame.Error, frame.Payload}
		return []byte(`{"ok":true}`), nil
	})
	defer p.cancel()
	p.apiBase, p.authBase = h.URL+"/step_plan/v1", h.URL
	p.stepCodeLoginPath = filepath.Join(t.TempDir(), "missing")
	const user = `{"type":"message","role":"user","content":[{"type":"input_text","text":"check the fixture"}]}`
	run := func(id, input, choice string, unblock bool) string {
		t.Helper()
		request := marshal(t, executionRequest{ExecutorRequest: pluginapi.ExecutorRequest{Model: modelAlias, Format: "openai-response", SourceFormat: "openai-response", AuthProvider: ProviderID, AuthMetadata: map[string]any{"api_key": "fixtures-only"}, Payload: []byte(`{"tools":[` + fixtureNamespaceTool + `],"tool_choice":` + choice + `,"input":[` + input + `]}`)}, StreamID: id})
		if _, err := p.HandleMethod(pluginabi.MethodExecutorExecuteStream, request); err != nil {
			t.Fatal(err)
		}
		var out strings.Builder
		timeout := time.After(4 * time.Second)
		for {
			select {
			case f := <-callbacks:
				if f.StreamID != id || f.Error != "" {
					t.Fatalf("unexpected stream callback: %+v", f)
				}
				if f.Method == pluginabi.MethodHostStreamClose {
					return out.String()
				}
				out.Write(f.Frame)
				if unblock && strings.Contains(string(f.Frame), `"delta":"I will check."`) {
					advance()
				}
			case <-timeout:
				t.Fatal("timed out waiting for incremental Responses events")
			}
		}
	}
	first := run("fixture-first", user, fixtureNamespaceChoice, true)
	for _, want := range []string{"response.output_text.delta", "response.function_call_arguments.done", `"namespace":"diag_fixture"`, `"name":"read_fixture_value"`, `"call_id":"call_fixture"`, `"arguments":"{}"`} {
		if !strings.Contains(first, want) {
			t.Fatalf("first stream missing %s: %s", want, first)
		}
	}
	if strings.Count(first, "event: response.completed\n") != 1 || strings.Contains(first, "chat.completion.chunk") {
		t.Fatalf("invalid first stream framing: %s", first)
	}
	second := run("fixture-followup", user+`,{"type":"message","role":"assistant","content":[{"type":"output_text","text":"I will check."}]},{"type":"function_call","call_id":"call_fixture","name":"read_fixture_value","namespace":"diag_fixture","arguments":"{}"},{"type":"function_call_output","call_id":"call_fixture","output":"SYNTHETIC-VALUE"}`, `"auto"`, false)
	if !strings.Contains(second, `"delta":"SYNTHETIC-VALUE"`) || strings.Count(second, "event: response.completed\n") != 1 || requestCount.Load() != 2 {
		t.Fatalf("did not continue with the tool result: %s", second)
	}
}
