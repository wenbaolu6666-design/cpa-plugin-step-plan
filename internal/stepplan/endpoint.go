package stepplan

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/wenbaolu6666-design/cpa-plugin-step-plan/internal/pluginabi"
)

const (
	// defaultResearchAPIBase 为科研专属渠道默认模型接口地址。
	defaultResearchAPIBase = "https://co.air-outer.com/v1"
	// defaultDeskCostPath 为专属网关默认的预算池用量查询路径。
	defaultDeskCostPath = "/desk/v2/open/cost"
	// defaultCustomModelSuffix 为科研专属端点默认附加的模型后缀，确保与官方订阅模型隔离。
	defaultCustomModelSuffix = "-research"
)

var modelSuffixPattern = regexp.MustCompile("^[A-Za-z0-9._-]{0,64}$")

// researchConfig 保存插件配置面板（plugins.configs.step-oauth）中的科研专属渠道配置。
type researchConfig struct {
	Enabled     bool
	APIKey      string
	APIBase     string
	QuotaURL    string
	ExpiresAt   time.Time
	ModelSuffix string
}

func (rc researchConfig) enabled() bool {
	return rc.Enabled && rc.APIKey != "" && rc.APIBase != ""
}

func (rc researchConfig) hasKey() bool {
	return rc.APIKey != "" && rc.APIBase != ""
}

func (rc researchConfig) accountID() string {
	if strings.TrimSpace(rc.APIKey) == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(strings.TrimSpace(rc.APIKey)))
	return OAuthProviderID + "-" + hex.EncodeToString(sum[:12])
}

func (rc researchConfig) fileName() string {
	id := rc.accountID()
	if id == "" {
		return ""
	}
	return stepCredentialFileName(id)
}

func (rc researchConfig) signature() string {
	if !rc.hasKey() {
		return ""
	}
	expStr := ""
	if !rc.ExpiresAt.IsZero() {
		expStr = rc.ExpiresAt.UTC().Format(time.RFC3339)
	}
	return strings.Join([]string{strconv.FormatBool(rc.Enabled), rc.APIKey, rc.APIBase, rc.QuotaURL, rc.ModelSuffix, expStr}, "|")
}

func parseConfigBool(raw string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "true", "yes", "on", "1":
		return true, true
	case "false", "no", "off", "0":
		return false, true
	default:
		return false, false
	}
}

// parseResearchConfig 解析宿主在 plugin.register / plugin.reconfigure 时传入的顶层 YAML 或 JSON 配置。
func parseResearchConfig(raw []byte) researchConfig {
	cfg := researchConfig{
		APIBase:     defaultResearchAPIBase,
		QuotaURL:    "https://co.air-outer.com" + defaultDeskCostPath,
		ModelSuffix: defaultCustomModelSuffix,
	}
	if len(raw) == 0 {
		return cfg
	}

	var kv map[string]string
	var jsonMap map[string]any
	if trimmed := strings.TrimSpace(string(raw)); strings.HasPrefix(trimmed, "{") && json.Unmarshal(raw, &jsonMap) == nil {
		kv = make(map[string]string, len(jsonMap))
		for k, v := range jsonMap {
			key := strings.ToLower(strings.TrimSpace(k))
			switch val := v.(type) {
			case string:
				kv[key] = strings.TrimSpace(val)
			case bool:
				kv[key] = strconv.FormatBool(val)
			}
		}
	} else {
		kv = parseTopLevelYAMLStrings(string(raw))
	}

	if b, ok := parseConfigBool(kv["research_enabled"]); ok {
		cfg.Enabled = b
	}
	if key := strings.TrimSpace(kv["research_api_key"]); key != "" && !strings.ContainsAny(key, "\r\n\t ") {
		cfg.APIKey = key
	}
	if base := strings.TrimSpace(kv["research_api_base"]); base != "" {
		if normalized, ok := normalizeHTTPURL(base); ok {
			cfg.APIBase = normalized
			if origin, okOrigin := extractURLOrigin(cfg.APIBase); okOrigin {
				cfg.QuotaURL = origin + defaultDeskCostPath
			}
		}
	}
	if qurl := strings.TrimSpace(kv["research_quota_url"]); qurl != "" {
		if normalized, ok := normalizeHTTPURL(qurl); ok {
			cfg.QuotaURL = normalized
		}
	}
	if rawSuffix, exists := kv["research_model_suffix"]; exists {
		s := strings.TrimSpace(rawSuffix)
		if s != "" && modelSuffixPattern.MatchString(s) {
			cfg.ModelSuffix = s
		}
	}
	if expRaw := strings.TrimSpace(kv["research_expires_at"]); expRaw != "" {
		if exp, ok := parseExpiryValue(expRaw); ok {
			cfg.ExpiresAt = exp
		}
	}
	return cfg
}

