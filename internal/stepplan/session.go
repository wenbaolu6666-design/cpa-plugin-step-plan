package stepplan

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	passportRefreshPath   = "/passport/proto.api.passport.v1.PassportService/RefreshToken"
	accountBalancePath    = "/api/step.openapi.devcenter.Dashboard/QueryAccountBalance"
	stepPlanRateLimitPath = "/api/step.openapi.devcenter.Dashboard/QueryStepPlanRateLimit"
	defaultOasisAppID     = "10300"
	defaultOasisPlatform  = "web"
	passportModeSignIn    = 2
	tokenRefreshMargin    = 60
)

type dashboardSession struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	AppID        string `json:"app_id"`
	DeviceID     string `json:"device_id"`
	fromAuthFile bool
}

type accountBalanceSnapshot struct {
	Balance   json.Number `json:"balance"`
	CostTotal json.Number `json:"cost_total"`
}

func parseLoginSessionMap(raw any) (dashboardSession, bool) {
	m, ok := raw.(map[string]any)
	if !ok || m == nil {
		return dashboardSession{}, false
	}
	readStr := func(keys ...string) string {
		for _, k := range keys {
			if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" && !strings.ContainsAny(v, "\r\n") {
				return strings.TrimSpace(v)
			}
		}
		return ""
	}
	sess := dashboardSession{
		AccessToken:  readStr("access_token", "accessToken"),
		RefreshToken: readStr("refresh_token", "refreshToken"),
		AppID:        readStr("app_id", "appId"),
		DeviceID:     readStr("device_id", "deviceId"),
	}
	if sess.AppID == "" {
		sess.AppID = defaultOasisAppID
	}
	if sess.AccessToken == "" || sess.RefreshToken == "" || sess.DeviceID == "" {
		return dashboardSession{}, false
	}
	return sess, true
}

func readStoredDashboardSession(storage []byte, metadata map[string]any) (dashboardSession, bool) {
	if metadata != nil {
		if sess, ok := parseLoginSessionMap(metadata["login"]); ok {
			sess.fromAuthFile = true
			return sess, true
		}
	}
	if len(storage) > 0 {
		var raw map[string]any
		if json.Unmarshal(storage, &raw) == nil {
			if sess, ok := parseLoginSessionMap(raw["login"]); ok {
				sess.fromAuthFile = true
				return sess, true
			}
		}
	}
	return dashboardSession{}, false
}

func parseJWTClaims(token string) (oasisID string, exp int64) {
	parts := strings.Split(strings.TrimSpace(token), ".")
	if len(parts) != 3 {
		return "", 0
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", 0
	}
	var claims struct {
		OasisID json.Number `json:"oasis_id"`
		Exp     int64       `json:"exp"`
	}
	if json.Unmarshal(payload, &claims) != nil {
		return "", 0
	}
	return strings.TrimSpace(claims.OasisID.String()), claims.Exp
}

func splitCombinedOasisToken(combined string) (access, refresh string, ok bool) {
	idx := strings.Index(combined, "...")
	if idx <= 0 || idx+3 >= len(combined) {
		return "", "", false
	}
	a := strings.TrimSpace(combined[:idx])
	r := strings.TrimSpace(combined[idx+3:])
	if a == "" || r == "" || strings.ContainsAny(a, "\r\n") || strings.ContainsAny(r, "\r\n") {
		return "", "", false
	}
	return a, r, true
}

