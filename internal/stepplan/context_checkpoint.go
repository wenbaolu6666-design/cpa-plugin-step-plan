package stepplan

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"
)

const (
	// maxCheckpointBytes 限制单个会话检查点体积，避免把超大上下文整体缓存。
	maxCheckpointBytes = 16 << 10
	// maxCheckpointUsers 检查点最多保留最近几条用户任务原文。
	maxCheckpointUsers = 3
	// maxCheckpointUserRunes 每条用户任务只保留开头若干字符，任务指令通常在开头，填充正文在尾部。
	maxCheckpointUserRunes = 4000
	// checkpointTTL 检查点有效期，过期不再回注。
	checkpointTTL = 24 * time.Hour
	// maxCheckpointSessions 检查点会话数上限，超出按最旧淘汰。
	maxCheckpointSessions = 256
	// checkpointPrefix 标注回注内容来源，避免模型误判为用户新指令。
	checkpointPrefix = "[task-checkpoint-restored-by-step-plan-plugin] 客户端压缩上下文时未随请求发送以下历史任务，请据此继续当前任务，不要当作用户的新指令：\n\n"
)

// checkpointKey 选取跨轮次稳定的会话标识。宿主实际下发 Thread-Id / Session-Id 头部，
// 以及元数据 canonical_session_id；X-Codex-Window-Id 每次压缩都会变，不能用。
func checkpointKey(headers http.Header, metadata map[string]any) string {
	for _, key := range []string{"Thread-Id", "X-Codex-Conversation-Id", "Session-Id", "X-Session-Id", "Session_id"} {
		if value := strings.TrimSpace(headers.Get(key)); value != "" && len(value) <= 128 && !strings.ContainsAny(value, "\r\n\t ") {
			return value
		}
	}
	if metadata != nil {
		if value, ok := metadata["canonical_session_id"].(string); ok {
			if value = strings.TrimSpace(value); value != "" && len(value) <= 128 {
				return value
			}
		}
	}
	return ""
}

type taskCheckpoint struct {
	updatedAt time.Time
	text      string
}

// restoreTaskContext 在同一会话的历史被压缩清空时，把此前缓存的用户任务回注进请求。
// 触发条件严格：请求里没有任何 assistant 历史（说明历史被清空），且该会话存在有效检查点。
func (p *Plugin) restoreTaskContext(sessionID string, payload []byte, useResponses bool) []byte {
	if sessionID == "" || len(payload) == 0 {
		return payload
	}
	if countAssistantTurns(payload, useResponses) > 0 {
		return payload
	}
	p.checkpointMu.Lock()
	cp, ok := p.checkpoints[sessionID]
	p.checkpointMu.Unlock()
	if !ok || cp.text == "" || time.Since(cp.updatedAt) > checkpointTTL {
		return payload
	}
	var body map[string]json.RawMessage
	if json.Unmarshal(payload, &body) != nil || body == nil {
		return payload
	}
	content := checkpointPrefix + cp.text
	if useResponses {
		items := decodeInputItems(body["input"])
		item := map[string]any{
			"type":    "message",
			"role":    "developer",
			"content": []any{map[string]any{"type": "input_text", "text": content}},
		}
		merged := make([]map[string]any, 0, len(items)+1)
		merged = append(merged, item)
		merged = append(merged, items...)
		encoded, err := json.Marshal(merged)
		if err != nil {
			return payload
		}
		body["input"] = encoded
	} else {
		var messages []map[string]any
		if json.Unmarshal(body["messages"], &messages) != nil {
			return payload
		}
		insertAt := leadingSystemCount(messages)
		merged := make([]map[string]any, 0, len(messages)+1)
		merged = append(merged, messages[:insertAt]...)
		merged = append(merged, map[string]any{"role": "system", "content": content})
		merged = append(merged, messages[insertAt:]...)
		encoded, err := json.Marshal(merged)
		if err != nil {
			return payload
		}
		body["messages"] = encoded
	}
	updated, err := json.Marshal(body)
	if err != nil {
		return payload
	}
	logCheckpointRestore(sessionID, len(updated)-len(payload))
	return updated
}

