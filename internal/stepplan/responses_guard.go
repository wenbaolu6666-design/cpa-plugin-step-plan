package stepplan

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
)

// Keep unmodified items as raw JSON. Tool arguments, large numbers and opaque
// reasoning metadata must survive a round trip through the gateway.
type responseToolItem struct {
	Type   string `json:"type"`
	Name   string `json:"name"`
	CallID string `json:"call_id"`
}

func (i responseToolItem) unnamed() bool {
	return i.Type == "function_call" && strings.TrimSpace(i.Name) == ""
}

// Only drop a result after a rejected call with that ID. References to earlier
// turns, valid parallel calls and a later reuse of the same ID must survive.
func sanitizeResponsesInput(body map[string]json.RawMessage) bool {
	raw := bytes.TrimSpace(body["input"])
	if len(raw) == 0 || raw[0] != '[' {
		return false
	}
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil {
		return false
	}
	dropped := make(map[string]bool)
	kept := items[:0]
	for _, data := range items {
		var item responseToolItem
		if json.Unmarshal(data, &item) == nil {
			id := strings.TrimSpace(item.CallID)
			switch item.Type {
			case "function_call":
				if item.unnamed() {
					if id != "" {
						dropped[id] = true
					}
					continue
				}
				delete(dropped, id)
			case "function_call_output":
				if dropped[id] {
					delete(dropped, id)
					continue
				}
			}
		}
		kept = append(kept, data)
	}
	if len(kept) == len(items) {
		return false
	}
	cleaned, err := json.Marshal(kept)
	if err != nil {
		return false
	}
	body["input"] = cleaned
	return true
}

type responseSnapshot struct {
	Output []responseToolItem `json:"output"`
}

func (r responseSnapshot) checkNames() error {
	for _, item := range r.Output {
		if item.unnamed() {
			return errMissingToolName
		}
	}
	return nil
}

var errMissingToolName = errors.New("upstream returned a function call without a name")

// A Chat [DONE] sentinel, an event header, or text mentioning a terminal
// event is not itself a completed Responses object. Validate before emission.
func inspectResponsesFrame(frame []byte) (terminal bool, err error) {
	data := bytes.TrimSpace(eventData(frame))
	if len(data) == 0 {
		return false, nil
	}
	if bytes.Equal(data, []byte("[DONE]")) {
		return false, io.ErrUnexpectedEOF
	}
	var e struct {
		Type     string           `json:"type"`
		Item     responseToolItem `json:"item"`
		Response responseSnapshot `json:"response"`
	}
	if json.Unmarshal(data, &e) != nil {
		return false, errors.New("malformed upstream Responses event")
	}
	switch e.Type {
	case "response.output_item.done":
		if e.Item.unnamed() {
			return false, errMissingToolName
		}
	case "response.completed":
		return true, e.Response.checkNames()
	case "response.incomplete", "response.failed", "response.error", "error":
		return true, nil
	}
	return false, nil
}
