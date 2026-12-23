package stepplan

import (
	"encoding/json"
	"sort"
	"strings"
)

const (
	// maxRestoredItems 限制单次请求最多补回的缺失上下文条目数，避免异常请求把上下文撑爆。
	maxRestoredItems = 8
	// maxRestoredItemBytes 限制单条补回内容的体积上限。
	maxRestoredItemBytes = 64 << 10
	// restoredContextPrefix 标注补回内容的来源，避免模型误判为用户新指令。
	restoredContextPrefix = "[context-restored-by-step-plan-plugin] 以下是客户端原始请求中携带、但在协议转换阶段缺失的上下文，请据此继续当前任务：\n\n"
	// presenceProbeChars 用于判定某段文本是否已存在于转换后的请求体中。
	presenceProbeChars = 200
	// maxStreamRetries 限制流式请求在尚未输出任何事件时的自动重试次数。
	maxStreamRetries = 2
)

// skippedInputItemTypes 列出协议转换阶段本就无法映射到 Chat Completions 的条目类型，补回时一律跳过。
var skippedInputItemTypes = map[string]bool{
	"additional_tools":        true,
	"function_call":           true,
	"function_call_output":    true,
	"custom_tool_call":        true,
	"custom_tool_call_output": true,
	"tool_search_call":        true,
	"tool_search_output":      true,
	"local_shell_call":        true,
	"local_shell_call_output": true,
	"reasoning":               true,
	"web_search_call":         true,
	"image_generation_call":   true,
}

// nonTextKeys 列出通用文本遍历时需要跳过的非内容字段。
var nonTextKeys = map[string]bool{
	"id":                true,
	"type":              true,
	"role":              true,
	"status":            true,
	"call_id":           true,
	"name":              true,
	"index":             true,
	"sequence_number":   true,
	"turn_id":           true,
	"create_time":       true,
	"phase":             true,
	"author":            true,
	"recipient":         true,
	"namespace":         true,
	"action":            true,
	"encrypted_content": true,
	"signature":         true,
	"internal_chat_message_metadata_passthrough": true,
}

// applyRequestGuards 对转换后的请求体执行工具 schema 清洗、损坏工具调用剔除与原始上下文补回。
func applyRequestGuards(payload []byte, original []byte, sourceFormat string) []byte {
	var body map[string]json.RawMessage
	if err := json.Unmarshal(payload, &body); err != nil || body == nil {
		return payload
	}
	changed := sanitizeToolSchemas(body)
	if sanitizeEmptyToolCalls(body) {
		changed = true
	}
	if preserveOriginalContext(original, sourceFormat, body) > 0 {
		changed = true
	}
	if !changed {
		return payload
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		return payload
	}
	return encoded
}

