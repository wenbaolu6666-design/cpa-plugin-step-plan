package stepplan

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestSanitizeChatCompletionAnnotationMarkup(t *testing.T) {
	content := `before ::codex-annotation{"type":"comments","items":[{"text":"hello"},{"text":"world"}]} after`
	payload := []byte(fmt.Sprintf(`{"model":"step-5","choices":[{"message":{"role":"assistant","content":%q}}]}`, content))
	filtered := sanitizeChatCompletion(payload)
	var doc struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(filtered, &doc); err != nil {
		t.Fatal(err)
	}
	if got := doc.Choices[0].Message.Content; got != "before hello\nworld after" {
		t.Fatalf("content=%q", got)
	}
}

func TestSanitizeChatSSEChunkSplitAnnotation(t *testing.T) {
	filter := newAnnotationFilter()
	first := []byte(`data: {"choices":[{"delta":{"content":"before ::codex-anno"}}]}`)
	second := []byte(`data: {"choices":[{"delta":{"content":"tation{\"type\":\"comments\",\"items\":[{\"text\":\"hello\"}]} after"}}]}`)
	firstFiltered, _ := sanitizeChatSSEChunk(first, filter)
	secondFiltered, _ := sanitizeChatSSEChunk(second, filter)
	joined := string(firstFiltered) + "\n" + string(secondFiltered)
	if strings.Contains(joined, "codex-annotation") || !strings.Contains(joined, "hello") {
		t.Fatalf("filtered stream=%s", joined)
	}
}

func TestStreamEventsSanitizesAnnotationMarkup(t *testing.T) {
	stream := "data: {\"choices\":[{\"delta\":{\"content\":\"before ::codex-anno\"}}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{\"content\":\"tation{\\\"type\\\":\\\"comments\\\",\\\"items\\\":[{\\\"text\\\":\\\"hello\\\"}]} after\"}}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: [DONE]\n\n"
	var emitted strings.Builder
	if err := streamEvents(strings.NewReader(stream), "research", "step-5", func(chunk []byte) error {
		emitted.Write(chunk)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	got := emitted.String()
	if strings.Contains(got, "codex-annotation") || !strings.Contains(got, "hello") {
		t.Fatalf("stream=%s", got)
	}
}

func TestAnnotationFilterDropsIncompleteMarkup(t *testing.T) {
	filter := newAnnotationFilter()
	if got := filter.feed(`before ::codex-annotation{"type":"comments","items":[`); got != "before " {
		t.Fatalf("feed=%q", got)
	}
	if got := filter.flush(); got != "" {
		t.Fatalf("flush=%q", got)
	}
}

func TestSanitizeObservedAnnotationMarkup(t *testing.T) {
	content := `::codex-annotation{"type":"comments","items":[{"text":"选中的是当前工作区尚未提交的 provider_health.rs 差异：首页健康检测的模型列表由只读内核模型，改为再通过管理 API 读取 config/api-keys 和 credentials/models，合并 API Key 与凭据暴露的模型，并给补充查询加 8 秒超时。你说的昨天已合并改动是 c828533a（防止健康探测卡死：异步持久化用量 + 可取消探测组），它已在 upstream/main 和 fork main；不是当前这段未提交差异。"}]}`
	payload := []byte(fmt.Sprintf(`{"model":"step-5","choices":[{"message":{"role":"assistant","content":%q}}]}`, content))
	filtered := sanitizeChatCompletion(payload)
	if strings.Contains(string(filtered), "codex-annotation") || !strings.Contains(string(filtered), "provider_health.rs") {
		t.Fatalf("filtered=%s", filtered)
	}
}