// discoverLocalDashboardSession 在存量凭据不含 login 字段时，只读检查同机匹配同一 oasis_id 的 StepCode 或 Step2API 会话。
func (p *Plugin) discoverLocalDashboardSession(accountID, hostAuthDir string) (dashboardSession, bool) {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return dashboardSession{}, false
	}
	stepLoginPath := p.stepCodeLoginPath
	if stepLoginPath == "" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			stepLoginPath = filepath.Join(home, ".stepcode", "step-login.json")
		}
	}
	if stepLoginPath != "" {
		if data, err := os.ReadFile(stepLoginPath); err == nil {
			var raw map[string]any
			if json.Unmarshal(data, &raw) == nil {
				if sess, ok := parseLoginSessionMap(raw); ok {
					uid, _ := parseJWTClaims(sess.AccessToken)
					if uid == "" {
						uid, _ = parseJWTClaims(sess.RefreshToken)
					}
					if uid == accountID {
						return sess, true
					}
				}
			}
		}
	}
	if strings.TrimSpace(hostAuthDir) != "" {
		matches, _ := filepath.Glob(filepath.Join(hostAuthDir, "step2api*.json"))
		studioFiles, _ := filepath.Glob(filepath.Join(hostAuthDir, "step-studio-*.json"))
		matches = append(matches, studioFiles...)
		for _, path := range matches {
			data, err := os.ReadFile(path)
			if err != nil {
				continue
			}
			var file struct {
				OasisToken string `json:"oasis_token"`
				WebID      string `json:"web_id"`
			}
			if json.Unmarshal(data, &file) != nil {
				continue
			}
			access, refresh, ok := splitCombinedOasisToken(file.OasisToken)
			if !ok {
				continue
			}
			uid, _ := parseJWTClaims(access)
			if uid == "" {
				uid, _ = parseJWTClaims(refresh)
			}
			if uid != accountID {
				continue
			}
			devID := strings.TrimSpace(file.WebID)
			if devID == "" {
				devID = "cpa-step-plan"
			}
			return dashboardSession{
				AccessToken:  access,
				RefreshToken: refresh,
				AppID:        defaultOasisAppID,
				DeviceID:     devID,
			}, true
		}
	}
	return dashboardSession{}, false
}

func (p *Plugin) getCachedSession(cacheKey string) (dashboardSession, bool) {
	if cacheKey == "" {
		return dashboardSession{}, false
	}
	p.sessionsMu.Lock()
	defer p.sessionsMu.Unlock()
	sess, ok := p.sessions[cacheKey]
	return sess, ok
}

func (p *Plugin) setCachedSession(cacheKey string, sess dashboardSession) {
	if cacheKey == "" {
		return
	}
	p.sessionsMu.Lock()
	p.sessions[cacheKey] = sess
	p.sessionsMu.Unlock()
}

func persistSessionToAuthFile(hostAuthDir, authID string, sess dashboardSession) {
	if !sess.fromAuthFile || strings.TrimSpace(hostAuthDir) == "" || strings.TrimSpace(authID) == "" {
		return
	}
	name := strings.TrimSpace(authID)
	if !strings.HasSuffix(strings.ToLower(name), ".json") {
		name += ".json"
	}
	target := filepath.Join(hostAuthDir, filepath.Base(name))
	data, err := os.ReadFile(target)
	if err != nil {
		return
	}
	var doc map[string]any
	if json.Unmarshal(data, &doc) != nil || doc == nil {
		return
	}
	doc["login"] = map[string]any{
		"access_token":  sess.AccessToken,
		"refresh_token": sess.RefreshToken,
		"app_id":        sess.AppID,
		"device_id":     sess.DeviceID,
	}
	encoded, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return
	}
	tmp := target + ".tmp"
	if os.WriteFile(tmp, append(encoded, '\n'), 0o600) == nil {
		_ = os.Rename(tmp, target)
	}
}

