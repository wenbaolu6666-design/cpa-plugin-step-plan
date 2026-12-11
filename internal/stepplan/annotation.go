package stepplan

import (
	"bytes"
	"encoding/json"
	"strings"
)

var annotationMarkers = []string{"::codex-annotation{", ":codex-annotation{"}

type annotationFilter struct {
	pending      string
	inAnnotation bool
}

func newAnnotationFilter() *annotationFilter { return &annotationFilter{} }

func (f *annotationFilter) feed(input string) string {
	f.pending += input
	var out strings.Builder
	for {
		if f.inAnnotation {
			end, ok := annotationObjectEnd(f.pending)
			if !ok {
				return out.String()
			}
			out.WriteString(annotationReplacement(f.pending[:end]))
			f.pending = f.pending[end:]
			f.inAnnotation = false
			continue
		}
		at, markerLen := findAnnotationMarker(f.pending)
		if at < 0 {
			keep := partialAnnotationMarkerSuffix(f.pending)
			if keep < len(f.pending) {
				out.WriteString(f.pending[:len(f.pending)-keep])
			}
			f.pending = f.pending[len(f.pending)-keep:]
			return out.String()
		}
		out.WriteString(f.pending[:at])
		f.pending = f.pending[at+markerLen-1:]
		f.inAnnotation = true
	}
}

func (f *annotationFilter) flush() string {
	if f.inAnnotation {
		f.pending = ""
		f.inAnnotation = false
		return ""
	}
	out := f.pending
	f.pending = ""
	return out
}

func findAnnotationMarker(text string) (int, int) {
	at, length := -1, 0
	for _, marker := range annotationMarkers {
		if index := strings.Index(text, marker); index >= 0 && (at < 0 || index < at) {
			at, length = index, len(marker)
		}
	}
	return at, length
}

func partialAnnotationMarkerSuffix(text string) int {
	keep := 0
	for _, marker := range annotationMarkers {
		limit := len(marker) - 1
		if len(text) < limit {
			limit = len(text)
		}
		for size := limit; size > keep; size-- {
			if strings.HasSuffix(text, marker[:size]) {
				keep = size
				break
			}
		}
	}
	return keep
}

func annotationObjectEnd(text string) (int, bool) {
	depth := 0
	inString := false
	escaped := false
	for index, char := range text {
		if inString {
			if escaped {
				escaped = false
				continue
			}
			if char == '\\' {
				escaped = true
				continue
			}
			if char == '"' {
				inString = false
			}
			continue
		}
		switch char {
		case '"':
			inString = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return index + 1, true
			}
		}
	}
	return 0, false
}

func annotationReplacement(raw string) string {
	var payload struct {
		Items []struct {
			Text string `json:"text"`
		} `json:"items"`
	}
	if json.Unmarshal([]byte(raw), &payload) != nil {
		return ""
	}
	texts := make([]string, 0, len(payload.Items))
	for _, item := range payload.Items {
		if strings.TrimSpace(item.Text) != "" {
			texts = append(texts, item.Text)
		}
	}
	return strings.Join(texts, "\n")
}

func sanitizeChatCompletion(payload []byte) []byte {
	var doc map[string]any
	if json.Unmarshal(payload, &doc) != nil || doc == nil {
		return payload
	}
	choices, _ := doc["choices"].([]any)
	changed := false
	for _, rawChoice := range choices {
		choice, _ := rawChoice.(map[string]any)
		message, _ := choice["message"].(map[string]any)
		content, _ := message["content"].(string)
		if content == "" {
			continue
		}
		filter := newAnnotationFilter()
		cleaned := filter.feed(content) + filter.flush()
		if cleaned != content {
			message["content"] = cleaned
			changed = true
		}
	}
	if !changed {
		return payload
	}
	updated, err := json.Marshal(doc)
	if err != nil {
		return payload
	}
	return updated
}

func sanitizeChatSSEChunk(chunk []byte, filter *annotationFilter) ([]byte, bool) {
	lines := bytes.Split(chunk, []byte("\n"))
	modified := false
	for index, line := range lines {
		payload, ok := bytes.CutPrefix(bytes.TrimSpace(line), []byte("data:"))
		if !ok {
			continue
		}
		jsonPart := bytes.TrimSpace(payload)
		if len(jsonPart) == 0 || jsonPart[0] != '{' {
			continue
		}
		var doc map[string]any
		if json.Unmarshal(jsonPart, &doc) != nil || doc == nil {
			continue
		}
		choices, _ := doc["choices"].([]any)
		lineChanged := false
		for _, rawChoice := range choices {
			choice, _ := rawChoice.(map[string]any)
			delta, _ := choice["delta"].(map[string]any)
			if delta == nil {
				delta = map[string]any{}
				choice["delta"] = delta
			}
			if content, ok := delta["content"].(string); ok {
				cleaned := filter.feed(content)
				if cleaned != content {
					delta["content"] = cleaned
					lineChanged = true
				}
			}
			if finish, _ := choice["finish_reason"].(string); finish != "" {
				if pending := filter.flush(); pending != "" {
					current, _ := delta["content"].(string)
					delta["content"] = current + pending
					lineChanged = true
				}
			}
		}
		if lineChanged {
			updated, err := json.Marshal(doc)
			if err != nil {
				continue
			}
			lines[index] = append([]byte("data: "), updated...)
			modified = true
		}
	}
	return bytes.Join(lines, []byte("\n")), modified
}

func annotationChatChunk(text string) []byte {
	if text == "" {
		return nil
	}
	doc := map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": text}}}}
	raw, _ := json.Marshal(doc)
	return append([]byte("data: "), append(raw, []byte("\n\n")...)...)
}