// sanitizeEmptyToolCalls 剔除会话历史中因上游异常断流或错译遗留的空名 tool_call（及其配对的 tool 结果），
// 防止 Step Plan 后端以 HTTP 400 (tool_calls.function.name is required) 永久锁死该会话。
func sanitizeEmptyToolCalls(body map[string]json.RawMessage) bool {
	raw, ok := body["messages"]
	if !ok || len(raw) == 0 {
		return false
	}
	var messages []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &messages); err != nil || len(messages) == 0 {
		return false
	}
	droppedIDs := make(map[string]bool)
	changed := false
	cleaned := make([]map[string]json.RawMessage, 0, len(messages))
	for _, msg := range messages {
		var role string
		_ = json.Unmarshal(msg["role"], &role)
		role = strings.ToLower(strings.TrimSpace(role))
		if role == "assistant" && len(msg["tool_calls"]) > 0 {
			var calls []map[string]json.RawMessage
			if json.Unmarshal(msg["tool_calls"], &calls) == nil {
				kept := make([]map[string]json.RawMessage, 0, len(calls))
				msgChanged := false
				for _, tc := range calls {
					var id, kind string
					_ = json.Unmarshal(tc["id"], &id)
					_ = json.Unmarshal(tc["type"], &kind)
					id = strings.TrimSpace(id)
					// Custom tools have no function member. Do not discard
					// their raw input or a result for a later reuse of an ID.
					if kind != "" && kind != "function" {
						delete(droppedIDs, id)
						kept = append(kept, tc)
						continue
					}
					var fn struct {
						Name string `json:"name"`
					}
					if err := json.Unmarshal(tc["function"], &fn); err != nil || strings.TrimSpace(fn.Name) == "" {
						if id != "" {
							droppedIDs[id] = true
						}
						msgChanged = true
						continue
					}
					delete(droppedIDs, id)
					kept = append(kept, tc)
				}
				if msgChanged {
					changed = true
					if len(kept) == 0 {
						delete(msg, "tool_calls")
						if !hasVisibleMessageContent(msg["content"]) &&
							!hasVisibleMessageContent(msg["reasoning_content"]) &&
							!hasVisibleMessageContent(msg["reasoning"]) &&
							!hasVisibleMessageContent(msg["refusal"]) &&
							!hasVisibleMessageContent(msg["audio"]) &&
							!hasVisibleMessageContent(msg["function_call"]) {
							continue
						}
					} else if encoded, err := json.Marshal(kept); err == nil {
						msg["tool_calls"] = encoded
					}
				}
			}
		} else if role == "tool" && len(droppedIDs) > 0 {
			var callID string
			_ = json.Unmarshal(msg["tool_call_id"], &callID)
			if droppedIDs[strings.TrimSpace(callID)] {
				delete(droppedIDs, strings.TrimSpace(callID))
				changed = true
				continue
			}
		}
		cleaned = append(cleaned, msg)
	}
	if !changed {
		return false
	}
	encoded, err := json.Marshal(cleaned)
	if err != nil {
		return false
	}
	body["messages"] = encoded
	return true
}

func hasVisibleMessageContent(raw json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" || trimmed == `""` || trimmed == "[]" {
		return false
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return strings.TrimSpace(text) != ""
	}
	return true
}

// sanitizeToolSchemas 清洗 function 工具的顶层 JSON Schema。
// 上游要求顶层必须是纯 object，且不得出现 oneOf/anyOf/allOf/enum/const/not。
func sanitizeToolSchemas(body map[string]json.RawMessage) bool {
	raw, ok := body["tools"]
	if !ok || len(raw) == 0 {
		return false
	}
	var tools []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &tools); err != nil {
		return false
	}
	changed := false
	for _, tool := range tools {
		fnRaw, ok := tool["function"]
		if !ok || len(fnRaw) == 0 {
			continue
		}
		var fn map[string]json.RawMessage
		if err := json.Unmarshal(fnRaw, &fn); err != nil {
			continue
		}
		paramsRaw, ok := fn["parameters"]
		if !ok || len(paramsRaw) == 0 {
			continue
		}
		var schema map[string]any
		if err := json.Unmarshal(paramsRaw, &schema); err != nil {
			continue
		}
		if !needsTopLevelSchemaFix(schema) {
			continue
		}
		flattened, err := json.Marshal(flattenTopLevelSchema(schema))
		if err != nil {
			continue
		}
		fn["parameters"] = flattened
		encodedFn, err := json.Marshal(fn)
		if err != nil {
			continue
		}
		tool["function"] = encodedFn
		changed = true
	}
	if !changed {
		return false
	}
	encoded, err := json.Marshal(tools)
	if err != nil {
		return false
	}
	body["tools"] = encoded
	return true
}

func needsTopLevelSchemaFix(schema map[string]any) bool {
	if schemaType, ok := schema["type"].(string); !ok || schemaType != "object" {
		return true
	}
	for _, key := range []string{"oneOf", "anyOf", "allOf", "enum", "const", "not"} {
		if _, ok := schema[key]; ok {
			return true
		}
	}
	return false
}

func flattenTopLevelSchema(schema map[string]any) map[string]any {
	out := make(map[string]any, len(schema)+3)
	for key, value := range schema {
		switch key {
		case "type", "properties", "required", "additionalProperties",
			"oneOf", "anyOf", "allOf", "enum", "const", "not":
			continue
		default:
			out[key] = value
		}
	}
	properties := map[string]any{}
	if existing, ok := schema["properties"].(map[string]any); ok {
		for name, value := range existing {
			properties[name] = value
		}
	}
	variants := collectSchemaVariants(schema)
	for _, variant := range variants {
		if variantProps, ok := variant["properties"].(map[string]any); ok {
			for name, value := range variantProps {
				if _, exists := properties[name]; !exists {
					properties[name] = value
				}
			}
		}
	}
	out["type"] = "object"
	out["properties"] = properties
	out["additionalProperties"] = true
	if required := intersectVariantRequired(schema, variants); len(required) > 0 {
		out["required"] = required
	}
	return out
}

