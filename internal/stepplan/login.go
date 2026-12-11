package stepplan

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/wenbaolu6666-design/cpa-plugin-step-plan/internal/pluginabi"
	"github.com/wenbaolu6666-design/cpa-plugin-step-plan/internal/pluginapi"
)

const (
	loginPath        = "/api/stdhttp/v1/cli-login"
	maxLoginResponse = 64 << 10
)

var flowIDPattern = regexp.MustCompile("^[A-Za-z0-9._-]{1,128}$")

type login struct {
	mu                sync.Mutex
	flowID, proof     string
	expires, nextPoll time.Time
	interval          time.Duration
	complete          *pluginapi.AuthLoginPollResponse
}

type credential struct {
	Type      string `json:"type"`
	AccountID string `json:"account_id"`
	Key       string `json:"api_key"`
	Label     string `json:"label"`
}

func (p *Plugin) startLogin() (pluginapi.AuthLoginStartResponse, error) {
	var out pluginapi.AuthLoginStartResponse
	proof, err := randomID()
	if err != nil {
		return out, err
	}
	state, err := randomID()
	if err != nil {
		return out, err
	}
	clientPlatform := runtime.GOOS + "-" + runtime.GOARCH
	if runtime.GOOS == "windows" && runtime.GOARCH == "amd64" {
		clientPlatform = "win32-x64"
	}
	payload, err := json.Marshal(map[string]any{
		"profile": "step_plan", "origin": p.authBase,
		"client": map[string]string{
			"name": clientName, "version": Version, "platform": clientPlatform,
		},
	})
	if err != nil {
		return out, err
	}
	var resp struct {
		FlowID       string `json:"flow_id"`
		PollInterval int64  `json:"poll_interval_sec"`
		ExpiresAt    int64  `json:"expires_at"`
	}
	if err := p.loginRequest("POST", loginPath+"/init", proof, string(payload), &resp); err != nil {
		return out, err
	}
	now := time.Now()
	expires := time.Unix(resp.ExpiresAt, 0)
	if !flowIDPattern.MatchString(resp.FlowID) || resp.PollInterval < 1 || !expires.After(now) {
		return out, fmt.Errorf("Step Plan returned an invalid login session")
	}
	session := &login{
		flowID: resp.FlowID, proof: proof, expires: expires,
		interval: time.Duration(min(resp.PollInterval, 60)) * time.Second,
	}
	p.loginsMu.Lock()
	for id, old := range p.logins {
		if !old.expires.After(now) {
			delete(p.logins, id)
		}
	}
	p.logins[state] = session
	p.loginsMu.Unlock()
	return pluginapi.AuthLoginStartResponse{
		Provider: OAuthProviderID,
		URL:      p.authBase + "/cli-login-remote?" + url.Values{"flow_id": {resp.FlowID}}.Encode(),
		State:    state, ExpiresAt: expires,
	}, nil
}

