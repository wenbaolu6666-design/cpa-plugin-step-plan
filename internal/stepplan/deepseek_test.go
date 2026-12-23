package stepplan

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wenbaolu6666-design/cpa-plugin-step-plan/internal/pluginabi"
	"github.com/wenbaolu6666-design/cpa-plugin-step-plan/internal/pluginapi"
)

func TestDeepSeekV41FlashAdaptation(t *testing.T) {
	var (
		hasDSInCatalog atomic.Bool
		chatHits       atomic.Int32
		respHits       atomic.Int32
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/step_plan/v1/models":
			if hasDSInCatalog.Load() {
				fmt.Fprint(w, `{"data":[{"id":"step-5","supported_protocols":["chat","responses"]},{"id":"deepseek-v4.1-flash","supported_protocols":["chat","messages","responses"]}]}`)
				return
			}
			fmt.Fprint(w, `{"data":[{"id":"step-5","supported_protocols":["chat","responses"]}]}`)
		case creditGrantsPath:
			now := time.Now().Unix()
			fmt.Fprintf(w, `{"status":1,"server_time":%d,"total":{"credit_total":"200","credit_residual":"200"},"grants":[{"status":2,"credit_total":"200","credit_residual":"200","expire_at":%d,"usable_now":true}]}`, now, now+3600)
		case "/step_plan/v1/chat/completions":
			chatHits.Add(1)
			if r.Header.Get("X-Step-Client") != clientName {
				t.Errorf("DeepSeek chat must bypass desktop campaign header, got X-Step-Client=%q", r.Header.Get("X-Step-Client"))
			}
			if r.Header.Get(queueIDHeader) != "" {
				t.Errorf("DeepSeek chat must not attach desktop queue header, got %q", r.Header.Get(queueIDHeader))
			}
			var body struct {
				Model           string `json:"model"`
				ReasoningEffort string `json:"reasoning_effort"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode chat body: %v", err)
			}
			if body.Model != "deepseek-v4.1-flash" || body.ReasoningEffort != "none" {
				t.Errorf("unexpected chat body: %+v", body)
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"id":"chat-ds","model":"deepseek-v4.1-flash","choices":[{"message":{"content":"ds-chat-ok"}}]}`)
		case "/step_plan/v1/responses":
			respHits.Add(1)
			if r.Header.Get("X-Step-Client") != clientName {
				t.Errorf("DeepSeek responses must carry standard client header, got %q", r.Header.Get("X-Step-Client"))
			}
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode responses body: %v", err)
			}
			if body["model"] != "deepseek-v4.1-flash" {
				t.Errorf("unexpected responses model: %v", body["model"])
			}
			for _, forbidden := range []string{"stop", "response_format", "reasoning_format"} {
				if _, exists := body[forbidden]; exists {
					t.Errorf("responses body must strip legacy param %q for DeepSeek V4.1 Flash", forbidden)
				}
			}
			if body["prompt_cache_key"] != "cache-1" {
				t.Errorf("responses body must preserve prompt_cache_key, got %v", body["prompt_cache_key"])
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"id":"resp-ds","object":"response","model":"deepseek-v4.1-flash","output":[]}`)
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
	p.stepCodeLoginPath = filepath.Join(t.TempDir(), "missing.json")

	// 1. 上游尚未开放 DeepSeek V4.1 Flash 时，绝不伪造硬编码模型。
	modelsBefore, err := p.modelsForAuth(marshal(t, pluginapi.AuthModelRequest{
		AuthProvider: ProviderID, Metadata: map[string]any{"api_key": "sub-key"},
	}))
	if err != nil || len(modelsBefore.Models) != 1 || modelsBefore.Models[0].ID != "step-plan/step-5" {
		t.Fatalf("must not fabricate deepseek model when absent upstream: %+v err=%v", modelsBefore.Models, err)
	}

	// 2. 上游开放后自动发现并补齐 1M / 384K / 多模态 / none,low,high,max 思考档位与 deepseek 归属。
	hasDSInCatalog.Store(true)
	modelsAfter, err := p.modelsForAuth(marshal(t, pluginapi.AuthModelRequest{
		AuthProvider: ProviderID, Metadata: map[string]any{"api_key": "sub-key"},
	}))
	if err != nil || len(modelsAfter.Models) != 2 {
		t.Fatalf("expected 2 models after upstream enables DeepSeek, got %+v err=%v", modelsAfter.Models, err)
	}
	ds := modelsAfter.Models[1]
	if ds.ID != "step-plan/deepseek-v4.1-flash" || ds.OwnedBy != "deepseek" ||
		ds.ContextLength != 1_000_000 || ds.MaxCompletionTokens != 384_000 ||
		!slices.Contains(ds.SupportedInputModalities, "IMAGE") ||
		!slices.Contains(ds.SupportedInputModalities, "VIDEO") ||
		ds.Thinking == nil || !ds.Thinking.ZeroAllowed ||
		!slices.Equal(ds.Thinking.Levels, []string{"none", "low", "high", "max"}) {
		t.Fatalf("unexpected DeepSeek model metadata: %+v", ds)
	}

	// 3. 即使账号有可用活动赠送包，Chat 调用 DeepSeek 仍绕过桌面活动渠道并标注 subscription。
	chatResp, err := p.execute(marshal(t, executionRequest{
		ExecutorRequest: pluginapi.ExecutorRequest{
			Model: "step-plan/deepseek-v4.1-flash", Format: "chat-completions", AuthProvider: ProviderID,
			AuthMetadata: map[string]any{"api_key": "sub-key"},
			Payload:      []byte(`{"messages":[{"role":"user","content":"hi"}],"reasoning_effort":"none"}`),
		},
	}), false)
	if err != nil || !strings.Contains(string(chatResp.(pluginapi.ExecutorResponse).Payload), `"service_tier":"subscription"`) {
		t.Fatalf("DeepSeek chat failed or wrong service_tier: resp=%+v err=%v", chatResp, err)
	}

	// 4. Responses 调用 DeepSeek 直通 /step_plan/v1/responses 并剥离会触发 400 的旧 Chat 参数。
	respOut, err := p.execute(marshal(t, executionRequest{
		ExecutorRequest: pluginapi.ExecutorRequest{
			Model: "step-plan/deepseek-v4.1-flash", Format: "openai-response", AuthProvider: ProviderID,
			AuthMetadata: map[string]any{"api_key": "sub-key"},
			Payload:      []byte(`{"input":"hi","prompt_cache_key":"cache-1","stop":["END"],"response_format":{"type":"json_object"},"reasoning_format":"deepseek-style"}`),
		},
	}), false)
	if err != nil || !strings.Contains(string(respOut.(pluginapi.ExecutorResponse).Payload), `"service_tier":"subscription"`) {
		t.Fatalf("DeepSeek responses failed or wrong service_tier: resp=%+v err=%v", respOut, err)
	}
	if chatHits.Load() != 1 || respHits.Load() != 1 {
		t.Fatalf("expected chat=1 responses=1 hits, got chat=%d responses=%d", chatHits.Load(), respHits.Load())
	}

	// 5. 额度桶标签正确识别 DeepSeek 10% 子池，避开“月度”触发词以隐藏混计全账号的三张窗口统计小卡片。
	if got := bucketWindowLabel("deepseek"); got != "DeepSeek 专项配额" {
		t.Fatalf("unexpected deepseek bucket label: %q", got)
	}
	if got := bucketWindowLabel("third_party_deepseek_monthly"); got != "DeepSeek 专项配额" {
		t.Fatalf("unexpected deepseek monthly bucket label: %q", got)
	}
	if got := bucketWindowLabel("topup"); got != "加油包" {
		t.Fatalf("unexpected topup bucket label: %q", got)
	}

	// 6. 验证 QueryStepPlanRateLimit 解析出的 DeepSeek 月度额度子池（与官方控制台返回同构）。
	dsBuckets := parseModelPoolRateLimitBuckets(&stepPlanRateLimitSnapshot{
		Status: 1,
		ModelPoolRateLimits: []modelPoolRateLimit{
			{
				PoolKey:   "deepseek",
				Models:    []string{"deepseek-v4.1-flash"},
				Limit:     json.Number("160000000"),
				Used:      json.Number("0"),
				Remaining: json.Number("160000000"),
				ResetTime: json.Number("1800258600"),
				Window:    "month",
			},
		},
	})
	if len(dsBuckets) != 1 || dsBuckets[0].Window != "DeepSeek 专项配额" || dsBuckets[0].RemainingFraction != 1 ||
		!strings.Contains(dsBuckets[0].Description, "已用 0 · 剩余 1.6亿 / 1.6亿 积分") ||
		!strings.Contains(dsBuckets[0].Description, "重置 2027-01-18 15:50") ||
		!strings.Contains(dsBuckets[0].Description, "高峰 2x / 低谷 1x") {
		t.Fatalf("unexpected DeepSeek pool bucket: %+v", dsBuckets)
	}

	// 7. 仅声明 responses 协议的模型也可被发现。
	if !supportsCatalogProtocol(catalogModel{Protocols: []string{"responses"}}) {
		t.Fatal("expected responses-only model to be discovered")
	}
	// 防止未使用的导入检查（pluginabi）。
	_ = pluginabi.MethodPluginRegister
}
