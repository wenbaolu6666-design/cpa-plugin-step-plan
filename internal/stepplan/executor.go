package stepplan

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/wenbaolu6666-design/cpa-plugin-step-plan/internal/pluginabi"
	"github.com/wenbaolu6666-design/cpa-plugin-step-plan/internal/pluginapi"
)

const (
	maxResponseBytes = 16 << 20

	// 响应 service_tier 渠道归因标识：供 CPA 内核写入 usage_events.response_service_tier，实现单卡三路独立窗口统计。
	serviceTierCampaign     = "campaign"
	serviceTierSubscription = "subscription"
	serviceTierResearch     = "research"
)

type executionRequest struct {
	pluginapi.ExecutorRequest
	StreamID string `json:"stream_id"`
}

func (p *Plugin) execute(raw []byte, stream bool) (any, error) {
	var in executionRequest
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, err
	}
	key := readKey(in.StorageJSON, in.AuthMetadata)
	if !requirePlanCredential(in.AuthProvider, key) {
		return nil, pluginabi.NewError("unauthorized", "A Step Plan account is required", http.StatusUnauthorized)
	}
	opts := p.resolveCredentialOptions(in.StorageJSON, in.AuthMetadata)
	targetBase := opts.APIBase
	targetKey := key
	isOfficialPlan := !opts.CustomBase
	model := upstreamModelID(in.Model, opts.ModelSuffix)
	if !modelIDPattern.MatchString(model) {
		return nil, pluginabi.NewError("model_not_found", "Invalid Step Plan model ID", http.StatusNotFound)
	}
	if stream && in.StreamID == "" {
		return nil, fmt.Errorf("CPA did not provide a stream identifier")
	}
	clientUsesResponses := responsesProtocolRequested(in.Format, in.Payload)
	// 科研专属/自定义端点及官方 Step Plan 第三方 DeepSeek V4.1 Flash 原生支持 /responses；
	// 阶跃自研官方套餐模型继续沿用 chat 降级翻译路径以保持既有工具与流式兼容。
	useResponses := clientUsesResponses && (!isOfficialPlan || isDeepSeekModel(model))
	var rawBody []byte
	var err error
	if clientUsesResponses {
		if useResponses {
			rawBody, err = responsesRequestBody(in.Payload, model, stream)
		} else {
			rawBody, err = responsesToChatRequestBody(in.Payload, model, stream)
		}
	} else {
		rawBody, err = requestBody(in.Payload, model, stream)
	}
	if err != nil {
		return nil, pluginabi.NewError("invalid_request", err.Error(), http.StatusBadRequest)
	}
	if !useResponses {
		rawBody = applyRequestGuards(rawBody, in.OriginalRequest, in.SourceFormat)
	}
	sessionID := extractCallerSessionID(in.Headers)
	// 顶层执行预算设为 25 分钟，完整容纳 StepCode 官方 20 分钟高峰排队等待窗口与流式生成时长。
	ctx, cancel := context.WithTimeout(p.ctx, 25*time.Minute)
	send := func(sendCtx context.Context, payload []byte) (*http.Response, string, error) {
		if useResponses {
			tier := serviceTierResearch
			if isOfficialPlan {
				tier = serviceTierSubscription
			}
			return p.openResponsesCompletion(sendCtx, targetBase, targetKey, payload, stream, isOfficialPlan, tier)
		}
		return p.openCompletion(sendCtx, targetBase, targetKey, payload, stream, isOfficialPlan, model, sessionID)
	}
	requestPayload := rawBody
	response, resolvedTier, err := send(ctx, requestPayload)
	if err != nil && requiresNoReasoningEffortWithTools(err) {
		if retryBody, ok := bodyWithoutReasoningEffort(requestPayload); ok {
			requestPayload = retryBody
			response, resolvedTier, err = send(ctx, requestPayload)
		}
	}
	if err != nil {
		cancel()
		return nil, err
	}
	headers := responseHeaders(response.Header)
	if stream {
		reopen := func() (*http.Response, string, context.CancelFunc, error) {
			retryCtx, retryCancel := context.WithTimeout(p.ctx, 25*time.Minute)
			retryResp, retryTier, retryErr := send(retryCtx, requestPayload)
			if retryErr != nil {
				retryCancel()
				return nil, "", nil, retryErr
			}
			return retryResp, retryTier, retryCancel, nil
		}
		if useResponses {
			go p.forwardResponsesStreamWithRetry(response.Body, cancel, in.StreamID, resolvedTier, model, reopen)
		} else if clientUsesResponses {
			go p.forwardChatAsResponses(ctx, response.Body, cancel, in.StreamID, resolvedTier, model, in.Payload, requestPayload)
		} else {
			go p.forwardStreamWithRetry(response.Body, cancel, in.StreamID, resolvedTier, model, reopen)
		}
		return struct {
			Headers http.Header `json:"headers,omitempty"`
		}{headers}, nil
	}
	defer cancel()
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes+1))
	if err != nil || len(data) > maxResponseBytes {
		return nil, pluginabi.NewError("upstream_response", "Unable to read Step Plan response", http.StatusBadGateway)
	}
	if useResponses {
		var result responseSnapshot
		if json.Unmarshal(data, &result) != nil || result.checkNames() != nil {
			return nil, pluginabi.NewError("upstream_response", "Invalid Step Plan Responses tool output", http.StatusBadGateway)
		}
		return pluginapi.ExecutorResponse{Payload: injectResponsesServiceTier(setResponseModel(data, model), resolvedTier), Headers: headers}, nil
	}
	data = sanitizeChatCompletion(data)
	if clientUsesResponses {
		data, err = chatReplyAsResponses(ctx, data, model, resolvedTier, in.Payload, requestPayload)
		if err != nil {
			return nil, pluginabi.NewError("upstream_response", "Step Plan Chat-to-Responses conversion failed: "+err.Error(), http.StatusBadGateway)
		}
		return pluginapi.ExecutorResponse{Payload: data, Headers: headers}, nil
	}
	return pluginapi.ExecutorResponse{Payload: injectResponseServiceTier(setResponseModel(data, model), resolvedTier), Headers: headers}, nil
}

