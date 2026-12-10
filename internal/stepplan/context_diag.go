package stepplan

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// contextDiagFile 是仅在检测到上下文异常时追加的诊断文件，用于区分客户端未发送任务与协议转换丢弃任务。
const contextDiagFile = "step-plan-context-diag.log"

// diagnoseContextLoss 在请求体里没有任何用户任务时记录一行诊断，正常请求零开销、零落盘。
func (p *Plugin) diagnoseContextLoss(original []byte, payload []byte, useResponses bool, sessionID string, checkpointID string, headers http.Header, metadata map[string]any, query url.Values) {
	payloadUsers := countPayloadUserTurns(payload, useResponses)
	assistantTurns := countAssistantTurns(payload, useResponses)
	p.checkpointMu.Lock()
	_, hasCheckpoint := p.checkpoints[checkpointID]
	checkpointCount := len(p.checkpoints)
	p.checkpointMu.Unlock()
	if payloadUsers > 0 && assistantTurns > 0 {
		return
	}
	originalItems, originalUsers := countOriginalInput(original)
	headerKeys := make([]string, 0, len(headers))
	for key := range headers {
		headerKeys = append(headerKeys, key)
	}
	sort.Strings(headerKeys)
	metaKeys := make([]string, 0, len(metadata))
	for key := range metadata {
		metaKeys = append(metaKeys, key)
	}
	sort.Strings(metaKeys)
	queryKeys := make([]string, 0, len(query))
	for key := range query {
		queryKeys = append(queryKeys, key)
	}
	sort.Strings(queryKeys)
	line := fmt.Sprintf("%s session=%q checkpoint_key=%q responses=%t payload_user_turns=%d assistant_turns=%d original_items=%d original_user_items=%d has_checkpoint=%t checkpoints=%d payload_bytes=%d original_bytes=%d headers=%v meta=%v query=%v\n",
		time.Now().Format(time.RFC3339Nano), sessionID, checkpointID, useResponses, payloadUsers, assistantTurns, originalItems, originalUsers, hasCheckpoint, checkpointCount, len(payload), len(original), headerKeys, metaKeys, queryKeys)
	path := filepath.Join(os.TempDir(), contextDiagFile)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.WriteString(line)
}

func countPayloadUserTurns(payload []byte, useResponses bool) int {
	var body map[string]json.RawMessage
	if json.Unmarshal(payload, &body) != nil || body == nil {
		return 0
	}
	if useResponses {
		count := 0
		for _, item := range decodeInputItems(body["input"]) {
			role, _ := item["role"].(string)
			if strings.EqualFold(role, "user") && extractItemTextOnly(item) != "" {
				count++
			}
		}
		return count
	}
	var messages []map[string]json.RawMessage
	if json.Unmarshal(body["messages"], &messages) != nil {
		return 0
	}
	count := 0
	for _, message := range messages {
		if strings.EqualFold(rawString(message["role"]), "user") {
			count++
		}
	}
	return count
}

func countOriginalInput(original []byte) (int, int) {
	if len(original) == 0 {
		return 0, 0
	}
	var probe map[string]json.RawMessage
	if json.Unmarshal(original, &probe) != nil || probe == nil {
		return 0, 0
	}
	items := decodeInputItems(probe["input"])
	users := 0
	for _, item := range items {
		role, _ := item["role"].(string)
		if strings.EqualFold(role, "user") {
			users++
		}
	}
	return len(items), users
}

func extractItemTextOnly(item map[string]any) string {
	_, text := extractInputItemText(item)
	return text
}
