package stepplan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/wenbaolu6666-design/cpa-plugin-step-plan/internal/pluginabi"
	"github.com/wenbaolu6666-design/cpa-plugin-step-plan/internal/pluginapi"
)

const (
	ProviderID  = "step-plan-oauth"
	Version     = "0.1.5"
	modelID     = "step-5"
	modelPrefix = "step-plan/"
	modelAlias  = modelPrefix + modelID
	logoURL     = "https://raw.githubusercontent.com/wenbaolu6666-design/cpa-plugin-step-plan/main/assets/logo.svg"
	clientName  = "cli-proxy-api"
)

var modelIDPattern = regexp.MustCompile("^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$")

type Plugin struct {
	ctx               context.Context
	cancel            context.CancelFunc
	client            *http.Client
	authBase          string
	apiBase           string
	stepCodeLoginPath string
	hostCall          func(string, []byte) ([]byte, error)
	loginsMu          sync.Mutex
	logins            map[string]*login
	sessionsMu        sync.Mutex
	sessions          map[string]dashboardSession
}

func NewPlugin(hostCall func(string, []byte) ([]byte, error)) *Plugin {
	ctx, cancel := context.WithCancel(context.Background())
	return &Plugin{
		ctx: ctx, cancel: cancel, hostCall: hostCall,
		client: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
		authBase: "https://platform.stepfun.com",
		apiBase:  "https://api.stepfun.com/step_plan/v1",
		logins:   make(map[string]*login),
		sessions: make(map[string]dashboardSession),
	}
}

func (p *Plugin) HandleMethod(method string, raw []byte) (any, error) {
	switch method {
	case pluginabi.MethodPluginRegister, pluginabi.MethodPluginReconfigure:
		return map[string]any{
			"schema_version": pluginabi.SchemaVersion,
			"metadata": pluginapi.Metadata{
				Name: ProviderID, Version: Version, Author: "wenbaolu6666-design", Logo: logoURL,
				GitHubRepository: "https://github.com/wenbaolu6666-design/cpa-plugin-step-plan",
			},
			"capabilities": map[string]any{
				"auth_provider": true, "model_provider": true, "executor": true, "quota_provider": true,
				"executor_model_scope":    pluginapi.ExecutorModelScopeOAuth,
				"executor_input_formats":  []string{"chat-completions"},
				"executor_output_formats": []string{"chat-completions"},
			},
		}, nil
	case pluginabi.MethodPluginQuiesce:
		return struct{}{}, nil
	case pluginabi.MethodPluginShutdown:
		p.cancel()
		return struct{}{}, nil
	case pluginabi.MethodAuthIdentifier:
		return map[string]any{
			"identifier": ProviderID, "identifiers": []string{ProviderID},
			"credential_providers": []string{ProviderID},
			"entries":              []pluginapi.AuthProviderEntry{{Identifier: ProviderID, Name: "Step Plan", Logo: logoURL}},
		}, nil
	case pluginabi.MethodExecutorIdentifier, pluginabi.MethodQuotaIdentifier:
		return map[string]any{
			"identifier": ProviderID, "identifiers": []string{ProviderID},
			"credential_providers": []string{ProviderID},
		}, nil
	case pluginabi.MethodQuotaDescribe:
		return pluginapi.QuotaDescribeResponse{SupportedProviders: []string{ProviderID}, DisplayName: "Step Plan"}, nil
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
	if len(raw) > 0 && json.Unmarshal(raw, &reply) == nil && !reply.OK {
		return errors.New("CPA host rejected stream callback")
	}
	return nil
}

func upstreamError(status int, operation string) *pluginabi.Error {
	if status == http.StatusUnauthorized {
		return pluginabi.NewError("unauthorized", operation+": Step Plan credential rejected; sign in again", status)
	}
	return pluginabi.NewError("upstream_error", fmt.Sprintf("%s: Step Plan returned HTTP %d", strings.TrimSpace(operation), status), status)
}

func noRefreshBefore() time.Time {
	return time.Date(9999, time.January, 1, 0, 0, 0, 0, time.UTC)
}
