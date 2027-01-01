package stepplan

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/wenbaolu6666-design/cpa-plugin-step-plan/internal/pluginabi"
	"github.com/wenbaolu6666-design/cpa-plugin-step-plan/internal/pluginapi"
)

const (
	chatFixturePrefix      = "data: {\"id\":\"chatcmpl-fixture\",\"object\":\"chat.completion.chunk\",\"created\":123,\"model\":\"step-5\","
	chatFixtureText        = chatFixturePrefix + "\"choices\":[{\"index\":0,\"delta\":{\"content\":\"OK\"},\"finish_reason\":null}]}\n\n"
	chatFixtureStop        = chatFixturePrefix + "\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n"
	chatFixtureUsage       = chatFixturePrefix + "\"choices\":[],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2,\"total_tokens\":5}}\n\n"
	chatFixtureDone        = "data: [DONE]\n\n"
	responseFixtureRequest = `{"model":"step-plan/step-5","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"Reply OK."}]}],"reasoning":{"effort":"max"},"service_tier":"priority"}`
)

func TestStepPlanResponsesWireContract(t *testing.T) {
	var chatRequests, nativeRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/step_plan/v1/chat/completions":
			chatRequests.Add(1)
			var body struct {
				Model    string            `json:"model"`
				Stream   bool              `json:"stream"`
				Messages []json.RawMessage `json:"messages"`
				Input    json.RawMessage   `json:"input"`
				Options  struct {
					IncludeUsage bool `json:"include_usage"`
				} `json:"stream_options"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Messages) != 1 ||
				len(body.Input) != 0 || body.Model != "step-5" {
				t.Errorf("upstream did not receive Chat request: %+v (%v)", body, err)
			}
			if body.Stream {
				if !body.Options.IncludeUsage {
					t.Error("upstream stream should request usage")
				}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, chatFixtureText+chatFixtureStop+chatFixtureUsage+chatFixtureDone)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"id":"chatcmpl-fixture","object":"chat.completion","created":123,"model":"step-5","choices":[{"index":0,"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`)
		case "/v1/responses":
			nativeRequests.Add(1)
			var body map[string]json.RawMessage
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["input"] == nil || body["messages"] != nil {
				t.Errorf("native research endpoint lost Responses input: %v", err)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-native\",\"status\":\"completed\"}}\n\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	type callback struct {
		method  string
		payload []byte
		errMsg  string
	}
	callbacks := make(chan callback, 32)
	p := NewPlugin(func(method string, raw []byte) ([]byte, error) {
		var frame struct {
			Payload []byte `json:"payload"`
			Error   string `json:"error"`
		}
		if err := json.Unmarshal(raw, &frame); err != nil {
			return nil, err
		}
		callbacks <- callback{method, frame.Payload, frame.Error}
		return []byte(`{"ok":true}`), nil
	})
	defer p.cancel()
	p.apiBase, p.authBase = server.URL+"/step_plan/v1", server.URL
	p.stepCodeLoginPath = filepath.Join(t.TempDir(), "isolated-login.json")
	req := executionRequest{
		ExecutorRequest: pluginapi.ExecutorRequest{
			Model: modelAlias, Format: "openai-response", SourceFormat: "openai-response",
			AuthProvider: ProviderID, AuthMetadata: map[string]any{"api_key": "fixture-key"},
			Payload: []byte(responseFixtureRequest),
		},
		StreamID: "step-fixture",
	}
	value, err := p.HandleMethod(pluginabi.MethodExecutorExecute, marshal(t, req))
	if err != nil {
		t.Fatal(err)
	}
	reply := string(value.(pluginapi.ExecutorResponse).Payload)
	for _, expected := range []string{`"object":"response"`, `"status":"completed"`, `"text":"OK"`, `"total_tokens":5`, `"service_tier":"campaign"`} {
		if !strings.Contains(reply, expected) {
			t.Fatalf("nonstream reply missing %s: %s", expected, reply)
		}
	}
	read := func() string {
		var text strings.Builder
		for {
			select {
			case frame := <-callbacks:
				if frame.errMsg != "" {
					t.Fatalf("unexpected stream error: %s", frame.errMsg)
				}
				if frame.method == pluginabi.MethodHostStreamClose {
					return text.String()
				}
				if frame.method != pluginabi.MethodHostStreamEmit || !strings.HasSuffix(string(frame.payload), "\n\n") {
					t.Fatalf("invalid host callback: %+v", frame)
				}
				text.Write(frame.payload)
			case <-time.After(3 * time.Second):
				t.Fatal("no host stream closure")
			}
		}
	}
	if _, err := p.HandleMethod(pluginabi.MethodExecutorExecuteStream, marshal(t, req)); err != nil {
		t.Fatal(err)
	}
	sse := read()
	for _, expected := range []string{"event: response.created\n", "event: response.output_text.delta\n", `"delta":"OK"`, `"total_tokens":5`, `"service_tier":"campaign"`} {
		if !strings.Contains(sse, expected) {
			t.Fatalf("stream missing %s: %s", expected, sse)
		}
	}
	if strings.Count(sse, "event: response.completed\n") != 1 || strings.Contains(sse, "chat.completion.chunk") || strings.Contains(sse, `"service_tier":"priority"`) {
		t.Fatalf("not one Responses terminal: %s", sse)
	}

	req.Model = modelAlias + "-research"
	req.StorageJSON = []byte(fmt.Sprintf(`{"api_key":"fixture-key","api_base":%q}`, server.URL+"/v1"))
	if _, err := p.HandleMethod(pluginabi.MethodExecutorExecuteStream, marshal(t, req)); err != nil {
		t.Fatal(err)
	}
	if native := read(); !strings.Contains(native, `"id":"resp-native"`) || strings.Count(native, "event: response.completed\n") != 1 {
		t.Fatalf("native research Responses route changed: %s", native)
	}
	if chatRequests.Load() != 2 || nativeRequests.Load() != 1 {
		t.Fatal("unexpected upstream fallback or replay")
	}
}

