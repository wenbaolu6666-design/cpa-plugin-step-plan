package stepplan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/wenbaolu6666-design/cpa-plugin-step-plan/internal/pluginabi"
	"github.com/wenbaolu6666-design/cpa-plugin-step-plan/internal/pluginapi"
)

const (
	ProviderID                = "step"
	OAuthProviderID           = "step-plan-oauth"
	PluginName                = "Step OAuth"
	modelID                   = "step-5"
	modelPrefix               = "step-plan/"
	modelAlias                = modelPrefix + modelID
	logoURL                   = "https://raw.githubusercontent.com/wenbaolu6666-design/cpa-plugin-step-plan/main/assets/logo.svg"
	clientName                = "cli-proxy-api"
	stepDesktopClientName     = "stepcode-desktop"
	defaultStepDesktopVersion = "1.0.2"
)

var Version = "0.1.26-test.ds-research.6"

var modelIDPattern = regexp.MustCompile("^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$")

type Plugin struct {
	ctx                 context.Context
	cancel              context.CancelFunc
	client              *http.Client
	authBase            string
	apiBase             string
	verMu               sync.RWMutex
	desktopVersion      string
	desktopFeedURL      string
	updaterOnce         sync.Once
	customQueueEndpoint string
	stepCodeLoginPath   string
	hostCall            func(string, []byte) ([]byte, error)
	cfgMu               sync.RWMutex
	researchCfg         researchConfig
	researchSyncMu      sync.Mutex
	syncedResearchSig   string
	loginsMu            sync.Mutex
	logins              map[string]*login
	sessionsMu          sync.Mutex
	sessions            map[string]dashboardSession
	campaignMu          sync.RWMutex
	campaignStates      map[string]campaignGrantState
}

func NewPlugin(hostCall func(string, []byte) ([]byte, error)) *Plugin {
	ctx, cancel := context.WithCancel(context.Background())
	// 克隆默认 Transport 以保留系统代理支持，同时调大连接池上限以降低多并发请求尾延迟。
	var transport http.RoundTripper
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		cloned := base.Clone()
		cloned.MaxIdleConns = 64
		cloned.MaxIdleConnsPerHost = 16
		cloned.IdleConnTimeout = 90 * time.Second
		cloned.TLSHandshakeTimeout = 10 * time.Second
		transport = cloned
	}
	return &Plugin{
		ctx: ctx, cancel: cancel, hostCall: hostCall,
		client: &http.Client{
			Transport: transport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		authBase:       "https://platform.stepfun.com",
		apiBase:        "https://api.stepfun.com/step_plan/v1",
		desktopVersion: detectLocalStepCodeReleaseVersion(),
		desktopFeedURL: defaultDesktopUpdateManifestURL,
		researchCfg:    parseResearchConfig(nil),
		logins:         make(map[string]*login),
		sessions:       make(map[string]dashboardSession),
		campaignStates: make(map[string]campaignGrantState),
	}
}

func pluginConfigFields() []pluginapi.ConfigField {
	return []pluginapi.ConfigField{
		{
			Name:        "research_enabled",
			Type:        pluginapi.ConfigFieldTypeBoolean,
			Default:     false,
			Description: "是否显示并启用 StepThesis 科研额度卡片（默认关闭；需同时填写 research_api_key 才会显示科研卡片）",
		},
		{
			Name:        "research_api_key",
			Type:        pluginapi.ConfigFieldTypeString,
			Default:     "",
			Description: "StepThesis 科研专属 API Key（开启 research_enabled 且填写此项后，自动生成或启用独立 StepThesis 科研凭据卡片，启用 step-plan/step-5-research 模型与独立额度统计）",
		},
	}
}

