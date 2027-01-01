package stepplan

import (
	"encoding/json"
	"strings"
)

func normalizeStepPlanRequestCompatibility(body map[string]json.RawMessage, model string) {
	normalizeStepPlanServiceTier(body)
	normalizeStepPlanReasoningEffort(body, model)
}

func normalizeStepPlanServiceTier(body map[string]json.RawMessage) {
	raw, ok := body["service_tier"]
	if !ok {
		return
	}
	if strings.EqualFold(strings.TrimSpace(rawString(raw)), "ultrafast") {
		body["service_tier"] = json.RawMessage(`"priority"`)
	}
}

func normalizeStepPlanReasoningEffort(body map[string]json.RawMessage, model string) {
	if raw, ok := body["reasoning_effort"]; ok {
		if normalized, changed := normalizeStepPlanEffort(model, rawString(raw)); changed {
			body["reasoning_effort"], _ = json.Marshal(normalized)
		}
	}
	raw, ok := body["reasoning"]
	if !ok || len(raw) == 0 {
		return
	}
	var reasoning map[string]json.RawMessage
	if json.Unmarshal(raw, &reasoning) != nil {
		return
	}
	effort, ok := reasoning["effort"]
	if !ok {
		return
	}
	normalized, changed := normalizeStepPlanEffort(model, rawString(effort))
	if !changed {
		return
	}
	reasoning["effort"], _ = json.Marshal(normalized)
	if encoded, err := json.Marshal(reasoning); err == nil {
		body["reasoning"] = encoded
	}
}

func normalizeStepPlanEffort(model, effort string) (string, bool) {
	normalized := strings.ToLower(strings.TrimSpace(effort))
	if isDeepSeekModel(model) {
		switch normalized {
		case "minimal":
			return "low", true
		case "medium":
			return "high", true
		case "xhigh", "ultra":
			return "max", true
		}
		return normalized, false
	}
	if normalized == "ultra" {
		return "max", true
	}
	if normalized == "minimal" {
		return "low", true
	}
	return normalized, false
}

func withStepPlanCompatibilityEfforts(model string, efforts []string) []string {
	aliases := []string{"minimal", "ultra"}
	if isDeepSeekModel(model) {
		aliases = []string{"minimal", "medium", "xhigh", "ultra"}
	}
	normalized := append([]string(nil), efforts...)
	for _, alias := range aliases {
		found := false
		for _, effort := range normalized {
			if effort == alias {
				found = true
				break
			}
		}
		if !found {
			normalized = append(normalized, alias)
		}
	}
	return normalized
}