func requestBody(raw []byte, model string, stream bool) ([]byte, error) {
	var body map[string]json.RawMessage
	if err := json.Unmarshal(raw, &body); err != nil || body == nil {
		return nil, fmt.Errorf("expected a Chat Completions JSON object")
	}
	body["model"], _ = json.Marshal(model)
	if stream {
		body["stream"] = json.RawMessage("true")
		var opts map[string]json.RawMessage
		if len(body["stream_options"]) != 0 {
			if err := json.Unmarshal(body["stream_options"], &opts); err != nil {
				return nil, fmt.Errorf("stream_options must be an object")
			}
		}
		if opts == nil {
			opts = make(map[string]json.RawMessage)
		}
		opts["include_usage"] = json.RawMessage("true")
		encoded, err := json.Marshal(opts)
		if err != nil {
			return nil, err
		}
		body["stream_options"] = encoded
	} else {
		body["stream"] = json.RawMessage("false")
		delete(body, "stream_options")
	}
	return json.Marshal(body)
}

func (p *Plugin) openCompletion(ctx context.Context, apiBase, key string, body []byte, stream, isOfficialPlan bool, model, sessionID string) (*http.Response, string, error) {
	endpointURL := strings.TrimRight(apiBase, "/") + "/chat/completions"

	// 科研专属或自定义端点：直接发送纯净标准 OpenAI 请求头，并标记为 research 归因层。
	if !isOfficialPlan {
		resp, err := p.sendStandardCompletion(ctx, endpointURL, key, body, stream, false)
		if err != nil {
			return nil, "", err
		}
		return resp, serviceTierResearch, nil
	}

	// 官方 Step Plan 第三方模型（如 DeepSeek V4.1 Flash）不走 StepCode 桌面活动与排队通道，直走常规订阅通道。
	if !isDeepSeekModel(model) && p.shouldUseDesktopCampaignMode(ctx, key) {
		resp, err := p.sendDesktopCampaignCompletion(ctx, apiBase, endpointURL, key, body, stream, sessionID)
		if err == nil {
			return resp, serviceTierCampaign, nil
		}
		// 算力拥塞（upstream_capacity）、排队控制（queue_closed）、5xx 网络波动等场景严禁切走，仅在可能涉及配额/有效期变更的响应上做实时权威核验。
		if !mayIndicateCampaignDepletion(err) || !p.confirmCampaignExhaustedOrExpired(ctx, key) {
			return nil, "", err
		}
		// ListMyCreditGrants 已权威证实活动额度确已耗尽或过期，同轮无缝切换至正常套餐渠道完成本次请求。
	}

	// 活动额度已权威确认耗尽或已过期时，自动走正常套餐渠道（cli-proxy-api 请求头），归因层标记为 subscription。
	resp, err := p.sendStandardCompletion(ctx, endpointURL, key, body, stream, true)
	if err != nil {
		return nil, "", err
	}
	return resp, serviceTierSubscription, nil
}

