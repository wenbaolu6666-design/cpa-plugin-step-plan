package stepplan

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestNormalizeResponsesCompletionPhaseMarksBrowserComplete(t *testing.T) {
	payload := []byte(`{"object":"response","output":[{"type":"message","role":"assistant","phase":null,"content":[{"type":"output_text","text":"::browser-complete{title=\"Test marker\"}"}]},{"type":"message","role":"assistant","phase":null,"content":[{"type":"output_text","text":"normal reply"}]},{"type":"message","role":"assistant","phase":null,"content":[{"type":"output_text","text":"prefix ::browser-complete{title=\"Test marker\"}"}]}]}`)
	updated := normalizeResponsesCompletionPhase(payload)
	var response struct {
		Output []struct {
			Phase *string `json:"phase"`
		} `json:"output"`
	}
	if err := json.Unmarshal(updated, &response); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if len(response.Output) != 3 {
		t.Fatalf("expected 3 output items, got %d", len(response.Output))
	}
	if response.Output[0].Phase == nil || *response.Output[0].Phase != "commentary" {
		t.Fatalf("browser completion marker must be commentary: %s", updated)
	}
	if response.Output[1].Phase != nil {
		t.Fatalf("normal reply phase must remain unchanged: %s", updated)
	}
	if response.Output[2].Phase != nil {
		t.Fatalf("mixed marker text must remain unchanged: %s", updated)
	}
}

func TestNormalizeResponsesEventPhaseMarksItemAndCompleted(t *testing.T) {
	itemFrame := []byte("event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"::browser-complete{title=\\\"Test marker\\\"}\"}]}}\n")
	updated, ok := normalizeResponsesEventPhase(itemFrame)
	if !ok || !strings.Contains(string(updated), `"phase":"commentary"`) {
		t.Fatalf("expected output item phase normalization, got %s", updated)
	}
	completedFrame := []byte("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"::browser-complete{title=\\\"Test marker\\\"}\"}]}]}}\n")
	updated, ok = normalizeResponsesEventPhase(completedFrame)
	if !ok || !strings.Contains(string(updated), `"phase":"commentary"`) {
		t.Fatalf("expected completed response phase normalization, got %s", updated)
	}
}

func TestResponsesStreamEventsMarkBrowserCompletePhase(t *testing.T) {
	stream := "event: response.output_item.done\n" +
		"data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"::browser-complete{title=\\\"Test marker\\\"}\"}]}}\n\n" +
		"event: response.completed\n" +
		"data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"::browser-complete{title=\\\"Test marker\\\"}\"}]}]}}\n\n"
	var emitted [][]byte
	if err := responsesStreamEvents(strings.NewReader(stream), "subscription", "deepseek-v4.1-flash", func(chunk []byte) error {
		emitted = append(emitted, append([]byte(nil), chunk...))
		return nil
	}); err != nil {
		t.Fatalf("responsesStreamEvents: %v", err)
	}
	if len(emitted) != 2 {
		t.Fatalf("expected 2 events, got %d", len(emitted))
	}
	for _, frame := range emitted {
		if !strings.Contains(string(frame), `"phase":"commentary"`) {
			t.Fatalf("stream frame missing commentary phase: %s", frame)
		}
	}
}