func (p *Plugin) HandleMethod(method string, raw []byte) (any, error) {
	switch method {
	case pluginabi.MethodPluginRegister, pluginabi.MethodPluginReconfigure, "plugin.reload":
		p.updatePluginConfig(raw)
		p.syncResearchCredentialAsync()
		p.updaterOnce.Do(p.startDesktopVersionUpdater)
		return map[string]any{
			"schema_version": pluginabi.SchemaVersion,
			"metadata": pluginapi.Metadata{
				Name: PluginName, Version: Version, Author: "wenbaolu6666-design", Logo: logoURL,
				GitHubRepository: "https://github.com/wenbaolu6666-design/cpa-plugin-step-plan",
				ConfigFields:     pluginConfigFields(),
			},
			"capabilities": map[string]any{
				"auth_provider": true, "model_provider": true, "executor": true, "quota_provider": true,
				"executor_model_scope":    pluginapi.ExecutorModelScopeOAuth,
				"executor_input_formats":  []string{"chat-completions", "openai-response"},
				"executor_output_formats": []string{"chat-completions", "openai-response"},
			},
		}, nil
	case pluginabi.MethodPluginQuiesce:
		return struct{}{}, nil
	case pluginabi.MethodPluginShutdown:
		p.cancel()
		return struct{}{}, nil
	case pluginabi.MethodAuthIdentifier:
		return map[string]any{
			"identifier": OAuthProviderID, "identifiers": []string{OAuthProviderID},
			"credential_providers": []string{ProviderID, OAuthProviderID},
			"entries":              []pluginapi.AuthProviderEntry{{Identifier: OAuthProviderID, Name: "Step", Logo: logoURL}},
		}, nil
	case pluginabi.MethodExecutorIdentifier, pluginabi.MethodQuotaIdentifier:
		return map[string]any{
			"identifier": ProviderID, "identifiers": []string{ProviderID, OAuthProviderID},
			"credential_providers": []string{ProviderID, OAuthProviderID},
		}, nil
	case pluginabi.MethodQuotaDescribe:
		return pluginapi.QuotaDescribeResponse{SupportedProviders: []string{ProviderID, OAuthProviderID}, DisplayName: "Step Plan"}, nil
	case pluginabi.MethodQuotaFetch:
		return p.quotaForAuth(raw)
	case pluginabi.MethodAuthLoginStart:
		return p.startLogin()
	case pluginabi.MethodAuthLoginPoll:
		var req pluginapi.AuthLoginPollRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, err
		}
		return p.pollLogin(req.State)
	case pluginabi.MethodAuthParse:
		return parseAuth(raw)
	case pluginabi.MethodAuthRefresh:
		return refreshAuth(raw)
	case pluginabi.MethodModelStatic:
		return pluginapi.ModelResponse{Provider: ProviderID, Models: []pluginapi.ModelInfo{}}, nil
	case pluginabi.MethodModelForAuth:
		return p.modelsForAuth(raw)
	case pluginabi.MethodExecutorExecute, pluginabi.MethodExecutorExecuteStream:
		return p.execute(raw, method == pluginabi.MethodExecutorExecuteStream)
	case pluginabi.MethodExecutorCountTokens:
		return nil, pluginabi.NewError("not_implemented", "Step Plan token counting is unavailable in this build", http.StatusNotImplemented)
	default:
		return nil, fmt.Errorf("unknown method: %s", method)
	}
}

func (p *Plugin) call(method string, payload any) error {
	return p.callWithResult(method, payload, nil)
}