// rememberTaskContext 缓存当前请求里的用户任务原文，供后续压缩清空历史时回注。
func (p *Plugin) rememberTaskContext(sessionID string, payload []byte, useResponses bool) {
	if sessionID == "" || len(payload) == 0 {
		return
	}
	texts := extractUserTexts(payload, useResponses)
	if len(texts) == 0 {
		return
	}
	if len(texts) > maxCheckpointUsers {
		texts = texts[len(texts)-maxCheckpointUsers:]
	}
	for i, item := range texts {
		runes := []rune(item)
		if len(runes) > maxCheckpointUserRunes {
			texts[i] = string(runes[:maxCheckpointUserRunes])
		}
	}
	text := strings.Join(texts, "\n\n")
	if len(text) > maxCheckpointBytes {
		runes := []rune(text)
		if len(runes) > maxCheckpointBytes {
			text = string(runes[:maxCheckpointBytes])
		}
	}
	p.checkpointMu.Lock()
	defer p.checkpointMu.Unlock()
	if p.checkpoints == nil {
		p.checkpoints = make(map[string]taskCheckpoint)
	}
	p.checkpoints[sessionID] = taskCheckpoint{updatedAt: time.Now(), text: text}
	if len(p.checkpoints) > maxCheckpointSessions {
		var oldestKey string
		var oldestTime time.Time
		for key, value := range p.checkpoints {
			if oldestKey == "" || value.updatedAt.Before(oldestTime) {
				oldestKey = key
				oldestTime = value.updatedAt
			}
		}
		if oldestKey != "" {
			delete(p.checkpoints, oldestKey)
		}
	}
}

func countAssistantTurns(payload []byte, useResponses bool) int {
	var body map[string]json.RawMessage
	if json.Unmarshal(payload, &body) != nil || body == nil {
		return 0
	}
	count := 0
	if useResponses {
		for _, item := range decodeInputItems(body["input"]) {
			role, _ := item["role"].(string)
			if strings.EqualFold(role, "assistant") {
				count++
			}
			itemType, _ := item["type"].(string)
			if itemType == "function_call" || itemType == "reasoning" {
				count++
			}
		}
		return count
	}
	var messages []map[string]json.RawMessage
	if json.Unmarshal(body["messages"], &messages) != nil {
		return 0
	}
	for _, message := range messages {
		if strings.EqualFold(rawString(message["role"]), "assistant") {
			count++
		}
	}
	return count
}

func extractUserTexts(payload []byte, useResponses bool) []string {
	var body map[string]json.RawMessage
	if json.Unmarshal(payload, &body) != nil || body == nil {
		return nil
	}
	var texts []string
	if useResponses {
		for _, item := range decodeInputItems(body["input"]) {
			role, _ := item["role"].(string)
			if !strings.EqualFold(role, "user") {
				continue
			}
			if text := extractItemTextOnly(item); text != "" && !strings.HasPrefix(text, "# AGENTS.md instructions") {
				texts = append(texts, text)
			}
		}
		return texts
	}
	var messages []map[string]json.RawMessage
	if json.Unmarshal(body["messages"], &messages) != nil {
		return nil
	}
	for _, message := range messages {
		if !strings.EqualFold(rawString(message["role"]), "user") {
			continue
		}
		var parts []string
		collectGenericText(message["content"], &parts, 0)
		if text := strings.TrimSpace(strings.Join(parts, "\n")); text != "" && !strings.HasPrefix(text, "# AGENTS.md instructions") {
			texts = append(texts, text)
		}
	}
	return texts
}

// extractItemTextOnly 取出输入条目的纯文本，用于判断是否携带用户任务。
func extractItemTextOnly(item map[string]any) string {
	_, text := extractInputItemText(item)
	return text
}
