package stepplan

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/wenbaolu6666-design/cpa-plugin-step-plan/internal/pluginapi"
)

type catalogModel struct {
	ID          string   `json:"id"`
	Context     int64    `json:"max_input_tokens"`
	MaxOutput   int64    `json:"max_output_tokens"`
	Vision      bool     `json:"enable_vision_input"`
	Efforts     []string `json:"reasoning_effort_support_list"`
	Protocols   []string `json:"supported_protocols"`
	SupportAPIs []struct {
		ID string `json:"id"`
	} `json:"support_apis"`
}

func supportsChatProtocol(model catalogModel) bool {
	if slices.Contains(model.Protocols, "chat") {
		return true
	}
	for _, api := range model.SupportAPIs {
		if strings.EqualFold(strings.TrimSpace(api.ID), "chat") {
			return true
		}
	}
	return false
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
	opts := p.resolveCredentialOptions(req.StorageJSON, req.Metadata)
	seen := make(map[string]struct{}, 8)
	if err := p.appendCatalogModels(&out.Models, seen, opts.APIBase, key, opts.ModelSuffix); err != nil {
		return out, err
	}
	// 当插件设置面板配置了科研专属通道时，在同一张 Step Plan 卡片下合并暴露带科研后缀的模型。
	if rcfg := p.getResearchConfig(); !opts.CustomBase && rcfg.enabled() {
		_ = p.appendCatalogModels(&out.Models, seen, rcfg.APIBase, rcfg.APIKey, rcfg.ModelSuffix)
	}
	return out, nil
}

func (p *Plugin) appendCatalogModels(dest *[]pluginapi.ModelInfo, seen map[string]struct{}, apiBase, key, suffix string) error {
	var catalog struct {
		Data []catalogModel `json:"data"`
	}
	if err := p.readURLJSON(strings.TrimRight(apiBase, "/")+"/models", key, &catalog); err != nil {
		return err
	}
	if catalog.Data == nil {
		return fmt.Errorf("Step Plan model list was missing")
	}
	for _, model := range catalog.Data {
		id := strings.TrimSpace(model.ID)
		if !modelIDPattern.MatchString(id) || !supportsChatProtocol(model) {
			continue
		}
		exposed := exposeModelID(id, suffix)
		if _, ok := seen[exposed]; ok {
			continue
		}
		seen[exposed] = struct{}{}

		ctxLen := model.Context
		maxOut := model.MaxOutput
		vision := model.Vision
		efforts := model.Efforts
		// 自定义专属网关的 /v1/models 仅返回精简字段时，为 step-5 补齐官方多模态、上下文与推理规格。
		if len(model.Protocols) == 0 && len(model.SupportAPIs) > 0 && (id == modelID || strings.HasPrefix(id, modelID+"-")) {
			if ctxLen <= 0 {
				ctxLen = 1_000_000
			}
			if maxOut <= 0 {
				maxOut = 65_536
			}
			vision = true
			if len(efforts) == 0 {
				efforts = []string{"low", "medium", "high", "max"}
			}
		}

		row := pluginapi.ModelInfo{
			ID: modelPrefix + exposed, Name: exposed, DisplayName: exposed,
			Object: "model", OwnedBy: "stepfun", Type: ProviderID,
			ContextLength: ctxLen, MaxCompletionTokens: maxOut,
			SupportedInputModalities: []string{"TEXT"}, SupportedOutputModalities: []string{"TEXT"},
		}
		if vision {
			row.SupportedInputModalities = append(row.SupportedInputModalities, "IMAGE", "VIDEO")
		}
		if len(efforts) > 0 {
			row.Thinking = &pluginapi.ThinkingSupport{Levels: efforts}
		}
		*dest = append(*dest, row)
	}
	return nil
}

func requirePlanCredential(provider, key string) bool {
	return strings.EqualFold(strings.TrimSpace(provider), ProviderID) && key != ""
}