func (p *Plugin) pollLogin(state string) (pluginapi.AuthLoginPollResponse, error) {
	p.loginsMu.Lock()
	session := p.logins[state]
	if session != nil && !session.expires.After(time.Now()) {
		delete(p.logins, state)
		session = nil
	}
	p.loginsMu.Unlock()
	if session == nil {
		return loginStatus(pluginapi.AuthLoginStatusError, "Step Plan login expired; start again"), nil
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	now := time.Now()
	if !session.expires.After(now) {
		return loginStatus(pluginapi.AuthLoginStatusError, "Step Plan login expired; start again"), nil
	}
	if session.complete != nil {
		return *session.complete, nil
	}
	pending := loginStatus(pluginapi.AuthLoginStatusPending, "Waiting for authorization in the browser")
	if now.Before(session.nextPoll) {
		return pending, nil
	}
	session.nextPoll = now.Add(session.interval)
	var resp struct {
		State      string `json:"state"`
		UID        string `json:"uid"`
		Credential struct {
			Key   string         `json:"api_key"`
			Login map[string]any `json:"login"`
		} `json:"credential"`
	}
	path := loginPath + "/poll/" + url.PathEscape(session.flowID)
	if err := p.loginRequest("GET", path, session.proof, "", &resp); err != nil {
		if httpErr, ok := err.(*pluginabi.Error); ok {
			switch status := httpErr.StatusCode(); {
			case status == http.StatusTooManyRequests:
				session.nextPoll = now.Add(max(session.interval, 10*time.Second))
				return pending, nil
			case status == http.StatusRequestTimeout || status >= 500:
				return pending, nil
			}
		}
		return loginStatus(pluginapi.AuthLoginStatusError, "Step Plan authorization failed; start again"), nil
	}
	var out pluginapi.AuthLoginPollResponse
	switch resp.State {
	case "pending":
		return pending, nil
	case "ready":
		key := strings.TrimSpace(resp.Credential.Key)
		if key == "" || strings.ContainsAny(key, "\r\n") {
			out = loginStatus(pluginapi.AuthLoginStatusError, "Step Plan did not issue a usable credential")
			break
		}
		identity := resp.UID
		if identity == "" {
			identity = key
		}
		sum := sha256.Sum256([]byte(identity))
		out = loginStatus(pluginapi.AuthLoginStatusSuccess, "Step Plan authorization complete")
		out.Auth = authData(OAuthProviderID+"-"+hex.EncodeToString(sum[:12]), key)
		if uid := strings.TrimSpace(resp.UID); uid != "" && !strings.ContainsAny(uid, "\r\n") {
			out.Auth.Metadata["uid"] = uid
		}
		if sess, ok := parseLoginSessionMap(resp.Credential.Login); ok {
			out.Auth.Metadata["login"] = map[string]any{
				"access_token":  sess.AccessToken,
				"refresh_token": sess.RefreshToken,
				"app_id":        sess.AppID,
				"device_id":     sess.DeviceID,
			}
		}
	default:
		out = loginStatus(pluginapi.AuthLoginStatusError, "Step Plan authorization was declined or is invalid")
	}
	session.complete = &out
	session.proof = ""
	return out, nil
}

func loginStatus(status pluginapi.AuthLoginStatus, message string) pluginapi.AuthLoginPollResponse {
	return pluginapi.AuthLoginPollResponse{Status: status, Message: message}
}

func authData(id, key string) pluginapi.AuthData {
	return pluginapi.AuthData{
		Provider: ProviderID, ID: id, FileName: stepCredentialFileName(id), Label: "Step Plan",
		Metadata: map[string]any{
			"type": ProviderID, "provider": ProviderID, "oauth_provider": OAuthProviderID,
			"auth_kind": "oauth", "account_id": id, "api_key": key,
		},
		Attributes:       map[string]string{"oauth_provider": OAuthProviderID},
		NextRefreshAfter: noRefreshBefore(),
	}
}

func stepCredentialFileName(id string) string {
	id = strings.TrimPrefix(id, OAuthProviderID+"-")
	return ProviderID + "-" + strings.TrimPrefix(id, ProviderID+"-") + ".json"
}

func parseAuth(raw []byte) (pluginapi.AuthParseResponse, error) {
	var req pluginapi.AuthParseRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return pluginapi.AuthParseResponse{}, err
	}
	var file credential
	if json.Unmarshal(req.RawJSON, &file) != nil || !requirePlanCredential(file.Type, file.Key) {
		return pluginapi.AuthParseResponse{}, nil
	}
	key := readKey(req.RawJSON, nil)
	if key == "" {
		return pluginapi.AuthParseResponse{}, nil
	}
	accountID := strings.TrimSpace(file.AccountID)
	if accountID == "" {
		// 支持手动导入未显式填写 account_id 的凭据文件，基于密钥哈希自动生成稳定标识。
		sum := sha256.Sum256([]byte(key))
		accountID = OAuthProviderID + "-" + hex.EncodeToString(sum[:12])
	} else if !flowIDPattern.MatchString(accountID) {
		return pluginapi.AuthParseResponse{}, nil
	}
	var metadata map[string]any
	if err := json.Unmarshal(req.RawJSON, &metadata); err != nil {
		return pluginapi.AuthParseResponse{}, err
	}
	auth := authData(accountID, key)
	if name := strings.TrimSpace(req.FileName); name != "" {
		auth.FileName = filepath.Base(name)
	}
	if customLabel := strings.TrimSpace(file.Label); customLabel != "" && !strings.ContainsAny(customLabel, "\r\n") {
		auth.Label = customLabel
	}
	for name, value := range auth.Metadata {
		metadata[name] = value
	}
	auth.Metadata = metadata
	return pluginapi.AuthParseResponse{Handled: true, Auth: auth}, nil
}

func refreshAuth(raw []byte) (pluginapi.AuthRefreshResponse, error) {
	var req pluginapi.AuthRefreshRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return pluginapi.AuthRefreshResponse{}, err
	}
	if readKey(req.StorageJSON, req.Metadata) == "" {
		return pluginapi.AuthRefreshResponse{}, pluginabi.NewError("unauthorized", "Step Plan credential is missing", http.StatusUnauthorized)
	}
	record := pluginapi.AuthData{
		Provider: ProviderID, ID: req.AuthID, StorageJSON: req.StorageJSON,
		Metadata: req.Metadata, Attributes: req.Attributes,
	}
	return pluginapi.AuthRefreshResponse{Auth: record, NextRefreshAfter: noRefreshBefore()}, nil
}

func readKey(storage []byte, metadata map[string]any) string {
	key, _ := metadata["api_key"].(string)
	if strings.TrimSpace(key) == "" {
		var file credential
		if json.Unmarshal(storage, &file) == nil && requirePlanCredential(file.Type, file.Key) {
			key = file.Key
		}
	}
	if strings.ContainsAny(key, "\r\n") {
		return ""
	}
	return strings.TrimSpace(key)
}

func randomID() (string, error) {
	var buf [32]byte
	_, err := rand.Read(buf[:])
	return hex.EncodeToString(buf[:]), err
}

func (p *Plugin) loginRequest(method, path, proof, body string, out any) error {
	ctx, cancel := context.WithTimeout(p.ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, p.authBase+path, strings.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+proof)
	req.Header.Set("Accept", "application/json")
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := p.client.Do(req)
	if err != nil {
		return pluginabi.NewError("step_plan_login_transport", "Unable to reach Step Plan authorization service", http.StatusBadGateway)
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return upstreamError(res.StatusCode, "Step Plan login")
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, maxLoginResponse+1))
	if err != nil || len(b) > maxLoginResponse || json.Unmarshal(b, out) != nil {
		return fmt.Errorf("Step Plan returned an invalid authorization response")
	}
	return nil
}
