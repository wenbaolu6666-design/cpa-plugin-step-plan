package stepplan

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/wenbaolu6666-design/cpa-plugin-step-plan/internal/pluginabi"
)

// responsesProtocolRequested 判断本次执行是否应当使用 OpenAI Responses 协议与上游对话。
// 优先信任宿主协商出的 Format，其次按请求体形状兜底，避免宿主未回填 Format 时误判。
func responsesProtocolRequested(format string, payload []byte) bool {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "openai-response", "responses":
		return true
	case "chat-completions", "openai", "claude":
		return false
	}
	var probe map[string]json.RawMessage
	if json.Unmarshal(payload, &probe) != nil || probe == nil {
		return false
	}
	if _, ok := probe["messages"]; ok {
		return false
	}
	_, hasInput := probe["input"]
	_, hasInstructions := probe["instructions"]
	return hasInput || hasInstructions
}

// responsesRequestBody 构造发往上游 /responses 的请求体，仅改写模型名与流式开关；
// 对官方明确拒收旧 Chat 参数的 DeepSeek V4.1 Flash 自动剥离 stop / response_format / reasoning_format。
func responsesRequestBody(raw []byte, model string, stream bool) ([]byte, error) {
	var body map[string]json.RawMessage
	if err := json.Unmarshal(raw, &body); err != nil || body == nil {
		return nil, fmt.Errorf("expected an OpenAI Responses JSON object")
	}
	sanitizeResponsesInput(body)
	body["model"], _ = json.Marshal(model)
	if stream {
		body["stream"] = json.RawMessage("true")
	} else {
		body["stream"] = json.RawMessage("false")
	}
	if isDeepSeekModel(model) {
		delete(body, "stop")
		delete(body, "response_format")
		delete(body, "reasoning_format")
	}
	normalizeStepPlanRequestCompatibility(body, model)
	return json.Marshal(body)
}

func (p *Plugin) sendResponsesCompletion(ctx context.Context, apiBase, key string, body []byte, stream, includePlanClientHeader bool) (*http.Response, error) {
	endpointURL := strings.TrimRight(apiBase, "/") + "/responses"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	if includePlanClientHeader {
		req.Header.Set("X-Step-Client", clientName)
		req.Header.Set("X-Step-Client-Version", Version)
	}
	req.Header.Set("Accept", "application/json")
	if stream {
		req.Header.Set("Accept", "text/event-stream")
	}
	response, err := p.client.Do(req)
	if err != nil {
		return nil, pluginabi.NewError("upstream_transport", "Unable to reach Step Plan responses endpoint: "+err.Error(), http.StatusBadGateway)
	}
	return validateCompletionResponse(response, stream)
}

// openResponsesCompletion 为科研端点保留直连，为官方模型优先使用活动额度与排队通道。
func (p *Plugin) openResponsesCompletion(ctx context.Context, apiBase, key string, body []byte, stream, isOfficialPlan bool, model, sessionID string) (*http.Response, string, error) {
	endpointURL := strings.TrimRight(apiBase, "/") + "/responses"
	if !isOfficialPlan {
		response, err := p.sendResponsesCompletion(ctx, apiBase, key, body, stream, false)
		if err != nil {
			return nil, "", err
		}
		return response, serviceTierResearch, nil
	}
	if p.shouldUseDesktopCampaignMode(ctx, key) {
		response, err := p.sendDesktopCampaignResponses(ctx, apiBase, endpointURL, key, body, stream, sessionID)
		if err == nil {
			return response, serviceTierCampaign, nil
		}
		if !mayIndicateCampaignDepletion(err) || !p.confirmCampaignExhaustedOrExpired(ctx, key) {
			return nil, "", err
		}
	}
	response, err := p.sendResponsesCompletion(ctx, apiBase, key, body, stream, true)
	if err != nil {
		return nil, "", err
	}
	return response, serviceTierSubscription, nil
}

