package stepplan

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wenbaolu6666-design/cpa-plugin-step-plan/internal/pluginabi"
	"github.com/wenbaolu6666-design/cpa-plugin-step-plan/internal/pluginapi"
)

func TestBrowserLoginProducesOnlyPlanCredential(t *testing.T) {
	var proof string
	var authCalls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authCalls++
		switch r.URL.Path {
		case loginPath + "/init":
			proof = r.Header.Get("Authorization")
			if r.Method != "POST" || !strings.HasPrefix(proof, "Bearer ") || len(proof) != 71 {
				t.Errorf("invalid authorization initializer")
			}
			var data struct {
				Profile string
				Client  map[string]string
			}
			if err := json.NewDecoder(r.Body).Decode(&data); err != nil {
				t.Errorf("decode login initializer: %v", err)
			}
			if data.Profile != "step_plan" || data.Client["name"] != clientName {
				t.Error("wrong subscription profile or client identity")
			}
			fmt.Fprintf(w, `{"status":0,"flow_id":"flow-123","poll_interval_sec":2,"expires_at":%d}`, time.Now().Add(time.Minute).Unix())
		case "/models":
			if r.Header.Get("Authorization") != "Bearer example-issued-key" {
				t.Error("catalog did not use the authorized credential")
			}
			fmt.Fprint(w, `{"data":[
			  {"id":"step-5","supported_protocols":["chat"],"max_input_tokens":1024000,"reasoning_effort_support_list":["low","max"]},
			  {"id":"step-5","supported_protocols":["chat"]},
			  {"id":"step-3.7-flash","supported_protocols":["chat"],"enable_vision_input":true},
			  {"id":"stepaudio-2.5-asr","model_type":"语音识别"}
			]}`)
		case loginPath + "/poll/flow-123":
			if r.Method != "GET" || proof != r.Header.Get("Authorization") {
				t.Error("poll did not use the login session proof")
			}
			fmt.Fprint(w, `{"state":"ready","uid":"owner","credential":{"api_key":"example-issued-key","login":{"access_token":"unused-website-session"}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	p := NewPlugin(nil)
	defer p.cancel()
	p.authBase, p.apiBase = server.URL, server.URL
	start, err := p.startLogin()
	if err != nil || !strings.Contains(start.URL, "flow_id=flow-123") || strings.Contains(start.URL, proof) || start.State == "flow-123" {
		t.Fatalf("unexpected start result: %v", err)
	}
	got, err := p.pollLogin(start.State)
	if err != nil || got.Status != pluginapi.AuthLoginStatusSuccess || got.Auth.Metadata["api_key"] != "example-issued-key" {
		t.Fatalf("login did not return Plan credential: %v", err)
	}
	encoded := marshal(t, got)
	if strings.Contains(string(encoded), "unused-website-session") {
		t.Fatal("credential retained unrelated website session")
	}
	repeated, err := p.pollLogin(start.State)
	if err != nil || repeated.Auth.ID != got.Auth.ID || authCalls != 2 {
		t.Fatalf("completed poll was not idempotent: calls=%d err=%v", authCalls, err)
	}
	models, err := p.modelsForAuth(marshal(t, pluginapi.AuthModelRequest{AuthProvider: ProviderID, Metadata: got.Auth.Metadata}))
	if err != nil || len(models.Models) != 2 || models.Models[0].ID != modelAlias || models.Models[0].Name != modelID || models.Models[1].ID != "step-plan/step-3.7-flash" {
		t.Fatalf("model not published for authenticated account: %v", err)
	}
}

func TestExecutorPreservesToolsAndEmitsNativeSSE(t *testing.T) {
	callbacks := make(chan string, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/step_plan/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer example-issued-key" ||
			r.Header.Get("X-Step-Client") != stepDesktopClientName || r.Header.Get("X-Step-Client-Version") == "" || r.Header.Get("X-Session-Id") == "" {
			t.Error("incorrect model endpoint, authentication, or desktop campaign headers")
		}
		var body struct {
			Model   string
			Stream  bool
			Options struct {
				IncludeUsage bool `json:"include_usage"`
			} `json:"stream_options"`
			Tools      []json.RawMessage
			ToolChoice string `json:"tool_choice"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if body.Model != "step-3.7-flash" || len(body.Tools) != 1 || body.ToolChoice != "auto" {
			t.Error("model wire request did not preserve caller tools")
		}
		if body.Stream {
			if !body.Options.IncludeUsage {
				t.Error("stream did not request usage")
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"model\":\"step-plan/step-3.7-flash\",\"choices\":[{\"delta\":{\"content\":\"OK\"}}]}\r\n\r\n")
			fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":10}}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"model":"step-plan/step-3.7-flash","usage":{"prompt_tokens":7}}`)
	}))
	defer server.Close()
	p := NewPlugin(func(method string, data []byte) ([]byte, error) {
		var value struct {
			StreamID string `json:"stream_id"`
			Payload  []byte `json:"payload"`
			Error    string `json:"error"`
		}
		if err := json.Unmarshal(data, &value); err != nil || value.StreamID != "stream-1" || value.Error != "" {
			t.Errorf("invalid stream callback: %s, %v", method, err)
		}
		callbacks <- method + ":" + string(value.Payload)
		return []byte(`{"ok":true}`), nil
	})
	defer p.cancel()
	p.apiBase = server.URL + "/step_plan/v1"
	request := marshal(t, executionRequest{
		ExecutorRequest: pluginapi.ExecutorRequest{
			Model: "step-plan/step-3.7-flash", AuthProvider: ProviderID,
			AuthMetadata: map[string]any{"api_key": "example-issued-key"},
			Payload:      []byte(`{"messages":[{"role":"user","content":"test"}],"tools":[{"type":"function","function":{"name":"test"}}],"tool_choice":"auto"}`),
		},
		StreamID: "stream-1",
	})
	got, err := p.execute(request, false)
	if err != nil || !strings.Contains(string(got.(pluginapi.ExecutorResponse).Payload), `"prompt_tokens":7`) || !strings.Contains(string(got.(pluginapi.ExecutorResponse).Payload), `"service_tier":"campaign"`) {
		t.Fatalf("normal completion failed or missing campaign tier: %v", err)
	}
	if payload := string(got.(pluginapi.ExecutorResponse).Payload); !strings.Contains(payload, `"model":"step-3.7-flash"`) || strings.Contains(payload, `"model":"step-plan/`) {
		t.Fatalf("normal completion did not normalize response model: %s", payload)
	}
	if _, err := p.execute(request, true); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{pluginabi.MethodHostStreamEmit + `:data: {`, `"prompt_tokens":10`, pluginabi.MethodHostStreamClose + ":"} {
		select {
		case got := <-callbacks:
			if !strings.Contains(got, want) || strings.Contains(got, "[DONE]") {
				t.Fatalf("unexpected stream callback %q for %q", got, want)
			}
			if strings.Contains(got, `"prompt_tokens":10`) && !strings.Contains(got, `"service_tier":"campaign"`) {
				t.Fatalf("expected usage SSE frame to carry campaign service_tier, got %q", got)
			}
			if strings.Contains(got, `"model":"step-plan/`) || (strings.Contains(got, `"choices"`) && !strings.Contains(got, `"model":"step-3.7-flash"`)) {
				t.Fatalf("stream callback did not normalize response model: %q", got)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for CPA stream callback")
		}
	}
}

func marshal(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func makeTestJWT(oasisID string, exp int64) string {
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256"}`))
	body := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"oasis_id":%s,"exp":%d}`, oasisID, exp)))
	return hdr + "." + body + ".sig"
}

func TestPlanQuotaShowsSubscriptionAndEmptyTopUp(t *testing.T) {
	var balanceCalls atomic.Int32
	var refreshCalls atomic.Int32
	freshAccess := makeTestJWT("379874586525929472", time.Now().Add(30*time.Minute).Unix())
	campaignExpiry := time.Now().Add(6 * 24 * time.Hour).Unix()
	staleAccess := makeTestJWT("379874586525929472", time.Now().Add(10*time.Minute).Unix())
	refreshTok := makeTestJWT("379874586525929472", time.Now().Add(24*time.Hour).Unix())

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/step_plan/v1/usage":
			if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer example-issued-key" {
				t.Error("incorrect quota endpoint or credential")
			}
			// subscription.expires_at_ms = 1798286035000 -> 2026-12-26 19:53:55 CST (UTC+8)
			fmt.Fprint(w, `{"account":{"id":"379874586525929472"},"plan":{"name":"Token Plus","subscription":{"id":"17719","expires_at_ms":1798286035000}},"quota":{"credit_buckets":[
				{"type":"subscription","total":"1600000000","remaining":"1200000000","resets_at_ms":1797695400000,"expires_at_ms":1798218000000},
				{"type":"topup","total":1000,"remaining":0}
			]}}`)
		case creditGrantsPath:
			if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer example-issued-key" || r.Header.Get("Connect-Protocol-Version") != "1" {
				t.Error("incorrect campaign grants endpoint or headers")
			}
			fmt.Fprintf(w, `{"status":1,"desc":"ok","total":{"credit_total":"200000000","credit_used":"0","credit_residual":"200000000"},"grants":[
				{"series_code":"2026-1208","name":"200M","status":2,"credit_total":"200000000","credit_residual":"200000000","expire_at":%d},
				{"series_code":"2026-old","name":"old","status":4,"credit_total":"100","credit_residual":"0","expire_at":"1999999999"}
			]}`, campaignExpiry)
		case passportRefreshPath:
			refreshCalls.Add(1)
			fmt.Fprintf(w, `{"accessToken":{"raw":%q,"mode":2,"duration":1800}}`, freshAccess)
		case accountBalancePath:
			call := balanceCalls.Add(1)
			if call == 1 && strings.HasPrefix(r.Header.Get("Oasis-Token"), staleAccess+"...") {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if !strings.HasPrefix(r.Header.Get("Oasis-Token"), freshAccess+"...") {
				t.Errorf("expected refreshed Oasis-Token, got %q", r.Header.Get("Oasis-Token"))
			}
			fmt.Fprint(w, `{"balance":"9987","cost_total":"313"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	p := NewPlugin(nil)
	defer p.cancel()
	p.authBase = server.URL
	p.apiBase = server.URL + "/step_plan/v1"
	p.stepCodeLoginPath = filepath.Join(t.TempDir(), "missing.json")
	data := marshal(t, pluginapi.QuotaFetchRequest{
		AuthID:   "step-plan-test",
		Provider: ProviderID,
		Metadata: map[string]any{
			"api_key": "example-issued-key",
			"login": map[string]any{
				"access_token":  staleAccess,
				"refresh_token": refreshTok,
				"app_id":        "10300",
				"device_id":     "dev-1",
			},
		},
	})
	quota, err := p.quotaForAuth(data)
	if err != nil || quota.Subscription == nil || quota.Subscription.Plan != "Token Plus" || len(quota.Groups) != 1 {
		t.Fatalf("missing quota: %v", err)
	}
	if quota.Groups[0].DisplayName != "" {
		t.Fatalf("expected empty group DisplayName so bucket window renders cleanly, got %q", quota.Groups[0].DisplayName)
	}
	rows := quota.Groups[0].Buckets
	if len(rows) != 3 {
		t.Fatalf("expected 3 buckets (campaign, subscription, topup), got %+v", rows)
	}
	if rows[0].Window != "活动额度（7天）" || rows[0].RemainingFraction != 1 || rows[0].ResetTime == "" || !strings.Contains(rows[0].Description, "已用 0 · 剩余 2亿 / 2亿 积分 · 到期 "+time.Unix(campaignExpiry, 0).In(cstZone).Format("2006-01-02")) {
		t.Fatalf("incorrect campaign bucket: %+v", rows[0])
	}
	if rows[1].Window != "月度订阅额度" || rows[1].RemainingFraction != .75 || rows[1].ResetTime == "" || !strings.Contains(rows[1].Description, "已用 4亿 · 剩余 12亿 / 16亿 积分 · 有效期至 2026-12-26 19:53") {
		t.Fatalf("incorrect subscription bucket: %+v", rows[1])
	}
	if rows[2].Window != "加油包" || rows[2].RemainingFraction != 0 {
		t.Fatalf("incorrect topup bucket: %+v", rows[2])
	}
	if refreshCalls.Load() != 1 || len(quota.Summary) != 2 {
		t.Fatalf("expected 2 currency summary metrics without expiry stub row, got refresh=%d summary=%+v", refreshCalls.Load(), quota.Summary)
	}
	if quota.Summary[0].Label != "开放平台现金余额" || quota.Summary[0].Value != 99.87 || quota.Summary[0].Currency != "CNY" {
		t.Fatalf("unexpected balance metric: %+v", quota.Summary[0])
	}
	if quota.Summary[1].Label != "累计消费" || quota.Summary[1].Value != 3.13 || quota.Summary[1].Currency != "CNY" {
		t.Fatalf("unexpected cost metric: %+v", quota.Summary[1])
	}
}

func TestLocalStepCodeSessionAccountIsolation(t *testing.T) {
	tmpDir := t.TempDir()
	loginFile := filepath.Join(tmpDir, "step-login.json")
	otherUserToken := makeTestJWT("999999999", time.Now().Add(time.Hour).Unix())
	if err := os.WriteFile(loginFile, []byte(fmt.Sprintf(`{"accessToken":%q,"refreshToken":%q,"appId":"10300","deviceId":"dev-x"}`, otherUserToken, otherUserToken)), 0o600); err != nil {
		t.Fatal(err)
	}
	p := NewPlugin(nil)
	defer p.cancel()
	p.stepCodeLoginPath = loginFile
	if _, ok := p.discoverLocalDashboardSession("379874586525929472", ""); ok {
		t.Fatal("must not adopt a local StepCode session belonging to a different oasis_id")
	}
	if _, ok := p.discoverLocalDashboardSession("999999999", ""); !ok {
		t.Fatal("expected matching oasis_id session to be adopted")
	}
}

func TestPlanQuotaDegradesGracefullyAndSupportsCampaignOnly(t *testing.T) {
	t.Run("campaign endpoint failure preserves subscription quota", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/step_plan/v1/usage" {
				fmt.Fprint(w, `{"plan":{"name":"Token Plus"},"quota":{"credit_buckets":[
					{"type":"subscription","total":"100","remaining":"50"}
				]}}`)
				return
			}
			w.WriteHeader(http.StatusBadGateway)
		}))
		defer server.Close()
		p := NewPlugin(nil)
		defer p.cancel()
		p.authBase = server.URL
		p.apiBase = server.URL + "/step_plan/v1"
		p.stepCodeLoginPath = filepath.Join(t.TempDir(), "missing.json")
		data := marshal(t, pluginapi.QuotaFetchRequest{
			Provider: ProviderID, Metadata: map[string]any{"api_key": "example-issued-key"},
		})
		quota, err := p.quotaForAuth(data)
		if err != nil || len(quota.Groups) != 1 || len(quota.Groups[0].Buckets) != 1 || quota.Groups[0].Buckets[0].Window != "月度订阅额度" {
			t.Fatalf("expected fallback subscription quota, got %+v, err=%v", quota, err)
		}
	})

	t.Run("campaign-only account without paid subscription still reports campaign quota", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/step_plan/v1/usage" {
				fmt.Fprint(w, `{"plan":{"name":""},"quota":{"credit_buckets":[]}}`)
				return
			}
			if r.URL.Path == creditGrantsPath {
				fmt.Fprintf(w, `{"status":1,"total":{"credit_total":"50000000","credit_residual":"25000000"},"grants":[
					{"status":2,"credit_total":"50000000","credit_residual":"25000000","expire_at":%d}
				]}`, time.Now().Add(6*24*time.Hour).Unix())
				return
			}
			http.NotFound(w, r)
		}))
		defer server.Close()
		p := NewPlugin(nil)
		defer p.cancel()
		p.authBase = server.URL
		p.apiBase = server.URL + "/step_plan/v1"
		p.stepCodeLoginPath = filepath.Join(t.TempDir(), "missing.json")
		data := marshal(t, pluginapi.QuotaFetchRequest{
			Provider: ProviderID, Metadata: map[string]any{"api_key": "example-issued-key"},
		})
		quota, err := p.quotaForAuth(data)
		if err != nil || len(quota.Groups) != 1 || len(quota.Groups[0].Buckets) != 1 {
			t.Fatalf("expected campaign-only quota, got %+v, err=%v", quota, err)
		}
		got := quota.Groups[0].Buckets[0]
		if !strings.HasPrefix(got.Window, "活动额度（") || got.RemainingFraction != 0.5 || got.ResetTime == "" {
			t.Fatalf("unexpected campaign-only bucket: %+v", got)
		}
	})
}