// mayIndicateCampaignDepletion 过滤出可能由最后一笔活动积分耗尽或跨零点过期引起的上游拒绝，排除队列满员、算力限流与网关 5xx。
func mayIndicateCampaignDepletion(err error) bool {
	if err == nil {
		return false
	}
	var abiErr *pluginabi.Error
	if !errors.As(err, &abiErr) {
		return false
	}
	if abiErr.Code == "queue_closed" || abiErr.Code == "upstream_transport" {
		return false
	}
	switch abiErr.StatusCode() {
	case http.StatusPaymentRequired, http.StatusForbidden:
		return true
	case http.StatusTooManyRequests:
		// 明确标识为 upstream_capacity 的算力限流绝不切换渠道；其余 429 交由 ListMyCreditGrants 实时权威复核决定是否已耗尽或过期。
		return !strings.Contains(strings.ToLower(abiErr.Message), "[upstream_capacity]")
	default:
		return false
	}
}

func (p *Plugin) sendDesktopCampaignCompletion(
	ctx context.Context,
	apiBase, endpointURL, key string,
	body []byte,
	stream bool,
	sessionID string,
) (*http.Response, error) {
	headers := make(http.Header)
	headers.Set("Authorization", "Bearer "+key)
	headers.Set("Content-Type", "application/json")
	headers.Set("X-Step-Client", stepDesktopClientName)
	headers.Set("X-Step-Client-Version", p.getDesktopVersion())
	if sessionID == "" {
		sessionID = newRandomUUID()
	}
	if sessionID != "" {
		headers.Set("X-Session-Id", sessionID)
	}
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

func (p *Plugin) sendStandardCompletion(
	ctx context.Context,
	endpointURL, key string,
	body []byte,
	stream, includePlanClientHeader bool,
) (*http.Response, error) {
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
		return nil, pluginabi.NewError("upstream_transport", "Unable to reach Step Plan model endpoint: "+err.Error(), http.StatusBadGateway)
	}
	return validateCompletionResponse(response, stream)
}

func validateCompletionResponse(response *http.Response, stream bool) (*http.Response, error) {
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		errOut := upstreamErrorFromResponse(response, "model request failed")
		response.Body.Close()
		return nil, errOut
	}
	if stream && !strings.HasPrefix(response.Header.Get("Content-Type"), "text/event-stream") {
		response.Body.Close()
		return nil, pluginabi.NewError("upstream_response", "Step Plan did not return an event stream", http.StatusBadGateway)
	}
	return response, nil
}

func responseHeaders(source http.Header) http.Header {
	out := make(http.Header)
	for _, name := range []string{"Content-Type", "X-Request-Id", "Retry-After"} {
		if value := source.Get(name); value != "" {
			out.Set(name, value)
		}
	}
	return out
}

func extractCallerSessionID(headers http.Header) string {
	for _, key := range []string{"X-Session-Id", "Session_id", "X-Codex-Conversation-Id"} {
		if v := strings.TrimSpace(headers.Get(key)); v != "" && len(v) <= 128 && !strings.ContainsAny(v, "\r\n\t ") {
			return v
		}
	}
	return ""
}

func newRandomUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return ""
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%s-%s-%s-%s-%s",
		hex.EncodeToString(b[0:4]),
		hex.EncodeToString(b[4:6]),
		hex.EncodeToString(b[6:8]),
		hex.EncodeToString(b[8:10]),
		hex.EncodeToString(b[10:16]),
	)
}