func (p *Plugin) sendDesktopCampaignResponses(ctx context.Context, apiBase, endpointURL, key string, body []byte, stream bool, sessionID string) (*http.Response, error) {
	headers := make(http.Header)
	headers.Set("Authorization", "Bearer "+key)
	headers.Set("Content-Type", "application/json")
	headers.Set("X-Step-Client", stepDesktopClientName)
	headers.Set("X-Step-Client-Version", p.getDesktopVersion())
	if sessionID == "" {
		sessionID = newRandomUUID()
	}
	headers.Set("X-Session-Id", sessionID)
	headers.Set("Accept", "application/json")
	if stream {
		headers.Set("Accept", "text/event-stream")
	}
	response, err := p.doCompletionWithStepQueue(ctx, endpointURL, headers, body, p.resolveStepQueueEndpoint(apiBase))
	if err != nil {
		return nil, err
	}
	return validateCompletionResponse(response, stream)
}

func (p *Plugin) forwardResponsesStreamWithRetry(
	body io.ReadCloser,
	cancel context.CancelFunc,
	id, resolvedTier, responseModel string,
	reopen func() (*http.Response, string, context.CancelFunc, error),
) {
	emitted := false
	for attempt := 0; ; attempt++ {
		err := responsesStreamEvents(body, resolvedTier, responseModel, func(chunk []byte) error {
			if emitErr := p.call(pluginabi.MethodHostStreamEmit, map[string]any{"stream_id": id, "payload": chunk}); emitErr != nil {
				return emitErr
			}
			emitted = true
			return nil
		})
		_ = body.Close()
		cancel()
		if err == nil {
			_ = p.call(pluginabi.MethodHostStreamClose, map[string]any{"stream_id": id})
			return
		}
		if !emitted && attempt < maxStreamRetries && reopen != nil {
			retryResp, retryTier, retryCancel, retryErr := reopen()
			if retryErr == nil && retryResp != nil {
				body, cancel, resolvedTier = retryResp.Body, retryCancel, retryTier
				continue
			}
		}
		detail := pluginabi.NewError("stream_truncated", "Step Plan responses stream ended before completion: "+err.Error(), http.StatusBadGateway)
		_ = p.call(pluginabi.MethodHostStreamClose, map[string]any{"stream_id": id, "error": detail.Message, "error_detail": detail})
		return
	}
}

func responsesStreamEvents(body io.Reader, resolvedTier, responseModel string, emit func([]byte) error) error {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 32<<10), maxResponseBytes)
	var event bytes.Buffer
	sawCompleted := false
	flushEvent := func() error {
		if event.Len() == 0 {
			return nil
		}
		chunk := event.Bytes()
		if updated, ok := normalizeResponsesEventPhase(chunk); ok {
			chunk = updated
			event.Reset()
			event.Write(chunk)
		}
		if updated, ok := injectResponsesEventFields(chunk, resolvedTier, responseModel); ok {
			chunk = updated
			event.Reset()
			event.Write(chunk)
		}
		terminal, err := inspectResponsesFrame(chunk)
		if err != nil {
			return err
		}
		sawCompleted = terminal
		event.WriteString("\n")
		if err := emit(event.Bytes()); err != nil {
			return err
		}
		event.Reset()
		return nil
	}
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			if err := flushEvent(); err != nil {
				return err
			}
			if sawCompleted {
				return nil
			}
			continue
		}
		if event.Len()+len(line)+1 > maxResponseBytes {
			return fmt.Errorf("Step Plan responses stream event is too large")
		}
		event.Write(line)
		event.WriteString("\n")
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	if err := flushEvent(); err != nil {
		return err
	}
	if sawCompleted {
		return nil
	}
	return io.ErrUnexpectedEOF
}

// injectResponsesEventFields 仅对携带 response 对象的事件归一模型名与成交渠道，增量事件零解析直通。
func injectResponsesEventFields(eventBytes []byte, tier, responseModel string) ([]byte, bool) {
	return adaptResponsesEventFields(eventBytes, tier, responseModel, true)
}

