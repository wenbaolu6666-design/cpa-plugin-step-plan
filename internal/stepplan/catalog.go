package stepplan

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/wenbaolu6666-design/cpa-plugin-step-plan/internal/pluginapi"
)

type catalogModel struct {
	ID          string   `json:"id"`
	OwnedBy     string   `json:"owned_by"`
	Context     int64    `json:"max_input_tokens"`
	MaxOutput   int64    `json:"max_output_tokens"`
	Vision      bool     `json:"enable_vision_input"`
	Efforts     []string `json:"reasoning_effort_support_list"`
	Protocols   []string `json:"supported_protocols"`
	SupportAPIs []struct {
		ID string `json:"id"`
	} `json:"support_apis"`
}

func isDeepSeekModel(id string) bool {
	normalized := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(id), modelPrefix))
	return strings.HasPrefix(normalized, "deepseek-") || strings.HasPrefix(normalized, "deepseek/")
}

func supportsCatalogProtocol(model catalogModel) bool {
	for _, proto := range model.Protocols {
		switch strings.ToLower(strings.TrimSpace(proto)) {
		case "chat", "responses":
			return true
		}
	}
	for _, api := range model.SupportAPIs {
		switch strings.ToLower(strings.TrimSpace(api.ID)) {
		case "chat", "responses":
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
	if !requirePlanCredential(req.AuthProvider, key) {
		return out, nil
	}
	opts := p.resolveCredentialOptions(req.StorageJSON, req.Metadata)
	if !opts.CustomBase {
		_ = p.ensureResearchCredentialSynced()
	}
	seen := make(map[string]struct{}, 8)
	if err := p.appendCatalogModels(&out.Models, seen, opts.APIBase, key, opts.ModelSuffix); err != nil {
		return out, err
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
		if !modelIDPattern.MatchString(id) || !supportsCatalogProtocol(model) {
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
		ownedBy := "stepfun"
		if isDeepSeekModel(id) {
			// 对齐阶跃开放平台 Step Plan DeepSeek V4.1 Flash 官方规格（仅在上游缺省字段时补齐）。
			ownedBy = "deepseek"
			if ctxLen <= 0 {
				ctxLen = 1_000_000
			}
			if maxOut <= 0 {
				maxOut = 384_000
			}
			vision = true
			if len(efforts) == 0 {
				efforts = []string{"none", "low", "high", "max"}
			}
		} else if len(model.Protocols) == 0 && len(model.SupportAPIs) > 0 && (id == modelID || strings.HasPrefix(id, modelID+"-")) {
			// 自定义专属网关的 /v1/models 仅返回精简字段时，为 step-5 补齐官方多模态、上下文与推理规格。
			if ctxLen <= 0 {
				ctxLen = 1_000_000
			}
			if maxOut <= 0 {
				maxOut = 65_536
			}
			vision = true
			if len(efforts) == 0 {
				efforts = []string{"low", "medium", "high", "xhigh", "max", "ultra"}
			}
		}
		efforts = withStepPlanCompatibilityEfforts(id, efforts)

		row := pluginapi.ModelInfo{
			ID: modelPrefix + exposed, Name: exposed, DisplayName: exposed,
			Object: "model", OwnedBy: ownedBy, Type: ProviderID,
			ContextLength: ctxLen, MaxCompletionTokens: maxOut,
			SupportedInputModalities: []string{"TEXT"}, SupportedOutputModalities: []string{"TEXT"},
		}
		if vision {
			row.SupportedInputModalities = append(row.SupportedInputModalities, "IMAGE", "VIDEO")
		}
		if len(efforts) > 0 {
			row.Thinking = &pluginapi.ThinkingSupport{Levels: efforts, ZeroAllowed: true}
		}
		*dest = append(*dest, row)
	}
	return nil
}

func requirePlanCredential(provider, key string) bool {
	provider = strings.TrimSpace(provider)
	return key != "" && (strings.EqualFold(provider, ProviderID) || strings.EqualFold(provider, OAuthProviderID))
}