func TestCustomResearchEndpointCatalogExecutionAndQuota(t *testing.T) {
	var unlimitedMode atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-research-key" {
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, `{"msg":"invalid key ak-1234567890abcdef"}`)
			return
		}
		switch r.URL.Path {
		case "/v1/models":
			fmt.Fprint(w, `{"data":[{"created":1796390248,"id":"step-5","object":"model","owned_by":"system","support_apis":[
				{"id":"chat","desc":"chat"},
				{"id":"responses","desc":"responses"}
			]}]}`)
		case "/v1/chat/completions":
			var body struct {
				Model  string `json:"model"`
				Stream bool   `json:"stream"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode completion request: %v", err)
			}
			if body.Model != "step-5" {
				t.Errorf("expected stripped upstream model step-5, got %q", body.Model)
			}
			if body.Stream {
				w.Header().Set("Content-Type", "text/event-stream")
				// 验证无 [DONE] 但包含 finish_reason 与 usage 的正常流闭合。
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Hi\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":1}}\n\n")
				return
			}
			w.Header().Set("Retry-After", "45")
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"error":{"message":"you have no left credit for step plan with Bearer secret123"}}`)
		case defaultDeskCostPath:
			if unlimitedMode.Load() {
				fmt.Fprint(w, `{"code":200,"msg":"success","data":{"usage_summary":{"unlimited":true,"used":12.5,"cost_currency":"CNY","period_key":"total"},"budget_pool_usages":[{"pool_name":"StepThesis","binding_enabled":true,"binding_unlimited":true,"used":12.5,"cost_currency":"CNY"}]}}`)
				return
			}
			fmt.Fprint(w, `{"code":200,"msg":"success","data":{"usage_summary":{"unlimited":false,"used":0,"total":1000,"cost_currency":"CNY","reset_cycle":"none","period_key":"total","total_calls":0},"budget_pool_usages":[{"pool_name":"StepThesis","binding_enabled":true,"total_quota":1000,"binding_quota_limit":1000,"remaining_quota":1000,"used":0,"cost_currency":"CNY","total_calls":0}]}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	rawCred := []byte(fmt.Sprintf(`{"type":%q,"api_key":"test-research-key","api_base":%q,"expires_at":"2027-01-05T22:54:00+08:00","label":"StepThesis"}`, ProviderID, server.URL+"/v1"))
	parsed, err := parseAuth(marshal(t, pluginapi.AuthParseRequest{Provider: ProviderID, RawJSON: rawCred}))
	if err != nil || !parsed.Handled || !strings.HasPrefix(parsed.Auth.ID, ProviderID+"-") || parsed.Auth.Label != "StepThesis" {
		t.Fatalf("expected auto-derived account_id and custom label, got %+v, err=%v", parsed, err)
	}

	callbacks := make(chan string, 4)
	p := NewPlugin(func(method string, data []byte) ([]byte, error) {
		var ev struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(data, &ev)
		callbacks <- method + ":" + ev.Error
		return []byte(`{"ok":true}`), nil
	})
	defer p.cancel()

	models, err := p.modelsForAuth(marshal(t, pluginapi.AuthModelRequest{
		AuthProvider: ProviderID, StorageJSON: rawCred, Metadata: parsed.Auth.Metadata,
	}))
	if err != nil || len(models.Models) != 1 {
		t.Fatalf("expected 1 research model, got %+v, err=%v", models, err)
	}
	m := models.Models[0]
	if m.ID != "step-plan/step-5-research" || m.Name != "step-5-research" || m.ContextLength != 1_000_000 || m.MaxCompletionTokens != 65_536 || m.Thinking == nil {
		t.Fatalf("unexpected research model metadata: %+v", m)
	}

	// 验证非流式 429 额度耗尽错误分类、Retry-After 与敏感令牌脱敏。
	execReq := marshal(t, executionRequest{
		ExecutorRequest: pluginapi.ExecutorRequest{
			Model: "step-plan/step-5-research", AuthProvider: ProviderID,
			StorageJSON: rawCred, AuthMetadata: parsed.Auth.Metadata,
			Payload: []byte(`{"messages":[{"role":"user","content":"ping"}]}`),
		},
		StreamID: "s-research",
	})
	_, execErr := p.execute(execReq, false)
	abiErr, ok := execErr.(*pluginabi.Error)
	if !ok || abiErr.Code != "quota_exceeded" || abiErr.RetryAfterSeconds != 45 || strings.Contains(abiErr.Message, "secret123") || !strings.Contains(abiErr.Message, "no left credit") {
		t.Fatalf("unexpected 429 error mapping: %+v (%v)", abiErr, execErr)
	}

	// 验证无 [DONE] 的完成流正常闭合。
	if _, err := p.execute(execReq, true); err != nil {
		t.Fatalf("stream execute failed: %v", err)
	}
	for _, wantPrefix := range []string{pluginabi.MethodHostStreamEmit + ":", pluginabi.MethodHostStreamClose + ":"} {
		select {
		case got := <-callbacks:
			if !strings.HasPrefix(got, wantPrefix) || strings.HasSuffix(got, "before completion") {
				t.Fatalf("unexpected stream callback %q (want prefix %q)", got, wantPrefix)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for stream callbacks")
		}
	}

	// 验证专属科研预算池配额与到期时间、待激活提示。
	quota, err := p.quotaForAuth(marshal(t, pluginapi.QuotaFetchRequest{
		AuthID: parsed.Auth.ID, Provider: ProviderID, StorageJSON: rawCred, Metadata: parsed.Auth.Metadata,
	}))
	if err != nil || quota.Subscription == nil || quota.Subscription.Plan != "StepThesis 科研计划" {
		t.Fatalf("unexpected research quota response: %+v, err=%v", quota, err)
	}
	row := quota.Groups[0].Buckets[0]
	if !strings.HasPrefix(row.Window, "科研专属额度（") || !strings.HasSuffix(row.Window, "天）") || row.RemainingFraction != 1 || row.ResetTime == "" ||
		!strings.Contains(row.Description, "已用 ¥0.00 · 剩余 ¥1000.00 / ¥1000.00") ||
		!strings.Contains(row.Description, "有效期至 2027-01-05 22:54") ||
		!strings.Contains(row.Description, "待首次调用激活") {
		t.Fatalf("unexpected research quota bucket: %+v", row)
	}
	if len(quota.Summary) != 0 {
		t.Fatalf("expected no duplicate expiry stub row in research quota summary, got: %+v", quota.Summary)
	}

	// 验证 unlimited 模式分支。
	unlimitedMode.Store(true)
	uQuota, err := p.quotaForAuth(marshal(t, pluginapi.QuotaFetchRequest{
		AuthID: parsed.Auth.ID, Provider: ProviderID, StorageJSON: rawCred, Metadata: parsed.Auth.Metadata,
	}))
	if err != nil || uQuota.Groups[0].Buckets[0].RemainingFraction != 1 || !strings.Contains(uQuota.Groups[0].Buckets[0].Description, "已用 ¥12.50（不限额）") {
		t.Fatalf("unexpected unlimited quota bucket: %+v, err=%v", uQuota, err)
	}
}

func TestStandaloneResearchCardProvisionedViaPluginConfig(t *testing.T) {
	var hitSub, hitResearch, saveCalls atomic.Int32
	subServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/step_plan/v1/models":
			fmt.Fprint(w, `{"data":[{"id":"step-5","supported_protocols":["chat"]}]}`)
		case "/step_plan/v1/chat/completions":
			if r.Header.Get("Authorization") != "Bearer sub-key" {
				t.Errorf("expected subscription key, got %q", r.Header.Get("Authorization"))
			}
			hitSub.Add(1)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"choices":[{"message":{"content":"from-sub"}}]}`)
		case "/step_plan/v1/usage":
			fmt.Fprint(w, `{"plan":{"name":"Token Plus"},"quota":{"credit_buckets":[{"type":"subscription","total":"100","remaining":"60"}]}}`)
		case creditGrantsPath:
			fmt.Fprintf(w, `{"status":1,"total":{"credit_total":"200","credit_residual":"200"},"grants":[{"status":2,"credit_total":"200","credit_residual":"200","expire_at":%d}]}`, time.Now().Add(6*24*time.Hour).Unix())
		default:
			http.NotFound(w, r)
		}
	}))
	defer subServer.Close()

	resServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer res-key" {
			t.Errorf("expected research key, got %q", r.Header.Get("Authorization"))
		}
		switch r.URL.Path {
		case "/v1/models":
			fmt.Fprint(w, `{"data":[{"id":"step-5","support_apis":[{"id":"chat"}]}]}`)
		case "/v1/chat/completions":
			if r.Header.Get("X-Step-Client") != "" {
				t.Errorf("research endpoint must not leak desktop X-Step-Client header, got %q", r.Header.Get("X-Step-Client"))
			}
			var body struct {
				Model string `json:"model"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.Model != "step-5" {
				t.Errorf("expected upstream model step-5, got %q", body.Model)
			}
			hitResearch.Add(1)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"choices":[{"message":{"content":"from-research"}}]}`)
		case defaultDeskCostPath:
			fmt.Fprint(w, `{"code":200,"data":{"usage_summary":{"unlimited":false,"used":1.9929,"total":1000,"cost_currency":"CNY","reset_cycle":"none","period_key":"total","total_calls":8,"total_tokens":244013},"budget_pool_usages":[{"pool_name":"StepThesis","binding_enabled":true,"total_quota":1000,"binding_quota_limit":1000,"remaining_quota":998.0071,"used":1.9929,"cost_currency":"CNY","reset_cycle":"none","period_key":"total","total_calls":8}]}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer resServer.Close()

	// 模拟宿主 auth 目录与 host.auth.list / get / save 回调。
	var savedName string
	var savedJSON []byte
	hostCB := func(method string, payload []byte) ([]byte, error) {
		switch method {
		case pluginabi.MethodHostAuthList:
			if savedName == "" {
				return marshal(t, pluginabi.Envelope{OK: true, Result: json.RawMessage(`{"files":[]}`)}), nil
			}
			res := fmt.Sprintf(`{"files":[{"auth_index":"research-idx","name":%q}]}`, savedName)
			return marshal(t, pluginabi.Envelope{OK: true, Result: json.RawMessage(res)}), nil
		case pluginabi.MethodHostAuthGet:
			res := map[string]any{"auth_index": "research-idx", "name": savedName, "json": json.RawMessage(savedJSON)}
			return marshal(t, pluginabi.Envelope{OK: true, Result: marshal(t, res)}), nil
		case pluginabi.MethodHostAuthSave:
			var req struct {
				Name string          `json:"name"`
				JSON json.RawMessage `json:"json"`
			}
			if err := json.Unmarshal(payload, &req); err != nil {
				return nil, err
			}
			saveCalls.Add(1)
			savedName = req.Name
			savedJSON = append([]byte(nil), req.JSON...)
			return marshal(t, pluginabi.Envelope{OK: true, Result: json.RawMessage(`{"name":"` + req.Name + `"}`)}), nil
		default:
			return marshal(t, pluginabi.Envelope{OK: true}), nil
		}
	}

	p := NewPlugin(hostCB)
	defer p.cancel()
	p.desktopFeedURL = ""
	p.authBase = subServer.URL
	p.apiBase = subServer.URL + "/step_plan/v1"
	p.stepCodeLoginPath = filepath.Join(t.TempDir(), "missing.json")

	// 1. 验证默认关闭：只填 research_api_key 但不开启 research_enabled 时，不会创建科研凭据卡片。
	yamlCfgKeyOnly := fmt.Sprintf("enabled: true\nresearch_api_key: res-key\nresearch_api_base: %s/v1\nstore:\n  name: ignored\n", resServer.URL)
	regOut, err := p.HandleMethod(pluginabi.MethodPluginReconfigure, marshal(t, map[string]any{"config_yaml": []byte(yamlCfgKeyOnly)}))
	if err != nil {
		t.Fatalf("reconfigure failed: %v", err)
	}
	regMeta := regOut.(map[string]any)["metadata"].(pluginapi.Metadata)
	if len(regMeta.ConfigFields) != 2 || regMeta.ConfigFields[0].Name != "research_enabled" || regMeta.ConfigFields[0].Type != pluginapi.ConfigFieldTypeBoolean || regMeta.ConfigFields[0].Default != false || regMeta.ConfigFields[1].Name != "research_api_key" {
		t.Fatalf("expected [research_enabled(bool,false), research_api_key(string)], got %+v", regMeta.ConfigFields)
	}
	if parseResearchConfig([]byte("research_api_key: ak-demo\n")).enabled() {
		t.Fatal("research_api_key without research_enabled must stay disabled by default")
	}
	if parseResearchConfig([]byte("research_enabled: true\n")).enabled() {
		t.Fatal("research_enabled without research_api_key must stay disabled")
	}
	defaultOn := parseResearchConfig([]byte(`{"research_enabled":true,"research_api_key":"ak-demo"}`))
	if !defaultOn.enabled() || defaultOn.APIBase != defaultResearchAPIBase || defaultOn.ModelSuffix != "-research" {
		t.Fatalf("expected built-in defaults when research_enabled=true and key is set, got %+v", defaultOn)
	}
	if err := p.ensureResearchCredentialSynced(); err != nil || saveCalls.Load() != 0 {
		t.Fatalf("must not create research card when research_enabled is false: calls=%d err=%v", saveCalls.Load(), err)
	}

	// 2. 开启 research_enabled 且填写 research_api_key，验证幂等落盘独立物理科研凭据卡片，且配置未变时不会二次写盘。
	yamlCfg := fmt.Sprintf("enabled: true\nresearch_enabled: true\nresearch_api_key: res-key\nresearch_api_base: %s/v1\nstore:\n  name: ignored\n", resServer.URL)
	if _, err := p.HandleMethod(pluginabi.MethodPluginReconfigure, marshal(t, map[string]any{"config_yaml": []byte(yamlCfg)})); err != nil {
		t.Fatalf("reconfigure failed: %v", err)
	}
	if err := p.ensureResearchCredentialSynced(); err != nil {
		t.Fatalf("ensureResearchCredentialSynced failed: %v", err)
	}
	if saveCalls.Load() != 1 || !strings.HasPrefix(savedName, ProviderID+"-") || !strings.HasSuffix(savedName, ".json") {
		t.Fatalf("expected 1 save call with step-*.json, got calls=%d name=%q", saveCalls.Load(), savedName)
	}
	// 模拟用户在客户端修改了备注与优先级，配置未变时不应触发写盘，修改到期时间后应无损保留用户备注与优先级。
	var edited map[string]any
	_ = json.Unmarshal(savedJSON, &edited)
	edited["note"] = "step科研"
	edited["priority"] = 3
	savedJSON = marshal(t, edited)
	if err := p.ensureResearchCredentialSynced(); err != nil || saveCalls.Load() != 1 {
		t.Fatalf("unchanged config must not overwrite user edits: calls=%d err=%v", saveCalls.Load(), err)
	}
	yamlCfgWithExp := yamlCfg + "research_expires_at: 2027-01-05 22:54\n"
	_, _ = p.HandleMethod(pluginabi.MethodPluginReconfigure, marshal(t, map[string]any{"config_yaml": []byte(yamlCfgWithExp)}))
	if err := p.ensureResearchCredentialSynced(); err != nil || saveCalls.Load() != 2 {
		t.Fatalf("expected updated config to save once more, calls=%d err=%v", saveCalls.Load(), err)
	}
	var afterSave map[string]any
	_ = json.Unmarshal(savedJSON, &afterSave)
	if afterSave["note"] != "step科研" || int(afterSave["priority"].(float64)) != 3 || afterSave["disabled"] != false {
		t.Fatalf("expected user note/priority preserved and enabled across reconfigure, got %+v", afterSave)
	}
	// 关闭 research_enabled 但保留 research_api_key：将已有卡片安全置为 disabled=true，保留备注与优先级，不删除文件。
	yamlCfgDisabled := yamlCfgKeyOnly + "research_enabled: false\n"
	_, _ = p.HandleMethod(pluginabi.MethodPluginReconfigure, marshal(t, map[string]any{"config_yaml": []byte(yamlCfgDisabled)}))
	if err := p.ensureResearchCredentialSynced(); err != nil || saveCalls.Load() != 3 {
		t.Fatalf("expected disabling switch to mark existing research card disabled, calls=%d err=%v", saveCalls.Load(), err)
	}
	var afterDisable map[string]any
	_ = json.Unmarshal(savedJSON, &afterDisable)
	if afterDisable["disabled"] != true || afterDisable["note"] != "step科研" || int(afterDisable["priority"].(float64)) != 3 {
		t.Fatalf("expected disabled=true with note/priority intact, got %+v", afterDisable)
	}
	// 重新开启开关应恢复 disabled=false。
	_, _ = p.HandleMethod(pluginabi.MethodPluginReconfigure, marshal(t, map[string]any{"config_yaml": []byte(yamlCfgWithExp)}))
	if err := p.ensureResearchCredentialSynced(); err != nil || saveCalls.Load() != 4 {
		t.Fatalf("expected re-enabling switch to re-activate research card, calls=%d err=%v", saveCalls.Load(), err)
	}
	var afterReenable map[string]any
	_ = json.Unmarshal(savedJSON, &afterReenable)
	if afterReenable["disabled"] != false || afterReenable["note"] != "step科研" {
		t.Fatalf("expected disabled=false after re-enabling, got %+v", afterReenable)
	}

	// 2. 验证官方主卡与独立科研卡完全物理隔离：官方主卡仅暴露 step-plan/step-5 与 2 条官方配额桶。
	subModels, err := p.modelsForAuth(marshal(t, pluginapi.AuthModelRequest{
		AuthProvider: ProviderID, Metadata: map[string]any{"api_key": "sub-key"},
	}))
	if err != nil || len(subModels.Models) != 1 || subModels.Models[0].ID != "step-plan/step-5" {
		t.Fatalf("expected official card to expose only step-plan/step-5, got %+v, err=%v", subModels.Models, err)
	}
	subQuota, err := p.quotaForAuth(marshal(t, pluginapi.QuotaFetchRequest{
		AuthID: "official-card", Provider: ProviderID, Metadata: map[string]any{"api_key": "sub-key"},
	}))
	if err != nil || len(subQuota.Groups) != 1 || len(subQuota.Groups[0].Buckets) != 2 {
		t.Fatalf("expected official card to have 2 buckets without research mixing, got %+v, err=%v", subQuota, err)
	}

	// 3. 验证自动落盘的独立科研物理凭据经 parseAuth 后独立暴露 step-plan/step-5-research 与 StepThesis 配额。
	parsedRes, err := parseAuth(marshal(t, pluginapi.AuthParseRequest{
		Provider: ProviderID, FileName: savedName, RawJSON: savedJSON,
	}))
	if err != nil || !parsedRes.Handled || len(parsedRes.Auths) != 0 || parsedRes.Auth.Label != "StepThesis" {
		t.Fatalf("expected single non-virtual physical research auth, got %+v, err=%v", parsedRes, err)
	}
	resModels, err := p.modelsForAuth(marshal(t, pluginapi.AuthModelRequest{
		AuthProvider: ProviderID, StorageJSON: savedJSON, Metadata: parsedRes.Auth.Metadata,
	}))
	if err != nil || len(resModels.Models) != 1 || resModels.Models[0].ID != "step-plan/step-5-research" {
		t.Fatalf("expected research card to expose only step-plan/step-5-research, got %+v, err=%v", resModels.Models, err)
	}

	subResp, err := p.execute(marshal(t, executionRequest{
		ExecutorRequest: pluginapi.ExecutorRequest{
			Model: "step-plan/step-5", AuthProvider: ProviderID,
			AuthMetadata: map[string]any{"api_key": "sub-key"},
			Payload:      []byte(`{"messages":[{"role":"user","content":"hi"}]}`),
		},
	}), false)
	if err != nil || !strings.Contains(string(subResp.(pluginapi.ExecutorResponse).Payload), `"service_tier":"campaign"`) {
		t.Fatalf("execute step-5 failed or missing campaign service_tier: err=%v payload=%s", err, subResp)
	}
	resResp, err := p.execute(marshal(t, executionRequest{
		ExecutorRequest: pluginapi.ExecutorRequest{
			Model: "step-plan/step-5-research", AuthProvider: ProviderID,
			StorageJSON: savedJSON, AuthMetadata: parsedRes.Auth.Metadata,
			Payload: []byte(`{"messages":[{"role":"user","content":"hi"}]}`),
		},
	}), false)
	if err != nil || !strings.Contains(string(resResp.(pluginapi.ExecutorResponse).Payload), `"service_tier":"research"`) {
		t.Fatalf("execute step-5-research failed or missing research service_tier: %v", err)
	}
	if hitSub.Load() != 1 || hitResearch.Load() != 1 {
		t.Fatalf("expected 1 sub hit and 1 research hit, got sub=%d research=%d", hitSub.Load(), hitResearch.Load())
	}

	resQuota, err := p.quotaForAuth(marshal(t, pluginapi.QuotaFetchRequest{
		AuthID: parsedRes.Auth.ID, Provider: ProviderID, StorageJSON: savedJSON, Metadata: parsedRes.Auth.Metadata,
	}))
	if err != nil || len(resQuota.Groups) != 1 || len(resQuota.Groups[0].Buckets) != 1 {
		t.Fatalf("expected 1 dedicated bucket on research card, got %+v, err=%v", resQuota, err)
	}
	rb := resQuota.Groups[0].Buckets[0]
	if !strings.HasPrefix(rb.Window, "科研专属额度（") || rb.RemainingFraction != 0.99 ||
		!strings.Contains(rb.Description, "已用 ¥1.99（244K tok · 8 次） · 剩余 ¥998.01 / ¥1000.00") {
		t.Fatalf("unexpected research bucket clamping or description: %+v", rb)
	}
}

func TestRemoteDesktopVersionSyncAndStepQueueProtocol(t *testing.T) {
	var (
		compCalls  atomic.Int32
		pollCalls  atomic.Int32
		seenQueue  string
		feedVer    = "1.2.0"
		capLimitOn atomic.Bool
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/stepcode-desktop/latest.json":
			fmt.Fprintf(w, `{"product":"stepcode-desktop","version":%q,"assets":[]}`, feedVer)
		case "/stepcode/v1/queue":
			if r.Header.Get(queueIDHeader) == "" || r.Header.Get(queueIDHeader) != seenQueue {
				t.Errorf("queue poll did not preserve queue id: got %q want %q", r.Header.Get(queueIDHeader), seenQueue)
			}
			n := pollCalls.Add(1)
			if n == 1 {
				fmt.Fprint(w, `{"state":"waiting","position":2,"retry_after_ms":15}`)
				return
			}
			fmt.Fprint(w, `{"state":"ready","retry_after_ms":15}`)
		case "/step_plan/v1/chat/completions":
			if r.Header.Get("X-Step-Client") != stepDesktopClientName || r.Header.Get("X-Step-Client-Version") != "1.2.0" {
				t.Errorf("expected synced remote desktop version 1.2.0, got client=%q ver=%q", r.Header.Get("X-Step-Client"), r.Header.Get("X-Step-Client-Version"))
			}
			if capLimitOn.Load() {
				w.Header().Set(limitScopeHeader, "upstream_capacity")
				w.Header().Set(retryAfterMsHeader, "2200")
				w.WriteHeader(http.StatusTooManyRequests)
				fmt.Fprint(w, `{"error":{"message":"Step is at capacity right now."}}`)
				return
			}
			c := compCalls.Add(1)
			qid := r.Header.Get(queueIDHeader)
			if qid == "" {
				t.Error("missing X-Stepcode-Queue-Id header")
			}
			if c == 1 {
				seenQueue = qid
				w.Header().Set(queueStateHeader, "waiting")
				w.Header().Set(retryAfterMsHeader, "15")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			if qid != seenQueue {
				t.Errorf("retry did not reuse queue id: got %q want %q", qid, seenQueue)
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"choices":[{"message":{"content":"queued-ok"}}],"usage":{"prompt_tokens":3,"completion_tokens":1}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	p := NewPlugin(nil)
	defer p.cancel()
	// 模拟无本地客户端的裸环境，从公开更新源拉取最新桌面版号。
	p.desktopVersion = defaultStepDesktopVersion
	p.desktopFeedURL = server.URL + "/stepcode-desktop/latest.json"
	p.apiBase = server.URL + "/step_plan/v1"
	p.customQueueEndpoint = server.URL + "/stepcode/v1/queue"

	if err := p.refreshDesktopVersionOnce(p.ctx); err != nil || p.getDesktopVersion() != "1.2.0" {
		t.Fatalf("expected remote desktop version 1.2.0, got %q, err=%v", p.getDesktopVersion(), err)
	}
	// 验证旧版本号不会覆盖已缓存的新版本。
	p.setDesktopVersionIfNewer("1.0.1")
	if p.getDesktopVersion() != "1.2.0" {
		t.Fatalf("desktop version regressed to %q", p.getDesktopVersion())
	}

	req := marshal(t, executionRequest{
		ExecutorRequest: pluginapi.ExecutorRequest{
			Model: "step-plan/step-5", AuthProvider: ProviderID,
			AuthMetadata: map[string]any{"api_key": "sub-key"},
			Payload:      []byte(`{"messages":[{"role":"user","content":"hi"}]}`),
		},
	})
	got, err := p.execute(req, false)
	if err != nil || compCalls.Load() != 2 || pollCalls.Load() != 2 || !strings.Contains(string(got.(pluginapi.ExecutorResponse).Payload), "queued-ok") {
		t.Fatalf("expected queue wait -> ready -> success, comp=%d poll=%d err=%v", compCalls.Load(), pollCalls.Load(), err)
	}

	// 验证 upstream_capacity 429 不会被误判为个人额度耗尽。
	capLimitOn.Store(true)
	_, capErr := p.execute(req, false)
	abiErr, ok := capErr.(*pluginabi.Error)
	if !ok || abiErr.Code != "rate_limited" || !abiErr.Retryable || abiErr.RetryAfterSeconds != 3 {
		t.Fatalf("expected retryable rate_limited with 3s retry_after, got %+v (%v)", abiErr, capErr)
	}
}

func TestCampaignMaximizeQueueAndStrictFallbackOnlyWhenExhaustedOrExpired(t *testing.T) {
	var (
		desktopCalls  atomic.Int32
		normalCalls   atomic.Int32
		grantMode     atomic.Int32 // 0: 充足未过期; 1: 积分耗尽; 2: 已跨过 server_time 过期
		desktopErrTyp atomic.Int32 // 0: 排队后成功; 1: upstream_capacity 429; 2: queue_full; 3: 普通 RPM 429; 4: 耗尽/过期 429
		queuePolls    atomic.Int32
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case creditGrantsPath:
			nowSrv := time.Now().Unix()
			switch grantMode.Load() {
			case 0:
				fmt.Fprintf(w, `{"status":1,"server_time":%d,"total":{"credit_total":"200000000","credit_residual":"150000000"},"grants":[{"status":2,"credit_total":"200000000","credit_residual":"150000000","expire_at":%d,"usable_now":true}]}`, nowSrv, nowSrv+3600)
			case 1:
				fmt.Fprintf(w, `{"status":1,"server_time":%d,"total":{"credit_total":"200000000","credit_residual":"0"},"grants":[{"status":3,"credit_total":"200000000","credit_residual":"0","expire_at":%d,"usable_now":false}]}`, nowSrv, nowSrv+3600)
			case 2:
				fmt.Fprintf(w, `{"status":1,"server_time":%d,"total":{"credit_total":"200000000","credit_residual":"90000000"},"grants":[{"status":2,"credit_total":"200000000","credit_residual":"90000000","expire_at":%d,"usable_now":false}]}`, nowSrv, nowSrv-5)
			}
		case "/stepcode/v1/queue":
			n := queuePolls.Add(1)
			if n == 1 {
				// 模拟轮询途中偶发一次 502 网关抖动，验证不会退队也不会切正常套餐。
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			fmt.Fprint(w, `{"state":"ready","retry_after_ms":10}`)
		case "/step_plan/v1/chat/completions":
			clientHdr := r.Header.Get("X-Step-Client")
			switch clientHdr {
			case stepDesktopClientName:
				c := desktopCalls.Add(1)
				switch desktopErrTyp.Load() {
				case 0:
					if c == 1 {
						w.Header().Set(queueStateHeader, "waiting")
						w.Header().Set(retryAfterMsHeader, "10")
						w.WriteHeader(http.StatusTooManyRequests)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprint(w, `{"choices":[{"message":{"content":"campaign-ok"}}]}`)
				case 1:
					w.Header().Set(limitScopeHeader, "upstream_capacity")
					w.WriteHeader(http.StatusTooManyRequests)
					fmt.Fprint(w, `{"error":{"message":"busy"}}`)
				case 2:
					w.Header().Set(queueStateHeader, "closed")
					w.Header().Set(queueReasonHeader, "queue_full")
					w.WriteHeader(http.StatusTooManyRequests)
				case 3:
					// 模拟未携带 limitScope 头的瞬时频率限制，但活动积分仍充足，绝不允许切去正常套餐。
					w.WriteHeader(http.StatusTooManyRequests)
					fmt.Fprint(w, `{"error":{"message":"rate limit per minute"}}`)
				case 4:
					w.Header().Set(limitScopeHeader, "user_quota")
					w.WriteHeader(http.StatusTooManyRequests)
					fmt.Fprint(w, `{"error":{"message":"campaign credit exhausted"}}`)
				}
			case clientName:
				normalCalls.Add(1)
				if r.Header.Get(queueIDHeader) != "" {
					t.Errorf("normal channel must not carry stepcode queue header, got %q", r.Header.Get(queueIDHeader))
				}
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"choices":[{"message":{"content":"normal-plan-ok"}}]}`)
			default:
				t.Errorf("unexpected X-Step-Client header %q", clientHdr)
				w.WriteHeader(http.StatusBadRequest)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	p := NewPlugin(nil)
	defer p.cancel()
	p.desktopFeedURL = ""
	p.authBase = server.URL
	p.apiBase = server.URL + "/step_plan/v1"
	p.customQueueEndpoint = server.URL + "/stepcode/v1/queue"

	req := marshal(t, executionRequest{
		ExecutorRequest: pluginapi.ExecutorRequest{
			Model: "step-plan/step-5", AuthProvider: ProviderID,
			AuthMetadata: map[string]any{"api_key": "sub-key"},
			Payload:      []byte(`{"messages":[{"role":"user","content":"hi"}]}`),
		},
	})

	// 1. 活动积分充足时遇到高峰排队（含轮询 502 瞬时抖动），全程走排队放行，绝不动用正常套餐通道。
	got, err := p.execute(req, false)
	if err != nil || normalCalls.Load() != 0 || !strings.Contains(string(got.(pluginapi.ExecutorResponse).Payload), "campaign-ok") {
		t.Fatalf("expected campaign queue success without normal fallback, normal=%d err=%v", normalCalls.Load(), err)
	}

	// 2. 活动积分仍充足时，无论遇到算力拥塞、队列满员还是瞬时 RPM 429，都严禁切往正常套餐通道消耗付费积分。
	for _, errCase := range []int32{1, 2, 3} {
		desktopErrTyp.Store(errCase)
		if _, err := p.execute(req, false); err == nil {
			t.Fatalf("expected error for case %d while staying on campaign channel", errCase)
		}
		if normalCalls.Load() != 0 {
			t.Fatalf("case %d must NOT switch to normal subscription channel while campaign credits remain! normalCalls=%d", errCase, normalCalls.Load())
		}
	}

	// 3. 临界最后一笔活动积分刚刚耗尽：桌面通道返回 429，经 ListMyCreditGrants 实时权威核验耗尽后，同轮无缝切回正常套餐通道成功，且后续请求直走正常套餐通道。
	grantMode.Store(1)
	desktopErrTyp.Store(4)
	desktopBefore := desktopCalls.Load()
	gotFallback, err := p.execute(req, false)
	if err != nil || normalCalls.Load() != 1 || !strings.Contains(string(gotFallback.(pluginapi.ExecutorResponse).Payload), "normal-plan-ok") || !strings.Contains(string(gotFallback.(pluginapi.ExecutorResponse).Payload), `"service_tier":"subscription"`) {
		t.Fatalf("expected seamless same-turn switch to normal channel with subscription tier when exhausted, normal=%d err=%v", normalCalls.Load(), err)
	}
	desktopAfterExhaust := desktopCalls.Load()
	if desktopAfterExhaust != desktopBefore+1 {
		t.Fatalf("expected 1 desktop attempt before fallback, got delta=%d", desktopAfterExhaust-desktopBefore)
	}
	// 紧接着下一次请求命中已耗尽缓存，零额外桌面探测直接走正常套餐通道。
	if _, err := p.execute(req, false); err != nil || normalCalls.Load() != 2 || desktopCalls.Load() != desktopAfterExhaust {
		t.Fatalf("expected cached direct normal channel call, desktop=%d normal=%d err=%v", desktopCalls.Load(), normalCalls.Load(), err)
	}

	// 4. 模拟活动包虽有剩余积分但刚跨过到期秒数（过期）：穿透缓存实时核验过期后直走正常套餐通道。
	grantMode.Store(2)
	p.campaignMu.Lock()
	p.campaignStates["sub-key"] = campaignGrantState{
		confirmed:          true,
		usable:             true,
		maxExpireLocalUnix: time.Now().Unix() - 1, // 刚刚跨过本地到期时刻
		checkedAt:          time.Now(),
	}
	p.campaignMu.Unlock()
	if _, err := p.execute(req, false); err != nil || normalCalls.Load() != 3 || desktopCalls.Load() != desktopAfterExhaust {
		t.Fatalf("expected expired campaign to switch cleanly to normal channel without desktop retry, desktop=%d normal=%d err=%v", desktopCalls.Load(), normalCalls.Load(), err)
	}

	// 5. 模拟用户随后领取了新一期未过期活动包，刷新额度后立即自动恢复优先走桌面活动通道。
	grantMode.Store(0)
	desktopErrTyp.Store(0)
	desktopCalls.Store(0)
	queuePolls.Store(0)
	p.campaignMu.Lock()
	delete(p.campaignStates, "sub-key")
	p.campaignMu.Unlock()
	gotRecovered, err := p.execute(req, false)
	if err != nil || normalCalls.Load() != 3 || !strings.Contains(string(gotRecovered.(pluginapi.ExecutorResponse).Payload), "campaign-ok") {
		t.Fatalf("expected automatic return to desktop campaign mode once new grant is active, normal=%d err=%v", normalCalls.Load(), err)
	}
}
