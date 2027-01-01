package stepplan

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestWithStepPlanCompatibilityEfforts(t *testing.T) {
	for _, test := range []struct {
		name     string
		model    string
		efforts  []string
		expected string
	}{
		{name: "deepseek", model: "deepseek-v4.1-flash", efforts: []string{"none", "low", "high", "max"}, expected: "none,low,high,max,minimal,medium,xhigh,ultra"},
		{name: "step", model: "step-5", efforts: []string{"low", "medium", "high", "xhigh", "max"}, expected: "low,medium,high,xhigh,max,minimal,ultra"},
		{name: "dedupe", model: "step-5", efforts: []string{"low", "ultra"}, expected: "low,ultra,minimal"},
	} {
		t.Run(test.name, func(t *testing.T) {
			actual := withStepPlanCompatibilityEfforts(test.model, test.efforts)
			if strings.Join(actual, ",") != test.expected {
				t.Fatalf("expected %s, got %s", test.expected, strings.Join(actual, ","))
			}
		})
	}
}

func TestResponsesRequestBodyNormalizesCodexCompatibility(t *testing.T) {
	payload := []byte(`{"model":"step-plan/deepseek-v4.1-flash","input":"hi","reasoning":{"effort":"ultra","summary":"auto"},"service_tier":"ultrafast","prompt_cache_key":"cache-1"}`)
	out, err := responsesRequestBody(payload, "deepseek-v4.1-flash", false)
	if err != nil {
		t.Fatalf("responsesRequestBody: %v", err)
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(out, &body); err != nil {
		t.Fatalf("unmarshal body: %v", err)
	}
	if rawString(body["service_tier"]) != "priority" {
		t.Fatalf("expected service_tier priority, got %s", rawString(body["service_tier"]))
	}
	var reasoning map[string]json.RawMessage
	if err := json.Unmarshal(body["reasoning"], &reasoning); err != nil {
		t.Fatalf("unmarshal reasoning: %v", err)
	}
	if rawString(reasoning["effort"]) != "max" || rawString(reasoning["summary"]) != "auto" {
		t.Fatalf("unexpected reasoning: %s", string(body["reasoning"]))
	}
	if rawString(body["prompt_cache_key"]) != "cache-1" {
		t.Fatal("prompt_cache_key must be preserved")
	}
}

func TestResponsesRequestBodyNormalizesDeepSeekEffortLevels(t *testing.T) {
	for input, expected := range map[string]string{
		"minimal": "low",
		"medium":  "high",
		"xhigh":   "max",
		"ultra":   "max",
		"high":    "high",
	} {
		t.Run(input, func(t *testing.T) {
			payload, err := json.Marshal(map[string]any{"input": "hi", "reasoning": map[string]any{"effort": input}})
			if err != nil {
				t.Fatalf("marshal payload: %v", err)
			}
			out, err := responsesRequestBody(payload, "deepseek-v4.1-flash", false)
			if err != nil {
				t.Fatalf("responsesRequestBody: %v", err)
			}
			var body map[string]json.RawMessage
			if err := json.Unmarshal(out, &body); err != nil {
				t.Fatalf("unmarshal body: %v", err)
			}
			var reasoning map[string]json.RawMessage
			if err := json.Unmarshal(body["reasoning"], &reasoning); err != nil {
				t.Fatalf("unmarshal reasoning: %v", err)
			}
			if rawString(reasoning["effort"]) != expected {
				t.Fatalf("expected effort %s, got %s", expected, rawString(reasoning["effort"]))
			}
		})
	}
}

func TestRequestBodyNormalizesChatCompatibility(t *testing.T) {
	for _, test := range []struct {
		name           string
		model          string
		effort         string
		expectedEffort string
	}{
		{name: "deepseek", model: "deepseek-v4.1-flash", effort: "ultra", expectedEffort: "max"},
		{name: "step", model: "step-5", effort: "ultra", expectedEffort: "max"},
		{name: "step xhigh", model: "step-5", effort: "xhigh", expectedEffort: "xhigh"},
	} {
		t.Run(test.name, func(t *testing.T) {
			payload, err := json.Marshal(map[string]any{
				"messages":         []any{map[string]any{"role": "user", "content": "hi"}},
				"reasoning_effort": test.effort,
				"service_tier":     "ultrafast",
			})
			if err != nil {
				t.Fatalf("marshal payload: %v", err)
			}
			out, err := requestBody(payload, test.model, false)
			if err != nil {
				t.Fatalf("requestBody: %v", err)
			}
			var body map[string]json.RawMessage
			if err := json.Unmarshal(out, &body); err != nil {
				t.Fatalf("unmarshal body: %v", err)
			}
			if rawString(body["reasoning_effort"]) != test.expectedEffort {
				t.Fatalf("expected effort %s, got %s", test.expectedEffort, rawString(body["reasoning_effort"]))
			}
			if rawString(body["service_tier"]) != "priority" {
				t.Fatalf("expected service_tier priority, got %s", rawString(body["service_tier"]))
			}
		})
	}
}

func TestResponsesToChatRequestBodyNormalizesUltraEffort(t *testing.T) {
	payload := []byte(`{"input":"hi","reasoning":{"effort":"ultra"}}`)
	out, err := responsesToChatRequestBody(payload, "step-5", false)
	if err != nil {
		t.Fatalf("responsesToChatRequestBody: %v", err)
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(out, &body); err != nil {
		t.Fatalf("unmarshal body: %v", err)
	}
	if rawString(body["reasoning_effort"]) != "max" {
		t.Fatalf("expected reasoning_effort max, got %s", rawString(body["reasoning_effort"]))
	}
}
