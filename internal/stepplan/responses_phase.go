package stepplan

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"
)

var browserCompleteMarkerPattern = regexp.MustCompile(`^::browser-complete\{title="[^"]+"\}$`)

func normalizeResponsesCompletionPhase(payload []byte) []byte {
	var response map[string]json.RawMessage
	if json.Unmarshal(payload, &response) != nil || response == nil {
		return payload
	}
	if !normalizeResponsesOutputPhase(response) {
		return payload
	}
	updated, err := json.Marshal(response)
	if err != nil {
		return payload
	}
	return updated
}

func normalizeResponsesOutputPhase(response map[string]json.RawMessage) bool {
	raw, ok := response["output"]
	if !ok || len(raw) == 0 {
		return false
	}
	var output []map[string]json.RawMessage
	if json.Unmarshal(raw, &output) != nil {
		return false
	}
	changed := false
	for _, item := range output {
		if markBrowserCompleteItem(item) {
			changed = true
		}
	}
	if !changed {
		return false
	}
	encoded, err := json.Marshal(output)
	if err != nil {
		return false
	}
	response["output"] = encoded
	return true
}

func markBrowserCompleteItem(item map[string]json.RawMessage) bool {
	if rawString(item["type"]) != "message" {
		return false
	}
	if role := rawString(item["role"]); role != "" && role != "assistant" {
		return false
	}
	raw, ok := item["content"]
	if !ok || len(raw) == 0 {
		return false
	}
	var content []map[string]json.RawMessage
	if json.Unmarshal(raw, &content) != nil {
		return false
	}
	var text strings.Builder
	for _, part := range content {
		switch rawString(part["type"]) {
		case "output_text", "text":
			text.WriteString(rawString(part["text"]))
		}
	}
	if !browserCompleteMarkerPattern.MatchString(strings.TrimSpace(text.String())) {
		return false
	}
	if rawString(item["phase"]) == "commentary" {
		return false
	}
	item["phase"] = json.RawMessage(`"commentary"`)
	return true
}

func normalizeResponsesEventPhase(eventBytes []byte) ([]byte, bool) {
	if len(eventBytes) == 0 {
		return eventBytes, false
	}
	lines := bytes.Split(eventBytes, []byte("\n"))
	modified := false
	for i, line := range lines {
		payload, ok := bytes.CutPrefix(bytes.TrimSpace(line), []byte("data:"))
		if !ok {
			continue
		}
		jsonPart := bytes.TrimSpace(payload)
		if len(jsonPart) == 0 || jsonPart[0] != '{' {
			continue
		}
		var event map[string]json.RawMessage
		if json.Unmarshal(jsonPart, &event) != nil || event == nil {
			continue
		}
		changed := false
		if rawItem, ok := event["item"]; ok {
			var item map[string]json.RawMessage
			if json.Unmarshal(rawItem, &item) == nil && markBrowserCompleteItem(item) {
				if encoded, err := json.Marshal(item); err == nil {
					event["item"] = encoded
					changed = true
				}
			}
		}
		if rawResponse, ok := event["response"]; ok {
			var response map[string]json.RawMessage
			if json.Unmarshal(rawResponse, &response) == nil && normalizeResponsesOutputPhase(response) {
				if encoded, err := json.Marshal(response); err == nil {
					event["response"] = encoded
					changed = true
				}
			}
		}
		if !changed {
			continue
		}
		updated, err := json.Marshal(event)
		if err != nil {
			continue
		}
		lines[i] = append([]byte("data: "), updated...)
		modified = true
	}
	if !modified {
		return eventBytes, false
	}
	return bytes.Join(lines, []byte("\n")), true
}
