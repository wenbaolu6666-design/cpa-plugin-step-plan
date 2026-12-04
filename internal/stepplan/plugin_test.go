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
		if r.URL.Path != "/step_plan/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer example-issued-key" || r.Header.Get("X-Step-Client") != clientName {
			t.Error("incorrect model endpoint or authentication")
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
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"OK\"}}]}\r\n\r\n")
			fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":10}}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"usage":{"prompt_tokens":7}}`)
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
	if err != nil || !strings.Contains(string(got.(pluginapi.ExecutorResponse).Payload), `"prompt_tokens":7`) {
		t.Fatalf("normal completion failed: %v", err)
	}
	if _, err := p.execute(request, true); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{pluginabi.MethodHostStreamEmit + `:data: {"choices":[`, `"prompt_tokens":10`, pluginabi.MethodHostStreamClose + ":"} {
		select {
		case got := <-callbacks:
			if !strings.Contains(got, want) || strings.Contains(got, "[DONE]") {
				t.Fatalf("unexpected stream callback for %q", want)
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
			fmt.Fprint(w, `{"status":1,"desc":"ok","total":{"credit_total":"200000000","credit_used":"0","credit_residual":"200000000"},"grants":[
				{"series_code":"2026-1208","name":"200M","status":2,"credit_total":"200000000","credit_residual":"200000000","expire_at":"1796572799"},
				{"series_code":"2026-old","name":"old","status":4,"credit_total":"100","credit_residual":"0","expire_at":"1999999999"}
			]}`)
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
	if rows[0].Window != "活动额度（7天）" || rows[0].RemainingFraction != 1 || rows[0].ResetTime == "" || !strings.Contains(rows[0].Description, "到期 2026-12-06") {
		t.Fatalf("incorrect campaign bucket: %+v", rows[0])
	}
	if rows[1].Window != "月度订阅额度" || rows[1].RemainingFraction != .75 || rows[1].ResetTime == "" || !strings.Contains(rows[1].Description, "到期 2026-12-26") {
		t.Fatalf("incorrect subscription bucket: %+v", rows[1])
	}
	if rows[2].Window != "加油包" || rows[2].RemainingFraction != 0 {
		t.Fatalf("incorrect topup bucket: %+v", rows[2])
	}
	if refreshCalls.Load() != 1 || len(quota.Summary) != 3 {
		t.Fatalf("expected 3 summary metrics after token refresh, got refresh=%d summary=%+v", refreshCalls.Load(), quota.Summary)
	}
	if quota.Summary[0].Label != "开放平台现金余额" || quota.Summary[0].Value != 99.87 || quota.Summary[0].Currency != "CNY" {
		t.Fatalf("unexpected balance metric: %+v", quota.Summary[0])
	}
	if quota.Summary[1].Label != "累计消费" || quota.Summary[1].Value != 3.13 || quota.Summary[1].Currency != "CNY" {
		t.Fatalf("unexpected cost metric: %+v", quota.Summary[1])
	}
	if quota.Summary[2].Label != "Plus 有效期至 2026-12-26 19:53" || quota.Summary[2].Value != 100 {
		t.Fatalf("unexpected expiry metric: %+v", quota.Summary[2])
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
				fmt.Fprint(w, `{"status":1,"total":{"credit_total":"50000000","credit_residual":"25000000"},"grants":[
					{"status":2,"credit_total":"50000000","credit_residual":"25000000","expire_at":"1796572799"}
				]}`)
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