func collectSchemaVariants(schema map[string]any) []map[string]any {
	var variants []map[string]any
	for _, key := range []string{"oneOf", "anyOf", "allOf"} {
		raw, ok := schema[key]
		if !ok {
			continue
		}
		list, ok := raw.([]any)
		if !ok {
			continue
		}
		for _, item := range list {
			if variant, ok := item.(map[string]any); ok {
				variants = append(variants, variant)
			}
		}
	}
	return variants
}

func intersectVariantRequired(schema map[string]any, variants []map[string]any) []string {
	if len(variants) == 0 {
		return stringList(schema["required"])
	}
	var common map[string]bool
	for i, variant := range variants {
		set := map[string]bool{}
		for _, name := range stringList(variant["required"]) {
			set[name] = true
		}
		if i == 0 {
			common = set
			continue
		}
		for name := range common {
			if !set[name] {
				delete(common, name)
			}
		}
	}
	out := make([]string, 0, len(common))
	for name := range common {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func stringList(value any) []string {
	list, ok := value.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(list))
	for _, item := range list {
		if name, ok := item.(string); ok && name != "" {
			out = append(out, name)
		}
	}
	return out
}

// preserveOriginalContext 补回原始请求中携带、但协议转换后缺失的文本上下文。
// 典型场景：客户端压缩（compaction）后的摘要条目未被转换器映射，模型只看到系统提示而丢失任务上下文。
func preserveOriginalContext(original []byte, sourceFormat string, body map[string]json.RawMessage) int {
	if len(original) == 0 || !hasResponsesShape(original, sourceFormat) {
		return 0
	}
	messagesRaw, ok := body["messages"]
	if !ok || len(messagesRaw) == 0 {
		return 0
	}
	var messages []map[string]any
	if err := json.Unmarshal(messagesRaw, &messages); err != nil {
		return 0
	}
	var req struct {
		Instructions string          `json:"instructions"`
		Input        json.RawMessage `json:"input"`
	}
	if err := json.Unmarshal(original, &req); err != nil {
		return 0
	}
	present := normalizedPayloadText(messages)
	var restored []map[string]any
	if text := strings.TrimSpace(req.Instructions); text != "" && !containsProbe(present, text) {
		restored = append(restored, map[string]any{"role": "system", "content": restoredContextPrefix + text})
	}
	for _, item := range decodeInputItems(req.Input) {
		if len(restored) >= maxRestoredItems {
			break
		}
		role, text := extractInputItemText(item)
		if text == "" || len(text) > maxRestoredItemBytes {
			continue
		}
		if containsProbe(present, text) {
			continue
		}
		restored = append(restored, map[string]any{"role": role, "content": restoredContextPrefix + text})
	}
	if len(restored) == 0 {
		return 0
	}
	insertAt := leadingSystemCount(messages)
	merged := make([]map[string]any, 0, len(messages)+len(restored))
	merged = append(merged, messages[:insertAt]...)
	merged = append(merged, restored...)
	merged = append(merged, messages[insertAt:]...)
	encoded, err := json.Marshal(merged)
	if err != nil {
		return 0
	}
	body["messages"] = encoded
	return len(restored)
}

func hasResponsesShape(original []byte, sourceFormat string) bool {
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(original, &probe); err != nil || probe == nil {
		return false
	}
	if _, ok := probe["input"]; ok {
		return true
	}
	if _, ok := probe["instructions"]; ok {
		return true
	}
	_ = sourceFormat
	return false
}

func decodeInputItems(raw json.RawMessage) []map[string]any {
	if len(raw) == 0 {
		return nil
	}
	var items []map[string]any
	if err := json.Unmarshal(raw, &items); err == nil {
		return items
	}
	var single map[string]any
	if err := json.Unmarshal(raw, &single); err == nil {
		return []map[string]any{single}
	}
	return nil
}

func extractInputItemText(item map[string]any) (string, string) {
	itemType, _ := item["type"].(string)
	if skippedInputItemTypes[strings.ToLower(strings.TrimSpace(itemType))] {
		return "", ""
	}
	role := "system"
	if rawRole, ok := item["role"].(string); ok {
		switch strings.ToLower(strings.TrimSpace(rawRole)) {
		case "user", "assistant", "system", "developer":
			role = strings.ToLower(strings.TrimSpace(rawRole))
		}
	}
	var parts []string
	collectKnownText(item, &parts, 0)
	if len(parts) == 0 {
		collectGenericText(item, &parts, 0)
	}
	return role, strings.TrimSpace(strings.Join(parts, "\n"))
}

func collectKnownText(node any, parts *[]string, depth int) {
	if depth > 6 {
		return
	}
	switch value := node.(type) {
	case string:
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			*parts = append(*parts, trimmed)
		}
	case map[string]any:
		for _, key := range []string{"text", "summary", "summary_text", "content", "message", "value"} {
			child, ok := value[key]
			if !ok {
				continue
			}
			collectKnownText(child, parts, depth+1)
		}
	case []any:
		for _, child := range value {
			collectKnownText(child, parts, depth+1)
		}
	}
}