func adaptResponsesEventFields(eventBytes []byte, tier, responseModel string, replaceTier bool) ([]byte, bool) {
	if len(eventBytes) == 0 || (tier == "" && responseModel == "") {
		return eventBytes, false
	}
	lines := bytes.Split(eventBytes, []byte("\n"))
	modified := false
	for i, line := range lines {
		trimmed := bytes.TrimSpace(line)
		payload, ok := bytes.CutPrefix(trimmed, []byte("data:"))
		if !ok {
			continue
		}
		jsonPart := bytes.TrimSpace(payload)
		if len(jsonPart) == 0 || !bytes.HasPrefix(jsonPart, []byte("{")) {
			continue
		}
		if !bytes.Contains(jsonPart, []byte("\"response\"")) {
			continue
		}
		var obj map[string]json.RawMessage
		if json.Unmarshal(jsonPart, &obj) != nil || obj == nil {
			continue
		}
		rawResponse, exists := obj["response"]
		if !exists || len(rawResponse) == 0 {
			continue
		}
		var responseObj map[string]json.RawMessage
		if json.Unmarshal(rawResponse, &responseObj) != nil || responseObj == nil {
			continue
		}
		changed := false
		if responseModel != "" {
			if encoded, err := json.Marshal(responseModel); err == nil {
				responseObj["model"] = encoded
				changed = true
			}
		}
		if tier != "" {
			needTier := true
			if rawTier, ok := responseObj["service_tier"]; ok && !replaceTier {
				var existing string
				if json.Unmarshal(rawTier, &existing) == nil && strings.TrimSpace(existing) != "" {
					needTier = false
				}
			}
			if needTier {
				if encoded, err := json.Marshal(tier); err == nil {
					responseObj["service_tier"] = encoded
					changed = true
				}
			}
		}
		if !changed {
			continue
		}
		encodedResponse, err := json.Marshal(responseObj)
		if err != nil {
			continue
		}
		obj["response"] = encodedResponse
		updated, err := json.Marshal(obj)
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

// injectResponsesServiceTier 为非流式 Responses 响应补齐成交渠道标识。
func injectResponsesServiceTier(payload []byte, tier string) []byte {
	return adaptResponsesServiceTier(payload, tier, false)
}

func adaptResponsesServiceTier(payload []byte, tier string, replaceTier bool) []byte {
	if tier == "" || len(payload) == 0 {
		return payload
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(payload, &obj) != nil || obj == nil {
		return payload
	}
	if rawTier, exists := obj["service_tier"]; exists && !replaceTier {
		var existing string
		if json.Unmarshal(rawTier, &existing) == nil && strings.TrimSpace(existing) != "" {
			return payload
		}
	}
	encodedTier, err := json.Marshal(tier)
	if err != nil {
		return payload
	}
	obj["service_tier"] = encodedTier
	updated, err := json.Marshal(obj)
	if err != nil {
		return payload
	}
	return updated
}

// responsesToChatRequestBody 把 Responses 请求降级翻译成 Chat Completions，供仅支持 chat 的官方套餐通道使用。
func responsesToChatRequestBody(raw []byte, model string, stream bool) ([]byte, error) {
	var body map[string]json.RawMessage
	if err := json.Unmarshal(raw, &body); err != nil || body == nil {
		return nil, fmt.Errorf("expected an OpenAI Responses JSON object")
	}
	cleaned := sanitizeResponsesInput(body)
	out := map[string]json.RawMessage{}
	out["model"], _ = json.Marshal(model)
	if stream {
		out["stream"] = json.RawMessage("true")
		out["stream_options"] = json.RawMessage("{\"include_usage\":true}")
	} else {
		out["stream"] = json.RawMessage("false")
	}
	messages := []map[string]any{}
	if rawInstructions, ok := body["instructions"]; ok && len(rawInstructions) > 0 {
		content := flattenResponsesContent(rawInstructions)
		if text, isText := content.(string); !isText || strings.TrimSpace(text) != "" {
			messages = append(messages, map[string]any{"role": "system", "content": content})
		}
	}
	messages = append(messages, responsesInputToMessages(body["input"])...)
	encodedMessages, err := json.Marshal(messages)
	if err != nil {
		return nil, err
	}
	out["messages"] = encodedMessages
	if converted, ok := responsesToolsToChat(body["tools"]); ok {
		out["tools"] = converted
	}
	if rawReasoning, ok := body["reasoning"]; ok && len(rawReasoning) > 0 {
		var reasoning map[string]json.RawMessage
		if json.Unmarshal(rawReasoning, &reasoning) == nil {
			if rawEffort, ok := reasoning["effort"]; ok && len(rawEffort) > 0 {
				if effort := rawString(rawEffort); strings.TrimSpace(effort) != "" {
					out["reasoning_effort"] = rawEffort
				}
			}
		}
	}
	if rawMax, ok := body["max_output_tokens"]; ok && len(rawMax) > 0 {
		out["max_tokens"] = rawMax
	}
	for _, key := range []string{"temperature", "top_p", "parallel_tool_calls", "tool_choice", "user", "metadata"} {
		if raw, ok := body[key]; ok && len(raw) > 0 {
			out[key] = raw
		}
	}
	if usesExtendedResponsesTools(body) {
		if cleaned {
			raw, err = json.Marshal(body)
			if err != nil {
				return nil, err
			}
		}
		if err := applyExtendedResponsesToolContract(raw, model, stream, out); err != nil {
			return nil, err
		}
	}
	normalizeStepPlanRequestCompatibility(out, model)
	return json.Marshal(out)
}

func responsesInputToMessages(rawInput json.RawMessage) []map[string]any {
	if len(rawInput) == 0 {
		return nil
	}
	var asString string
	if json.Unmarshal(rawInput, &asString) == nil {
		if strings.TrimSpace(asString) == "" {
			return nil
		}
		return []map[string]any{{"role": "user", "content": asString}}
	}
	var items []map[string]json.RawMessage
	if json.Unmarshal(rawInput, &items) != nil {
		return nil
	}
	messages := []map[string]any{}
	for _, item := range items {
		switch rawString(item["type"]) {
		case "message", "":
			role := rawString(item["role"])
			if role == "" && rawString(item["type"]) == "" {
				continue
			}
			if role == "" {
				role = "user"
			}
			if role == "developer" {
				role = "system"
			}
			messages = append(messages, map[string]any{"role": role, "content": flattenResponsesContent(item["content"])})
		case "function_call":
			messages = append(messages, map[string]any{
				"role":    "assistant",
				"content": nil,
				"tool_calls": []any{map[string]any{
					"id":   rawString(item["call_id"]),
					"type": "function",
					"function": map[string]any{
						"name":      rawString(item["name"]),
						"arguments": rawString(item["arguments"]),
					},
				}},
			})
		case "function_call_output":
			messages = append(messages, map[string]any{
				"role":         "tool",
				"tool_call_id": rawString(item["call_id"]),
				"content":      rawString(item["output"]),
			})
		}
	}
	return messages
}

func flattenResponsesContent(raw json.RawMessage) any {
	if len(raw) == 0 {
		return ""
	}
	var asString string
	if json.Unmarshal(raw, &asString) == nil {
		return asString
	}
	var parts []map[string]json.RawMessage
	if json.Unmarshal(raw, &parts) != nil {
		return ""
	}
	texts := []string{}
	content := []any{}
	hasImage := false
	for _, part := range parts {
		switch rawString(part["type"]) {
		case "input_text", "output_text", "text":
			text := rawString(part["text"])
			texts = append(texts, text)
			content = append(content, map[string]any{"type": "text", "text": text})
		case "input_image":
			hasImage = true
			imageURL := map[string]any{"url": rawString(part["image_url"])}
			if detail := rawString(part["detail"]); detail != "" {
				imageURL["detail"] = detail
			}
			content = append(content, map[string]any{"type": "image_url", "image_url": imageURL})
		}
	}
	if !hasImage {
		return strings.Join(texts, "\n")
	}
	return content
}

func responsesToolsToChat(rawTools json.RawMessage) (json.RawMessage, bool) {
	if len(rawTools) == 0 {
		return nil, false
	}
	var tools []map[string]json.RawMessage
	if json.Unmarshal(rawTools, &tools) != nil {
		return nil, false
	}
	converted := []any{}
	for _, tool := range tools {
		if rawString(tool["type"]) != "function" {
			continue
		}
		function := map[string]any{}
		if name := rawString(tool["name"]); name != "" {
			function["name"] = name
		}
		if description := rawString(tool["description"]); description != "" {
			function["description"] = description
		}
		if params, ok := tool["parameters"]; ok && len(params) > 0 {
			function["parameters"] = json.RawMessage(params)
		}
		if strict, ok := tool["strict"]; ok && len(strict) > 0 {
			function["strict"] = json.RawMessage(strict)
		}
		converted = append(converted, map[string]any{"type": "function", "function": function})
	}
	if len(converted) == 0 {
		return nil, false
	}
	encoded, err := json.Marshal(converted)
	if err != nil {
		return nil, false
	}
	return encoded, true
}

func rawString(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return ""
	}
	return value
}