func TestChatAsResponsesTerminalTruth(t *testing.T) {
	for _, tc := range []struct {
		name            string
		stream          string
		brokenTransport bool
		wantTerminal    string
		wantErr         bool
	}{
		{"clean stop without DONE", chatFixtureText + chatFixtureStop + chatFixtureUsage, false, "response.completed", false},
		{"confirmed length stop", chatFixtureText + strings.Replace(chatFixtureStop, "stop", "length", 1) + chatFixtureDone, false, "response.incomplete", false},
		{"partial EOF", chatFixtureText, false, "", true},
		{"usage without finish", chatFixtureText + chatFixtureUsage, false, "", true},
		{"DONE without finish", chatFixtureText + chatFixtureDone, false, "", true},
		{"only DONE", chatFixtureDone, false, "", true},
		{"embedded error despite earlier stop", chatFixtureText + chatFixtureStop + "data: {\"error\":{\"message\":\"private\"}}\n\n" + chatFixtureDone, false, "", true},
		{"transport failure despite finish", chatFixtureText + chatFixtureStop, true, "", true},
		{"tool arguments", chatFixturePrefix + "\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"noop\",\"arguments\":\"{\\\"a\\\":\"}}]}}]}\n\n" +
			chatFixturePrefix + "\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"1}\"}}]}}]}\n\n" +
			strings.Replace(chatFixtureStop, "stop", "tool_calls", 1) + chatFixtureDone, false, "response.completed", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var upstream io.Reader = strings.NewReader(tc.stream)
			if tc.brokenTransport {
				upstream = io.MultiReader(upstream, iotest.ErrReader(io.ErrUnexpectedEOF))
			}
			var sse strings.Builder
			err := chatEventsAsResponses(context.Background(), upstream, "step-5", "campaign", []byte(responseFixtureRequest), nil, func(frame []byte) error {
				sse.Write(frame)
				return nil
			})
			if (err != nil) != tc.wantErr {
				t.Fatalf("unexpected conversion error %v: %s", err, sse.String())
			}
			for _, terminal := range []string{"response.completed", "response.incomplete", "response.failed"} {
				want := 0
				if terminal == tc.wantTerminal {
					want = 1
				}
				if strings.Count(sse.String(), "event: "+terminal+"\n") != want {
					t.Fatalf("wrong terminal count for %s: %s", terminal, sse.String())
				}
			}
			if tc.name == "tool arguments" && (!strings.Contains(sse.String(), "event: response.function_call_arguments.done\n") ||
				!strings.Contains(sse.String(), `"arguments":"{\"a\":1}"`) || !strings.Contains(sse.String(), `"call_id":"call_1"`)) {
				t.Fatalf("tool call was not preserved: %s", sse.String())
			}
		})
	}
}

func TestChatReplyAsResponsesMarksBrowserCompletePhase(t *testing.T) {
	data := []byte(`{"id":"chatcmpl-marker","object":"chat.completion","created":123,"model":"step-5","choices":[{"index":0,"message":{"role":"assistant","content":"::browser-complete{title=\"Test marker\"}"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`)
	converted, err := chatReplyAsResponses(context.Background(), data, "step-5", "campaign", []byte(responseFixtureRequest), []byte(responseFixtureRequest))
	if err != nil {
		t.Fatalf("chatReplyAsResponses: %v", err)
	}
	if !strings.Contains(string(converted), `"phase":"commentary"`) {
		t.Fatalf("expected browser completion marker to be commentary: %s", converted)
	}
}