// parseTopLevelYAMLStrings 仅解析零缩进顶层键值，避免误读 store: 等嵌套块中的同名子字段。
func parseTopLevelYAMLStrings(text string) map[string]string {
	out := make(map[string]string)
	for _, rawLine := range strings.Split(text, "\n") {
		line := strings.TrimRight(rawLine, "\r")
		if line == "" || line[0] == ' ' || line[0] == '\t' {
			continue
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		key, val, ok := strings.Cut(trimmed, ":")
		if !ok {
			continue
		}
		key = strings.ToLower(strings.TrimSpace(key))
		val = unquoteYAMLString(strings.TrimSpace(val))
		out[key] = val
	}
	return out
}

func unquoteYAMLString(val string) string {
	if len(val) >= 2 {
		if (val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'') {
			return val[1 : len(val)-1]
		}
	}
	if idx := strings.Index(val, " #"); idx >= 0 {
		val = strings.TrimSpace(val[:idx])
	}
	return val
}

// credentialOptions 描述单张凭据可选的自定义接入端点、配额地址、模型后缀与到期时间。
type credentialOptions struct {
	APIBase     string
	QuotaURL    string
	ModelSuffix string
	ExpiresAt   time.Time
	CustomBase  bool
}

// resolveCredentialOptions 从凭据存储与元数据中提取端点及模型后缀配置，缺省回退至官方 Step Plan 端点。
func (p *Plugin) resolveCredentialOptions(storage []byte, metadata map[string]any) credentialOptions {
	merged := mergeCredentialMap(storage, metadata)
	opts := credentialOptions{
		APIBase: strings.TrimRight(strings.TrimSpace(p.apiBase), "/"),
	}

	if rawBase, ok := readCleanString(merged, "api_base", "base_url"); ok {
		if normalized, valid := normalizeHTTPURL(rawBase); valid {
			opts.APIBase = normalized
			if !strings.EqualFold(normalized, strings.TrimRight(strings.TrimSpace(p.apiBase), "/")) {
				opts.CustomBase = true
			}
		}
	}

	if rawQuota, ok := readCleanString(merged, "quota_url"); ok {
		if normalized, valid := normalizeHTTPURL(rawQuota); valid {
			opts.QuotaURL = normalized
		}
	} else if opts.CustomBase {
		if origin, ok := extractURLOrigin(opts.APIBase); ok {
			opts.QuotaURL = origin + defaultDeskCostPath
		}
	}

	if rawSuffix, exists := readExplicitStringKey(merged, "model_suffix"); exists {
		if modelSuffixPattern.MatchString(rawSuffix) {
			opts.ModelSuffix = rawSuffix
		}
	} else if opts.CustomBase {
		opts.ModelSuffix = defaultCustomModelSuffix
	}

	if exp, ok := readCredentialExpiry(merged, "expires_at", "valid_until"); ok {
		opts.ExpiresAt = exp
	}

	return opts
}

// getResearchConfig 并发安全读取当前插件配置中的科研专属渠道设置。
func (p *Plugin) getResearchConfig() researchConfig {
	p.cfgMu.RLock()
	defer p.cfgMu.RUnlock()
	return p.researchCfg
}

// updatePluginConfig 从 register / reconfigure 请求载荷中刷新插件配置。
func (p *Plugin) updatePluginConfig(raw []byte) {
	if len(raw) == 0 {
		return
	}
	var req struct {
		ConfigYAML []byte         `json:"config_yaml"`
		Config     map[string]any `json:"config"`
	}
	if json.Unmarshal(raw, &req) != nil {
		return
	}
	var parsed researchConfig
	switch {
	case len(req.ConfigYAML) > 0:
		parsed = parseResearchConfig(req.ConfigYAML)
	case len(req.Config) > 0:
		if b, err := json.Marshal(req.Config); err == nil {
			parsed = parseResearchConfig(b)
		}
	default:
		return
	}
	p.cfgMu.Lock()
	p.researchCfg = parsed
	p.cfgMu.Unlock()
}

// syncResearchCredentialAsync 在插件完成注册或重配置后异步同步独立科研物理凭据卡片，避免阻塞或重入宿主注册锁。
func (p *Plugin) syncResearchCredentialAsync() {
	if p.hostCall == nil {
		return
	}
	rcfg := p.getResearchConfig()
	if !rcfg.hasKey() {
		return
	}
	go func() {
		for _, delay := range []time.Duration{200 * time.Millisecond, time.Second, 3 * time.Second} {
			select {
			case <-p.ctx.Done():
				return
			case <-time.After(delay):
			}
			if err := p.ensureResearchCredentialSynced(); err == nil {
				return
			}
		}
	}()
}

// ensureResearchCredentialSynced 幂等同步独立 StepThesis 物理凭据卡片：
// - 未填写 research_api_key 时不做任何创建或改写（默认关闭）；
// - 开启 research_enabled 且填写 research_api_key 时创建或更新独立卡片并保留用户自定义的备注、优先级与排除模型；
// - 关闭 research_enabled 且仍保留 research_api_key 时，若磁盘上已有对应卡片则将其置为 disabled=true（不删除文件）。
func (p *Plugin) ensureResearchCredentialSynced() error {
	if p.hostCall == nil {
		return nil
	}
	rcfg := p.getResearchConfig()
	sig := rcfg.signature()
	if sig == "" {
		return nil
	}

	p.researchSyncMu.Lock()
	defer p.researchSyncMu.Unlock()
	if p.syncedResearchSig == sig {
		return nil
	}

	accountID := rcfg.accountID()
	fileName := rcfg.fileName()

	var listResp struct {
		Files []struct {
			AuthIndex string `json:"auth_index"`
			Name      string `json:"name"`
		} `json:"files"`
	}
	if err := p.callWithResult(pluginabi.MethodHostAuthList, map[string]any{}, &listResp); err != nil {
		return err
	}

	var existing map[string]any
	legacyFileName := accountID + ".json"
	for _, entry := range listResp.Files {
		if strings.EqualFold(strings.TrimSpace(entry.Name), fileName) {
			legacyFileName = ""
			break
		}
	}
	for _, entry := range listResp.Files {
		name := strings.TrimSpace(entry.Name)
		if !strings.EqualFold(name, fileName) && (legacyFileName == "" || !strings.EqualFold(name, legacyFileName)) {
			continue
		}
		fileName = name
		if idx := strings.TrimSpace(entry.AuthIndex); idx != "" {
			var getResp struct {
				JSON json.RawMessage `json:"json"`
			}
			if err := p.callWithResult(pluginabi.MethodHostAuthGet, map[string]any{"auth_index": idx}, &getResp); err == nil && len(getResp.JSON) > 0 {
				_ = json.Unmarshal(getResp.JSON, &existing)
			}
		}
		break
	}

	// 开关关闭时：不新建科研卡片；若已存在则仅置 disabled=true 保留全部元数据。
	if !rcfg.Enabled {
		if existing == nil {
			p.syncedResearchSig = sig
			return nil
		}
		if curDisabled, ok := existing["disabled"].(bool); ok && curDisabled {
			p.syncedResearchSig = sig
			return nil
		}
		existing["disabled"] = true
		rawDoc, err := json.MarshalIndent(existing, "", "  ")
		if err != nil {
			return err
		}
		rawDoc = append(rawDoc, '\n')
		if err := p.callWithResult(pluginabi.MethodHostAuthSave, map[string]any{
			"name": fileName,
			"json": json.RawMessage(rawDoc),
		}, nil); err != nil {
			return err
		}
		p.syncedResearchSig = sig
		return nil
	}

	desiredDefaultQuota := ""
	if origin, ok := extractURLOrigin(rcfg.APIBase); ok {
		desiredDefaultQuota = origin + defaultDeskCostPath
	}

	if existing != nil && researchMapMatchesConfig(existing, rcfg, desiredDefaultQuota) {
		p.syncedResearchSig = sig
		return nil
	}

	doc := make(map[string]any, 12)
	for k, v := range existing {
		doc[k] = v
	}
	doc["type"] = ProviderID
	doc["provider"] = ProviderID
	doc["oauth_provider"] = OAuthProviderID
	doc["auth_kind"] = "oauth"
	doc["account_id"] = accountID
	doc["api_key"] = rcfg.APIKey
	doc["api_base"] = rcfg.APIBase
	doc["disabled"] = false
	if _, hasPriority := doc["priority"]; !hasPriority {
		doc["priority"] = 0
	}
	if lbl, _ := doc["label"].(string); strings.TrimSpace(lbl) == "" {
		doc["label"] = "StepThesis"
	}
	if note, _ := doc["note"].(string); strings.TrimSpace(note) == "" && existing == nil {
		doc["note"] = "StepThesis 科研计划"
	}

	if rcfg.QuotaURL != "" && !strings.EqualFold(rcfg.QuotaURL, desiredDefaultQuota) {
		doc["quota_url"] = rcfg.QuotaURL
	} else {
		delete(doc, "quota_url")
	}
	if rcfg.ModelSuffix != "" && rcfg.ModelSuffix != defaultCustomModelSuffix {
		doc["model_suffix"] = rcfg.ModelSuffix
	} else {
		delete(doc, "model_suffix")
	}
	if !rcfg.ExpiresAt.IsZero() {
		doc["expires_at"] = rcfg.ExpiresAt.UTC().Format(time.RFC3339)
	}

	rawDoc, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	rawDoc = append(rawDoc, '\n')
	if err := p.callWithResult(pluginabi.MethodHostAuthSave, map[string]any{
		"name": fileName,
		"json": json.RawMessage(rawDoc),
	}, nil); err != nil {
		return err
	}
	p.syncedResearchSig = sig
	return nil
}

func researchMapMatchesConfig(existing map[string]any, rcfg researchConfig, defaultQuotaURL string) bool {
	if curDisabled, ok := existing["disabled"].(bool); ok && curDisabled != !rcfg.Enabled {
		return false
	}
	gotKey, _ := existing["api_key"].(string)
	gotBase, _ := existing["api_base"].(string)
	if strings.TrimSpace(gotKey) != rcfg.APIKey || !strings.EqualFold(strings.TrimRight(strings.TrimSpace(gotBase), "/"), strings.TrimRight(rcfg.APIBase, "/")) {
		return false
	}
	gotQuota, _ := existing["quota_url"].(string)
	wantQuota := ""
	if rcfg.QuotaURL != "" && !strings.EqualFold(rcfg.QuotaURL, defaultQuotaURL) {
		wantQuota = rcfg.QuotaURL
	}
	if !strings.EqualFold(strings.TrimSpace(gotQuota), wantQuota) {
		return false
	}
	gotSuffix, _ := existing["model_suffix"].(string)
	wantSuffix := ""
	if rcfg.ModelSuffix != "" && rcfg.ModelSuffix != defaultCustomModelSuffix {
		wantSuffix = rcfg.ModelSuffix
	}
	if strings.TrimSpace(gotSuffix) != wantSuffix {
		return false
	}
	if !rcfg.ExpiresAt.IsZero() {
		exp, ok := readCredentialExpiry(existing, "expires_at", "valid_until")
		if !ok || !exp.Equal(rcfg.ExpiresAt) {
			return false
		}
	}
	return true
}

// exposeModelID 为上游模型 ID 附加专属后缀，避免不同端点模型在路由层串流。
func exposeModelID(upstreamID, suffix string) string {
	id := strings.TrimSpace(upstreamID)
	suffix = strings.TrimSpace(suffix)
	if id == "" || suffix == "" || strings.HasSuffix(id, suffix) {
		return id
	}
	candidate := id + suffix
	if !modelIDPattern.MatchString(candidate) {
		return id
	}
	return candidate
}

// matchSuffixedModel 检查请求模型是否命中指定后缀并返回剥离后缀后的上游模型名。
func matchSuffixedModel(requestedModel, suffix string) (upstream string, matched bool) {
	model := strings.TrimPrefix(strings.TrimSpace(requestedModel), modelPrefix)
	suffix = strings.TrimSpace(suffix)
	if suffix == "" || !strings.HasSuffix(model, suffix) {
		return model, false
	}
	stripped := strings.TrimSuffix(model, suffix)
	if stripped == "" {
		return model, false
	}
	return stripped, true
}

// upstreamModelID 剥离 step-plan/ 前缀与凭据专属后缀，还原发往上游网关的真实模型名称。
func upstreamModelID(requestedModel, suffix string) string {
	if stripped, ok := matchSuffixedModel(requestedModel, suffix); ok {
		return stripped
	}
	return strings.TrimPrefix(strings.TrimSpace(requestedModel), modelPrefix)
}

func mergeCredentialMap(storage []byte, metadata map[string]any) map[string]any {
	out := make(map[string]any)
	if len(storage) > 0 {
		var raw map[string]any
		if json.Unmarshal(storage, &raw) == nil {
			for k, v := range raw {
				out[k] = v
			}
		}
	}
	for k, v := range metadata {
		out[k] = v
	}
	return out
}

func readCleanString(m map[string]any, keys ...string) (string, bool) {
	for _, k := range keys {
		v, ok := m[k].(string)
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		if v != "" && !strings.ContainsAny(v, "\r\n\t ") {
			return v, true
		}
	}
	return "", false
}

func readExplicitStringKey(m map[string]any, key string) (string, bool) {
	raw, exists := m[key]
	if !exists || raw == nil {
		return "", false
	}
	s, ok := raw.(string)
	if !ok || strings.ContainsAny(s, "\r\n\t ") {
		return "", false
	}
	return strings.TrimSpace(s), true
}

func normalizeHTTPURL(raw string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u == nil || u.Host == "" || u.User != nil {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", false
	}
	u.Fragment = ""
	return strings.TrimRight(u.String(), "/"), true
}

func extractURLOrigin(raw string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u == nil || u.Scheme == "" || u.Host == "" {
		return "", false
	}
	return strings.ToLower(u.Scheme) + "://" + u.Host, true
}

func readCredentialExpiry(m map[string]any, keys ...string) (time.Time, bool) {
	for _, k := range keys {
		val, exists := m[k]
		if !exists || val == nil {
			continue
		}
		if parsed, ok := parseExpiryValue(val); ok {
			return parsed, true
		}
	}
	return time.Time{}, false
}

func parseExpiryValue(val any) (time.Time, bool) {
	switch v := val.(type) {
	case string:
		s := strings.TrimSpace(v)
		if s == "" {
			return time.Time{}, false
		}
		for _, layout := range []string{time.RFC3339, "2006-01-02 15:04:05", "2006-01-02 15:04", "2006-01-02"} {
			var (
				parsed time.Time
				err    error
			)
			if layout == time.RFC3339 {
				parsed, err = time.Parse(layout, s)
			} else {
				parsed, err = time.ParseInLocation(layout, s, cstZone)
			}
			if err == nil && !parsed.IsZero() {
				return parsed, true
			}
		}
		if num, err := strconv.ParseInt(s, 10, 64); err == nil && num > 0 {
			return unixAutoUnit(num), true
		}
	case float64:
		if v > 0 {
			return unixAutoUnit(int64(v)), true
		}
	case json.Number:
		if num, err := strconv.ParseInt(v.String(), 10, 64); err == nil && num > 0 {
			return unixAutoUnit(num), true
		}
	}
	return time.Time{}, false
}

func unixAutoUnit(ts int64) time.Time {
	if ts > 1_000_000_000_000 {
		return time.UnixMilli(ts)
	}
	return time.Unix(ts, 0)
}