// injectResponseServiceTier 在上游未返回非空 service_tier 时注入实际成交渠道标识，供 CPA 核心记录精确子池归因。
func injectResponseServiceTier(payload []byte, tier string) []byte {
	if tier == "" || len(payload) == 0 {
		return payload
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(payload, &obj) != nil || obj == nil {
		return payload
	}
	if rawTier, exists := obj["service_tier"]; exists {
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

// setResponseModel 将 OpenAI 兼容响应体中的 model 归一为实际基础模型。
func setResponseModel(payload []byte, model string) []byte {
	if model == "" || len(payload) == 0 {
		return payload
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(payload, &obj) != nil || obj == nil {
		return payload
	}
	encoded, err := json.Marshal(model)
	if err != nil {
		return payload
	}
	obj["model"] = encoded
	updated, err := json.Marshal(obj)
	if err != nil {
		return payload
	}
	return updated
}

// injectSSEEventResponseModel 将 SSE JSON 数据事件中的 model 归一为实际基础模型。
func injectSSEEventResponseModel(eventBytes []byte, model string) ([]byte, bool) {
	if model == "" || len(eventBytes) == 0 {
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
		if len(jsonPart) == 0 || jsonPart[0] != '{' {
			continue
		}
		updated := setResponseModel(jsonPart, model)
		if !bytes.Equal(updated, jsonPart) {
			lines[i] = append([]byte("data: "), updated...)
			modified = true
		}
	}
	if !modified {
		return eventBytes, false
	}
	return bytes.Join(lines, []byte("\n")), true
}

// injectSSEEventServiceTier 仅对首个 JSON 数据事件及携带 usage 的收尾事件注入 service_tier，中间流式增量零解析直通。
func injectSSEEventServiceTier(eventBytes []byte, tier string) ([]byte, bool) {
	if tier == "" || len(eventBytes) == 0 {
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
		if len(jsonPart) == 0 || jsonPart[0] != '{' {
			continue
		}
		injected := injectResponseServiceTier(jsonPart, tier)
		if !bytes.Equal(injected, jsonPart) {
			lines[i] = append([]byte("data: "), injected...)
			modified = true
		}
	}
	if !modified {
		return eventBytes, false
	}
	return bytes.Join(lines, []byte("\n")), true
}

func (p *Plugin) forwardStreamWithRetry(
	body io.ReadCloser,
	cancel context.CancelFunc,
	id, resolvedTier, responseModel string,
	reopen func() (*http.Response, string, context.CancelFunc, error),
) {
	emitted := false
	for attempt := 0; ; attempt++ {
		err := streamEvents(body, resolvedTier, responseModel, func(chunk []byte) error {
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
		detail := pluginabi.NewError("upstream_stream", "Step Plan stream ended before completion: "+err.Error(), http.StatusBadGateway)
		_ = p.call(pluginabi.MethodHostStreamClose, map[string]any{"stream_id": id, "error": detail.Message, "error_detail": detail})
		return
	}
}

func streamEvents(body io.Reader, resolvedTier, responseModel string, emit func([]byte) error) error {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 32<<10), maxResponseBytes)
	var (
		event        bytes.Buffer
		sawCompleted bool
		taggedFirst  bool
		annotation   = newAnnotationFilter()
	)
	flushEvent := func() error {
		if event.Len() == 0 {
			return nil
		}
		chunk := event.Bytes()
		if updated, ok := sanitizeChatSSEChunk(chunk, annotation); ok {
			chunk = updated
			event.Reset()
			event.Write(chunk)
		}
		if responseModel != "" {
			if updated, ok := injectSSEEventResponseModel(chunk, responseModel); ok {
				chunk = updated
				event.Reset()
				event.Write(chunk)
			}
		}
		hasUsage := bytes.Contains(chunk, []byte(`"usage":`))
		if hasUsage || (bytes.Contains(chunk, []byte(`"finish_reason":`)) && !bytes.Contains(chunk, []byte(`"finish_reason":null`))) {
			sawCompleted = true
		}
		if resolvedTier != "" && (!taggedFirst || hasUsage) {
			if updated, ok := injectSSEEventServiceTier(chunk, resolvedTier); ok {
				taggedFirst = true
				event.Reset()
				event.Write(updated)
			} else if bytes.Contains(chunk, []byte("data:")) {
				taggedFirst = true
			}
		}
		event.WriteByte('\n')
		if err := emit(event.Bytes()); err != nil {
			return err
		}
		event.Reset()
		return nil
	}
	flushAnnotation := func() error {
		pending := annotation.flush()
		if pending == "" {
			return nil
		}
		return emit(annotationChatChunk(pending))
	}
	for scanner.Scan() {
		line := scanner.Bytes()
		if payload, ok := bytes.CutPrefix(line, []byte("data:")); ok && bytes.Equal(bytes.TrimSpace(payload), []byte("[DONE]")) {
			if err := flushEvent(); err != nil {
				return err
			}
			if err := flushAnnotation(); err != nil {
				return err
			}
			return nil
		}
		if len(line) == 0 {
			if err := flushEvent(); err != nil {
				return err
			}
			continue
		}
		if event.Len()+len(line)+1 > maxResponseBytes {
			return fmt.Errorf("Step Plan stream event is too large")
		}
		event.Write(line)
		event.WriteByte('\n')
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	if err := flushEvent(); err != nil {
		return err
	}
	if err := flushAnnotation(); err != nil {
		return err
	}
	// 兼容部分网关在发送完终止 chunk 与 usage 后直接正常关闭连接而不附带 [DONE] 的情形。
	if sawCompleted {
		return nil
	}
	return io.ErrUnexpectedEOF
}
