package stepplan

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	translator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// usesExtendedResponsesTools limits the SDK adapter to requests whose tool
// identity or delivery mechanism cannot be represented by the legacy converter.
func usesExtendedResponsesTools(body map[string]json.RawMessage) bool {
	type item struct {
		Type      string `json:"type"`
		Namespace string `json:"namespace"`
	}
	var tools, input []item
	if json.Unmarshal(body["tools"], &tools) == nil {
		for _, tool := range tools {
			if tool.Type == "namespace" || strings.TrimSpace(tool.Namespace) != "" {
				return true
			}
		}
	}
	if json.Unmarshal(body["input"], &input) == nil {
		for _, it := range input {
			if it.Type == "additional_tools" || (it.Type == "function_call" && strings.TrimSpace(it.Namespace) != "") {
				return true
			}
		}
	}
	var choice struct {
		Type      string `json:"type"`
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
		Function  item   `json:"function"`
	}
	if json.Unmarshal(body["tool_choice"], &choice) == nil {
		// Responses names a flat function directly; Chat requires the
		// name inside the "function" member. Use the SDK's same name
		// mapping for declarations, chosen tool and replayed calls.
		return strings.TrimSpace(choice.Namespace) != "" ||
			strings.TrimSpace(choice.Function.Namespace) != "" ||
			(choice.Type == "function" && strings.TrimSpace(choice.Name) != "")
	}
	return false
}

// applyExtendedResponsesToolContract keeps Step Plan's legacy model, stream,
// reasoning, and output-limit handling, while using the same CPA SDK in both
// directions for namespace aliases, catalogs, selected tools, and call history.
func applyExtendedResponsesToolContract(raw []byte, model string, stream bool, chat map[string]json.RawMessage) error {
	req := translator.TranslateRequestEnvelope(context.Background(), translator.FormatOpenAIResponse, translator.FormatOpenAI, translator.RequestEnvelope{
		Body: raw, Model: model, Stream: stream, Format: translator.FormatOpenAIResponse,
	})
	if req.Err != nil {
		return req.Err
	}
	var native map[string]json.RawMessage
	if json.Unmarshal(req.Body, &native) != nil || len(native["messages"]) == 0 {
		return errors.New("could not convert the Step Plan Responses tool catalog")
	}
	if len(native["tool_choice"]) == 0 && len(chat["tool_choice"]) != 0 {
		switch strings.TrimSpace(string(chat["tool_choice"])) {
		case "null", "\"none\"", "\"auto\"":
		default:
			return errors.New("selected Step Plan tool is unavailable in the converted tool catalog")
		}
	}
	for _, field := range []string{"messages", "tools", "tool_choice", "parallel_tool_calls"} {
		delete(chat, field)
		if value, ok := native[field]; ok {
			chat[field] = value
		}
	}
	return nil
}