func (p *Plugin) callWithResult(method string, payload any, out any) error {
	if p.hostCall == nil {
		return errors.New("CPA host callback unavailable")
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	raw, err := p.hostCall(method, data)
	if err != nil {
		return err
	}
	var reply pluginabi.Envelope
	if len(raw) > 0 && json.Unmarshal(raw, &reply) == nil {
		if !reply.OK {
			if reply.Error != nil && reply.Error.Message != "" {
				return errors.New(reply.Error.Message)
			}
			return errors.New("CPA host rejected callback")
		}
		if out != nil && len(reply.Result) > 0 {
			if err := json.Unmarshal(reply.Result, out); err != nil {
				return err
			}
		}
	}
	return nil
}

func upstreamError(status int, operation string) *pluginabi.Error {
	return buildUpstreamError(status, operation, "", "", 0)
}

// upstreamErrorFromResponse 提取非 2xx 响应中的上游错误消息、限流作用域与 Retry-After，确保宿主准确识别配额耗尽与限流。
func upstreamErrorFromResponse(resp *http.Response, operation string) *pluginabi.Error {
	if resp == nil {
		return upstreamError(http.StatusBadGateway, operation)
	}
	retryAfter := 0
	if rawRetry := strings.TrimSpace(resp.Header.Get("Retry-After")); rawRetry != "" {
		if sec, err := strconv.Atoi(rawRetry); err == nil && sec > 0 {
			retryAfter = sec
		}
	} else if rawRetryMs := strings.TrimSpace(resp.Header.Get(retryAfterMsHeader)); rawRetryMs != "" {
		if ms, err := strconv.ParseInt(rawRetryMs, 10, 64); err == nil && ms > 0 {
			retryAfter = int((ms + 999) / 1000)
		}
	}
	limitScope := strings.ToLower(strings.TrimSpace(resp.Header.Get(limitScopeHeader)))
	var detail string
	if resp.Body != nil {
		if buf, err := io.ReadAll(io.LimitReader(resp.Body, 8192)); err == nil && len(buf) > 0 {
			detail = extractErrorSummary(buf)
		}
	}
	return buildUpstreamError(resp.StatusCode, operation, detail, limitScope, retryAfter)
}

func buildUpstreamError(status int, operation, detail, limitScope string, retryAfter int) *pluginabi.Error {
	op := strings.TrimSpace(operation)
	if status == http.StatusUnauthorized {
		msg := op + ": Step Plan credential rejected; sign in again"
		if detail != "" {
			msg += " (" + detail + ")"
		}
		return pluginabi.NewError("unauthorized", msg, status)
	}
	msg := fmt.Sprintf("%s: Step Plan returned HTTP %d", op, status)
	if detail != "" {
		msg += " (" + detail + ")"
	}
	code := "upstream_error"
	retryable := false
	if status == http.StatusTooManyRequests {
		low := strings.ToLower(detail)
		switch limitScope {
		case "user_quota":
			code = "quota_exceeded"
		case "upstream_capacity":
			code = "rate_limited"
			retryable = true
			if !strings.Contains(low, "upstream_capacity") {
				msg += " [upstream_capacity]"
			}
		default:
			if strings.Contains(low, "no left credit") || strings.Contains(low, "insufficient") ||
				strings.Contains(low, "quota") || strings.Contains(low, "balance") || strings.Contains(detail, "额度") {
				code = "quota_exceeded"
			} else {
				code = "rate_limited"
				retryable = true
			}
		}
	} else if status >= 500 {
		retryable = true
	}
	errObj := pluginabi.NewError(code, msg, status)
	errObj.Retryable = retryable
	if retryAfter > 0 {
		errObj.RetryAfterSeconds = retryAfter
	}
	return errObj
}

var secretTokenScrubber = regexp.MustCompile(`(?i)(bearer\s+[a-z0-9._-]+|ak-[a-z0-9]{8,})`)

func extractErrorSummary(raw []byte) string {
	var envelope struct {
		Message string `json:"message"`
		Msg     string `json:"msg"`
		Error   any    `json:"error"`
	}
	var candidate string
	if json.Unmarshal(raw, &envelope) == nil {
		switch e := envelope.Error.(type) {
		case string:
			candidate = e
		case map[string]any:
			if m, ok := e["message"].(string); ok {
				candidate = m
			}
		}
		if candidate == "" {
			candidate = envelope.Message
		}
		if candidate == "" {
			candidate = envelope.Msg
		}
	}
	if candidate == "" {
		candidate = string(raw)
	}
	candidate = strings.Join(strings.Fields(strings.TrimSpace(candidate)), " ")
	candidate = secretTokenScrubber.ReplaceAllString(candidate, "[REDACTED]")
	if len(candidate) > 240 {
		candidate = candidate[:240] + "..."
	}
	return candidate
}

func noRefreshBefore() time.Time {
	return time.Date(9999, time.January, 1, 0, 0, 0, 0, time.UTC)
}