func (p *Plugin) refreshDashboardSession(sess dashboardSession) (dashboardSession, error) {
	ctx, cancel := context.WithTimeout(p.ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.authBase+passportRefreshPath, strings.NewReader("{}"))
	if err != nil {
		return sess, err
	}
	combined := sess.AccessToken + "..." + sess.RefreshToken
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Connect-Protocol-Version", "1")
	req.Header.Set("Cookie", "Oasis-Token="+combined)
	req.Header.Set("Oasis-appID", sess.AppID)
	req.Header.Set("Oasis-Platform", defaultOasisPlatform)
	req.Header.Set("Oasis-Webid", sess.DeviceID)
	resp, err := p.client.Do(req)
	if err != nil {
		return sess, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return sess, fmt.Errorf("passport refresh HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxLoginResponse+1))
	if err != nil || len(body) > maxLoginResponse {
		return sess, fmt.Errorf("invalid passport refresh body")
	}
	var payload struct {
		AccessToken *struct {
			Raw  string `json:"raw"`
			Mode int    `json:"mode"`
		} `json:"accessToken"`
		RefreshToken *struct {
			Raw string `json:"raw"`
		} `json:"refreshToken"`
	}
	if json.Unmarshal(body, &payload) != nil || payload.AccessToken == nil {
		return sess, fmt.Errorf("unexpected passport refresh payload")
	}
	if payload.AccessToken.Mode != 0 && payload.AccessToken.Mode != passportModeSignIn {
		return sess, fmt.Errorf("dashboard session is no longer signed in")
	}
	newAccess := strings.TrimSpace(payload.AccessToken.Raw)
	if newAccess == "" || strings.ContainsAny(newAccess, "\r\n") {
		return sess, fmt.Errorf("empty refreshed access token")
	}
	sess.AccessToken = newAccess
	if payload.RefreshToken != nil {
		if newRefresh := strings.TrimSpace(payload.RefreshToken.Raw); newRefresh != "" && !strings.ContainsAny(newRefresh, "\r\n") {
			sess.RefreshToken = newRefresh
		}
	}
	return sess, nil
}

type modelPoolRateLimit struct {
	PoolKey   string      `json:"pool_key"`
	Models    []string    `json:"models"`
	Limit     json.Number `json:"limit"`
	Used      json.Number `json:"used"`
	Remaining json.Number `json:"remaining"`
	ResetTime json.Number `json:"reset_time"`
	Window    string      `json:"window"`
	LeftRate  *float64    `json:"left_rate"`
}

type stepPlanRateLimitSnapshot struct {
	Status              int                  `json:"status"`
	ModelPoolRateLimits []modelPoolRateLimit `json:"model_pool_rate_limits"`
}

func (p *Plugin) requestDashboardOnce(sess dashboardSession, path string, out any) (int, error) {
	ctx, cancel := context.WithTimeout(p.ctx, 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.authBase+path, strings.NewReader("{}"))
	if err != nil {
		return 0, err
	}
	combined := sess.AccessToken + "..." + sess.RefreshToken
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Connect-Protocol-Version", "1")
	req.Header.Set("Oasis-Token", combined)
	req.Header.Set("Cookie", "Oasis-Token="+combined)
	req.Header.Set("Oasis-appID", sess.AppID)
	req.Header.Set("Oasis-Platform", defaultOasisPlatform)
	req.Header.Set("Oasis-Webid", sess.DeviceID)
	resp, err := p.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Errorf("dashboard %s HTTP %d", path, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxLoginResponse+1))
	if err != nil || len(body) > maxLoginResponse {
		return resp.StatusCode, fmt.Errorf("invalid dashboard %s body", path)
	}
	if json.Unmarshal(body, out) != nil {
		return resp.StatusCode, fmt.Errorf("unmarshal dashboard %s failed", path)
	}
	return resp.StatusCode, nil
}

func (p *Plugin) ensureFreshDashboardSession(cacheKey, hostAuthDir, authID string, sess dashboardSession) dashboardSession {
	nowSec := time.Now().Unix()
	if _, exp := parseJWTClaims(sess.AccessToken); exp > 0 && exp-tokenRefreshMargin <= nowSec {
		if renewed, err := p.refreshDashboardSession(sess); err == nil {
			sess = renewed
			p.setCachedSession(cacheKey, sess)
			persistSessionToAuthFile(hostAuthDir, authID, sess)
		}
	}
	return sess
}

func (p *Plugin) fetchDashboardJSON(cacheKey, hostAuthDir, authID string, sess dashboardSession, path string, out any) error {
	sess = p.ensureFreshDashboardSession(cacheKey, hostAuthDir, authID, sess)
	status, err := p.requestDashboardOnce(sess, path, out)
	if err == nil {
		p.setCachedSession(cacheKey, sess)
		return nil
	}
	if status == http.StatusUnauthorized {
		renewed, errRef := p.refreshDashboardSession(sess)
		if errRef != nil {
			return errRef
		}
		sess = renewed
		p.setCachedSession(cacheKey, sess)
		persistSessionToAuthFile(hostAuthDir, authID, sess)
		_, errRetry := p.requestDashboardOnce(sess, path, out)
		return errRetry
	}
	return err
}

func (p *Plugin) fetchAccountBalance(cacheKey, hostAuthDir, authID string, sess dashboardSession) (*accountBalanceSnapshot, error) {
	var out accountBalanceSnapshot
	if err := p.fetchDashboardJSON(cacheKey, hostAuthDir, authID, sess, accountBalancePath, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (p *Plugin) fetchStepPlanRateLimits(cacheKey, hostAuthDir, authID string, sess dashboardSession) (*stepPlanRateLimitSnapshot, error) {
	var out stepPlanRateLimitSnapshot
	if err := p.fetchDashboardJSON(cacheKey, hostAuthDir, authID, sess, stepPlanRateLimitPath, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func parseCentsToYuan(num json.Number) (float64, bool) {
	s := strings.TrimSpace(num.String())
	if s == "" {
		return 0, false
	}
	cents, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, false
	}
	return cents / 100.0, true
}