func collectGenericText(node any, parts *[]string, depth int) {
	if depth > 6 {
		return
	}
	switch value := node.(type) {
	case string:
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			*parts = append(*parts, trimmed)
		}
	case map[string]any:
		for key, child := range value {
			if nonTextKeys[strings.ToLower(strings.TrimSpace(key))] {
				continue
			}
			collectGenericText(child, parts, depth+1)
		}
	case []any:
		for _, child := range value {
			collectGenericText(child, parts, depth+1)
		}
	}
}

func normalizedPayloadText(messages []map[string]any) string {
	var parts []string
	for _, message := range messages {
		collectGenericText(message["content"], &parts, 0)
		collectGenericText(message["tool_calls"], &parts, 0)
	}
	return normalizeWhitespace(strings.Join(parts, "\n"))
}

func normalizeWhitespace(text string) string {
	return strings.Join(strings.Fields(text), " ")
}

func containsProbe(present, text string) bool {
	if present == "" {
		return false
	}
	probe := normalizeWhitespace(text)
	if probe == "" {
		return true
	}
	runes := []rune(probe)
	if len(runes) > presenceProbeChars {
		probe = string(runes[:presenceProbeChars])
	}
	return strings.Contains(present, probe)
}

func leadingSystemCount(messages []map[string]any) int {
	count := 0
	for _, message := range messages {
		role, _ := message["role"].(string)
		switch strings.ToLower(strings.TrimSpace(role)) {
		case "system", "developer":
			count++
			continue
		}
		break
	}
	return count
}

// bodyWithoutReasoningEffort 返回移除推理档位后的请求体，供上游拒绝工具加推理档位组合时重试。
func bodyWithoutReasoningEffort(payload []byte) ([]byte, bool) {
	var body map[string]json.RawMessage
	if err := json.Unmarshal(payload, &body); err != nil || body == nil {
		return nil, false
	}
	if !dropReasoningEffort(body) {
		return nil, false
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		return nil, false
	}
	return encoded, true
}

func dropReasoningEffort(body map[string]json.RawMessage) bool {
	changed := false
	if _, ok := body["reasoning_effort"]; ok {
		delete(body, "reasoning_effort")
		changed = true
	}
	if raw, ok := body["reasoning"]; ok && len(raw) > 0 {
		var reasoning map[string]json.RawMessage
		if json.Unmarshal(raw, &reasoning) == nil {
			if _, hasEffort := reasoning["effort"]; hasEffort {
				delete(reasoning, "effort")
				if encoded, err := json.Marshal(reasoning); err == nil {
					body["reasoning"] = encoded
					changed = true
				}
			}
		}
	}
	return changed
}

// requiresNoReasoningEffortWithTools 判断上游是否明确要求工具调用时不得携带推理档位。
func requiresNoReasoningEffortWithTools(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	if !strings.Contains(message, "reasoning_effort") {
		return false
	}
	return strings.Contains(message, "function tools") ||
		strings.Contains(message, "/v1/responses") ||
		strings.Contains(message, "reasoning_effort to")
}
