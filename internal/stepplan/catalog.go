package stepplan

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/wenbaolu6666-design/cpa-plugin-step-plan/internal/pluginapi"
)

type catalogModel struct {
	ID        string   `json:"id"`
	Context   int64    `json:"max_input_tokens"`
	MaxOutput int64    `json:"max_output_tokens"`
	Vision    bool     `json:"enable_vision_input"`
	Efforts   []string `json:"reasoning_effort_support_list"`
	Protocols []string `json:"supported_protocols"`
}

func (p *Plugin) modelsForAuth(raw []byte) (pluginapi.ModelResponse, error) {
	out := pluginapi.ModelResponse{Provider: ProviderID, Models: []pluginapi.ModelInfo{}}
	var req pluginapi.AuthModelRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return out, err
	}
	key := readKey(req.StorageJSON, req.Metadata)
	if req.AuthProvider != ProviderID || key == "" {
		return out, nil
	}
	var catalog struct {
		Data []catalogModel `json:"data"`
	}
	if err := p.readPlanJSON("/models", key, &catalog); err != nil {
		return out, err
	}
	if catalog.Data == nil {
		return out, fmt.Errorf("Step Plan model list was missing")
	}
	seen := make(map[string]struct{}, len(catalog.Data))
	for _, model := range catalog.Data {
		id := strings.TrimSpace(model.ID)
		if !modelIDPattern.MatchString(id) || !slices.Contains(model.Protocols, "chat") {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		row := pluginapi.ModelInfo{
			ID: modelPrefix + id, Name: id, DisplayName: id,
			Object: "model", OwnedBy: "stepfun", Type: ProviderID,
			ContextLength: model.Context, MaxCompletionTokens: model.MaxOutput,
			SupportedInputModalities: []string{"TEXT"}, SupportedOutputModalities: []string{"TEXT"},
		}
		if model.Vision {
			row.SupportedInputModalities = append(row.SupportedInputModalities, "IMAGE", "VIDEO")
		}
		if len(model.Efforts) > 0 {
			row.Thinking = &pluginapi.ThinkingSupport{Levels: model.Efforts}
		}
		out.Models = append(out.Models, row)
	}
	return out, nil
}

func requirePlanCredential(provider, key string) bool {
	return strings.EqualFold(strings.TrimSpace(provider), ProviderID) && key != ""
}
