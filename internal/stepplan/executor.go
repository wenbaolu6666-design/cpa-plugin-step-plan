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

const maxResponseBytes = 16 << 20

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
	// 当请求命中插件设置面板中的科研专属后缀模型时，自动分流至科研专属端点与专属 Key。
	if rcfg := p.getResearchConfig(); !opts.CustomBase && rcfg.enabled() {
		if stripped, matched := matchSuffixedModel(in.Model, rcfg.ModelSuffix); matched {
			targetBase = rcfg.APIBase
			targetKey = rcfg.APIKey
			isOfficialPlan = false
			model = stripped
		}
	}
	if !modelIDPattern.MatchString(model) {
		return nil, pluginabi.NewError("model_not_found", "Invalid Step Plan model ID", http.StatusNotFound)
	}
	if stream && in.StreamID == "" {
		return nil, fmt.Errorf("CPA did not provide a stream identifier")
	}
	rawBody, err := requestBody(in.Payload, model, stream)
	if err != nil {
		return nil, pluginabi.NewError("invalid_request", err.Error(), http.StatusBadRequest)
	}
	sessionID := extractCallerSessionID(in.Headers)
	// 顶层执行预算设为 25 分钟，完整容纳 StepCode 官方 20 分钟高峰排队等待窗口与流式生成时长。
	ctx, cancel := context.WithTimeout(p.ctx, 25*time.Minute)
	response, err := p.openCompletion(ctx, targetBase, targetKey, rawBody, stream, isOfficialPlan, sessionID)
	if err != nil {
		cancel()
		return nil, err
	}
	headers := responseHeaders(response.Header)
	if stream {
		go p.forwardStream(response.Body, cancel, in.StreamID)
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
	return pluginapi.ExecutorResponse{Payload: data, Headers: headers}, nil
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

func (p *Plugin) openCompletion(ctx context.Context, apiBase, key string, body []byte, stream, isOfficialPlan bool, sessionID string) (*http.Response, error) {
	endpointURL := strings.TrimRight(apiBase, "/") + "/chat/completions"

	// 科研专属或自定义端点：直接发送纯净标准 OpenAI 请求头。
	if !isOfficialPlan {
		return p.sendStandardCompletion(ctx, endpointURL, key, body, stream, false)
	}

	// 官方 Step Plan 通道：只要活动赠送额度尚未耗尽且尚未过期，一律走 StepCode 桌面活动与排队通道。
	if p.shouldUseDesktopCampaignMode(ctx, key) {
		resp, err := p.sendDesktopCampaignCompletion(ctx, apiBase, endpointURL, key, body, stream, sessionID)
		if err == nil {
			return resp, nil
		}
		// 算力拥塞（upstream_capacity）、排队控制（queue_closed）、5xx 网络波动等场景严禁切走，仅在可能涉及配额/有效期变更的响应上做实时权威核验。
		if !mayIndicateCampaignDepletion(err) || !p.confirmCampaignExhaustedOrExpired(ctx, key) {
			return nil, err
		}
		// ListMyCreditGrants 已权威证实活动额度确已耗尽或过期，同轮无缝切换至正常套餐渠道完成本次请求。
	}

	// 活动额度已权威确认耗尽或已过期时，自动走正常套餐渠道（cli-proxy-api 请求头）。
	return p.sendStandardCompletion(ctx, endpointURL, key, body, stream, true)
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
		return nil, pluginabi.NewError("upstream_transport", "Unable to reach Step Plan model endpoint", http.StatusBadGateway)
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

func (p *Plugin) forwardStream(body io.ReadCloser, cancel context.CancelFunc, id string) {
	defer cancel()
	defer body.Close()
	err := streamEvents(body, func(chunk []byte) error {
		return p.call(pluginabi.MethodHostStreamEmit, map[string]any{"stream_id": id, "payload": chunk})
	})
	end := map[string]any{"stream_id": id}
	if err != nil {
		detail := pluginabi.NewError("upstream_stream", "Step Plan stream ended before completion", http.StatusBadGateway)
		end["error"], end["error_detail"] = detail.Message, detail
	}
	_ = p.call(pluginabi.MethodHostStreamClose, end)
}

func streamEvents(body io.Reader, emit func([]byte) error) error {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 32<<10), maxResponseBytes)
	var (
		event        bytes.Buffer
		sawCompleted bool
	)
	flushEvent := func() error {
		if event.Len() == 0 {
			return nil
		}
		chunk := event.Bytes()
		if bytes.Contains(chunk, []byte(`"usage":`)) || (bytes.Contains(chunk, []byte(`"finish_reason":`)) && !bytes.Contains(chunk, []byte(`"finish_reason":null`))) {
			sawCompleted = true
		}
		event.WriteByte('\n')
		if err := emit(event.Bytes()); err != nil {
			return err
		}
		event.Reset()
		return nil
	}
	for scanner.Scan() {
		line := scanner.Bytes()
		if payload, ok := bytes.CutPrefix(line, []byte("data:")); ok && bytes.Equal(bytes.TrimSpace(payload), []byte("[DONE]")) {
			if err := flushEvent(); err != nil {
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
	// 兼容部分网关在发送完终止 chunk 与 usage 后直接正常关闭连接而不附带 [DONE] 的情形。
	if sawCompleted {
		return nil
	}
	return io.ErrUnexpectedEOF
}
