package stepplan

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestReplayInterruptedFunctionCall(t *testing.T) {
	// Keep the original index without storing a real conversation in the fixture.
	prefix := strings.Repeat(`{"role":"user","content":"中"},`, 666)
	payload := []byte(`{"model":"test","input":[` + prefix + `
        {"type":"function_call","call_id":"broken","name":"","arguments":"{\"city\":"},
        {"type":"function_call_output","call_id":"broken","output":"unsupported call: "},
        {"type":"function_call","call_id":"blank","name":" \t","arguments":"{}"},
        {"type":"function_call","call_id":"kept","namespace":"tools","name":"lookup","arguments":"{\"city\":\"上海\"}"},
        {"type":"function_call_output","call_id":"blank","output":"discard"},
        {"type":"function_call_output","call_id":"kept","output":"result"},
        {"type":"function_call","call_id":"missing"},
        {"type":"function_call_output","call_id":"missing","output":"discard"},
        {"type":"function_call","call_id":"broken","name":"reused","arguments":"{}"},
        {"type":"function_call_output","call_id":"broken","output":"later result"},
        {"type":"custom_tool_call","call_id":"c","name":"apply_patch","input":"..."},
        {"type":"custom_tool_call_output","call_id":"c","output":"ok"},
        {"type":"reasoning","summary":[],"other":9007199254740993},
        {"role":"user","content":"继续"}
    ],"tools":[{"type":"function","name":"lookup"}],"metadata":{"x":"untouched"}}`)
	sent := replayRequest(t, payload)
	var got struct {
		Input    []json.RawMessage `json:"input"`
		Tools    []json.RawMessage `json:"tools"`
		Metadata map[string]string `json:"metadata"`
	}
	if err := json.Unmarshal(sent, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Input) != 674 || len(got.Tools) != 1 || got.Metadata["x"] != "untouched" {
		t.Fatalf("unexpected replay: items=%d tools=%d metadata=%v", len(got.Input), len(got.Tools), got.Metadata)
	}
	for i, want := range []string{`"namespace":"tools"`, "result", "reused", "later result", "custom_tool_call", "custom_tool_call_output", "9007199254740993", "继续"} {
		if !strings.Contains(string(got.Input[666+i]), want) {
			t.Errorf("item %d lost %s", 666+i, want)
		}
	}
	if !strings.Contains(string(got.Input[666]), "上海") || strings.Contains(string(sent), "unsupported call") || strings.Contains(string(sent), "discard") {
		t.Fatal("valid arguments were changed or invalid results survived")
	}
	if !strings.Contains(string(payload), "unsupported call") {
		t.Fatal("original payload was mutated")
	}
}

func TestReplayUnrelatedInput(t *testing.T) {
	for _, input := range []string{`"function_call"`, `[{"role":"user","content":"function_call"}]`, `[{"type":"item_reference","id":"a"},{"type":"function_call_output","call_id":"previous","output":"external"}]`} {
		sent := replayRequest(t, []byte(`{"input":`+input+`}`))
		var got map[string]json.RawMessage
		if err := json.Unmarshal(sent, &got); err != nil || string(got["input"]) != input {
			t.Errorf("unrelated input changed: %s", got["input"])
		}
	}
}

func replayRequest(t *testing.T, raw []byte) []byte {
	t.Helper()
	sent, err := responsesRequestBody(raw, "deepseek-v4.1-flash", true)
	if err != nil {
		t.Fatal(err)
	}
	return sent
}

func TestNativeResponseEventIntegrity(t *testing.T) {
	for _, tc := range []struct {
		name, wire string
		bad        bool
	}{
		{"only done", "data: [DONE]\n\n", true},
		{"arguments then done", "data: {\"type\":\"response.function_call_arguments.delta\",\"delta\":\"{\"}\n\ndata: [DONE]\n\n", true},
		{"item then eof", "data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"message\"}}\n\n", true},
		{"truncated header", "event: response.completed\n", true},
		{"truncated json", "event: response.completed\ndata: {\"type\":\"response.completed\"", true},
		{"text is not terminal", "data: {\"type\":\"response.output_text.delta\",\"delta\":\"response.completed\"}\n\n", true},
		{"unnamed done", "data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"function_call\",\"name\":\" \"}}\n\ndata: {\"type\":\"response.completed\"}\n\n", true},
		{"unnamed snapshot", "data: {\"type\":\"response.completed\",\"response\":{\"output\":[{\"type\":\"function_call\"}]}}\n\n", true},
		{"normal terminal", ": heartbeat\r\n\r\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\r\n\r\ndata: [DONE]\r\n\r\n", false},
		{"terminal without separator", "data: {\"type\":\"response.completed\"}", false},
		{"explicit failure", "data: {\"type\":\"response.failed\"}\n\n", false},
		{"explicit incomplete", "data: {\"type\":\"response.incomplete\"}\n\n", false},
		{"explicit error", "data: {\"type\":\"error\",\"message\":\"upstream\"}\n\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var output string
			err := responsesStreamEvents(strings.NewReader(tc.wire), "subscription", "deepseek-v4.1-flash", func(frame []byte) error { output += string(frame); return nil })
			bad := err != nil
			if bad != tc.bad {
				t.Errorf("reported stream failure=%v, want %v", bad, tc.bad)
			}
			if tc.bad && (strings.Contains(output, "response.completed\"}") && strings.Contains(output, "function_call\"") || strings.Contains(output, "response.output_item.done") && strings.Contains(output, "\"name\":\" \"")) {
				t.Error("published an invalid tool completion")
			}
		})
	}
}

func TestStepFiveReplayKeepsMessagesWithAndWithoutNamespaces(t *testing.T) {
	for _, tools := range []string{"[]", "[" + fixtureNamespaceTool + "]"} {
		original := []byte(`{"input":[{"role":"user","content":"first"},{"type":"function_call","name":"","call_id":"bad","arguments":"{"},{"type":"function_call_output","call_id":"bad","output":"unsupported call: "},{"type":"message","role":"user","content":"second"}],"tools":` + tools + `}`)
		chat, err := responsesToChatRequestBody(original, "step-5", true)
		if err != nil {
			t.Fatal(err)
		}
		chat = applyRequestGuards(chat, original, "openai-response")
		for _, word := range []string{"first", "second"} {
			if !strings.Contains(string(chat), word) {
				t.Errorf("missing text %s: %s", word, chat)
			}
		}
		if strings.Contains(string(chat), "unsupported call") || strings.Contains(string(chat), `"bad"`) {
			t.Fatalf("broken tool replay: %s", chat)
		}
	}
}
