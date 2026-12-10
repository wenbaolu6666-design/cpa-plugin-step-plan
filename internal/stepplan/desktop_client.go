package stepplan

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/wenbaolu6666-design/cpa-plugin-step-plan/internal/pluginabi"
)

const (
	// defaultDesktopUpdateManifestURL 为 StepCode 桌面端官方公开版本清单地址（无需鉴权、全平台可读）。
	defaultDesktopUpdateManifestURL = "https://static-openapi.stepfun.com/stepcode-desktop/latest.json"
	// desktopVersionRefreshInterval 对齐官方客户端 DesktopUpdater 的 4 小时轮询周期。
	desktopVersionRefreshInterval = 4 * time.Hour

	queueIDHeader      = "X-Stepcode-Queue-Id"
	queueStateHeader   = "X-Stepcode-Queue-State"
	queueReasonHeader  = "X-Stepcode-Queue-Reason"
	limitScopeHeader   = "X-Stepcode-Limit-Scope"
	retryAfterMsHeader = "Retry-After-Ms"

	defaultQueuePollInterval = 5 * time.Second
	maxQueuePollInterval     = 30 * time.Second
	// maxQueueWaitDuration 对齐官方 StepCode DEFAULT_MAX_WAIT_MS（20 分钟），高峰期坚持保号排队以最大化消耗活动额度。
	maxQueueWaitDuration   = 20 * time.Minute
	queuePollFailureBudget = 30 * time.Second
	firstQueuePollBackoff  = time.Second
	maxQueuePollBackoff    = 8 * time.Second

	campaignStateTTL     = 60 * time.Second
	campaignProbeTimeout = 3 * time.Second
)

// campaignGrantState 缓存单把订阅密钥经 ListMyCreditGrants 权威核验后的活动额度状态。
type campaignGrantState struct {
	confirmed          bool
	usable             bool
	maxExpireLocalUnix int64
	checkedAt          time.Time
}

// recordCampaignGrantSnapshot 根据最新的 ListMyCreditGrants 权威快照刷新活动额度状态缓存。
func (p *Plugin) recordCampaignGrantSnapshot(key string, snapshot *creditGrantsSnapshot) bool {
	key = strings.TrimSpace(key)
	if key == "" || snapshot == nil || snapshot.Status != campaignStatusOK {
		return true
	}
	now := time.Now()
	usable, maxExpLocal := hasActiveUsableGrant(snapshot, now.Unix())
	p.campaignMu.Lock()
	p.campaignStates[key] = campaignGrantState{
		confirmed:          true,
		usable:             usable,
		maxExpireLocalUnix: maxExpLocal,
		checkedAt:          now,
	}
	p.campaignMu.Unlock()
	return usable
}

// shouldUseDesktopCampaignMode 判断本次官方订阅请求是否走桌面活动+排队通道。
// 核心原则：除非 ListMyCreditGrants 权威确认活动额度已耗尽或已过期，否则一律返回 true 坚守桌面活动与排队通道，绝不误扣套餐额度。
func (p *Plugin) shouldUseDesktopCampaignMode(ctx context.Context, key string) bool {
	key = strings.TrimSpace(key)
	if key == "" {
		return false
	}
	now := time.Now()
	p.campaignMu.RLock()
	st, exists := p.campaignStates[key]
	p.campaignMu.RUnlock()

	if exists && st.confirmed && now.Sub(st.checkedAt) < campaignStateTTL {
		if !st.usable {
			return false
		}
		if st.maxExpireLocalUnix == 0 || now.Unix() < st.maxExpireLocalUnix {
			return true
		}
		// 已跨过缓存记录的到期秒数，立即穿透缓存向下发起实时复检，确认是否过期或已续领新活动包。
	}

	probeCtx, cancel := context.WithTimeout(ctx, campaignProbeTimeout)
	defer cancel()
	var grants creditGrantsSnapshot
	if err := p.readDashboardJSONWithContext(probeCtx, creditGrantsPath, key, &grants); err == nil && grants.Status == campaignStatusOK {
		return p.recordCampaignGrantSnapshot(key, &grants)
	}

	// 若探测因网络抖动或非生产测试环境未挂载 Dashboard 而失败：
	// 仅在此前已权威确认为耗尽/过期时保持正常套餐通道；其余情况一律坚守桌面活动+排队模式，防止偷跑付费订阅积分。
	if exists && st.confirmed && !st.usable {
		return false
	}
	return true
}

// confirmCampaignExhaustedOrExpired 在桌面通道遇到潜在配额拒绝时强制实时核验活动包余额：
// 仅当 ListMyCreditGrants 明确返回成功且确认所有活动包均已耗尽或过期时才返回 true 允许切换正常套餐通道。
func (p *Plugin) confirmCampaignExhaustedOrExpired(ctx context.Context, key string) bool {
	key = strings.TrimSpace(key)
	if key == "" || ctx.Err() != nil {
		return false
	}
	probeCtx, cancel := context.WithTimeout(ctx, campaignProbeTimeout)
	defer cancel()
	var grants creditGrantsSnapshot
	if err := p.readDashboardJSONWithContext(probeCtx, creditGrantsPath, key, &grants); err != nil || grants.Status != campaignStatusOK {
		return false
	}
	usable := p.recordCampaignGrantSnapshot(key, &grants)
	return !usable
}

func (p *Plugin) readDashboardJSONWithContext(ctx context.Context, path, key string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(p.authBase, "/")+path, strings.NewReader("{}"))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Connect-Protocol-Version", "1")
	resp, err := p.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return upstreamError(resp.StatusCode, "Step Plan dashboard"+path)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxLoginResponse+1))
	if err != nil || len(body) > maxLoginResponse || json.Unmarshal(body, out) != nil {
		return fmt.Errorf("invalid Step Plan dashboard response for %s", path)
	}
	return nil
}

var semverPattern = regexp.MustCompile(`^\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?$`)

// detectLocalStepCodeReleaseVersion 跨平台轻量读取本机已安装 StepCode 的 stepcode-release.json，未安装时回退默认基线版本。
func detectLocalStepCodeReleaseVersion() string {
	var roots []string
	roots = append(roots,
		`D:\Program Files\StepCode\resources`,
		`C:\Program Files\StepCode\resources`,
		`/Applications/StepCode.app/Contents/Resources`,
	)
	if localApp := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); localApp != "" {
		roots = append(roots, filepath.Join(localApp, "Programs", "StepCode", "resources"))
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		roots = append(roots,
			filepath.Join(home, "Applications", "StepCode.app", "Contents", "Resources"),
			filepath.Join(home, "Programs", "StepCode", "resources"),
		)
	}
	relSubPath := filepath.Join("server", "node_modules", "@step-harness", "web", "dist", "stepcode-release.json")
	for _, root := range roots {
		data, err := os.ReadFile(filepath.Join(root, relSubPath))
		if err != nil || len(data) == 0 || len(data) > 65536 {
			continue
		}
		var env struct {
			Version string `json:"version"`
			Channel string `json:"channel"`
		}
		if json.Unmarshal(data, &env) == nil {
			ver := normalizeDesktopSemver(env.Version)
			if ver != "" && (env.Channel == "" || env.Channel == "release") {
				return ver
			}
		}
	}
	return defaultStepDesktopVersion
}

func normalizeDesktopSemver(raw string) string {
	v := strings.TrimSpace(raw)
	v = strings.TrimPrefix(v, "v")
	if len(v) > 64 || !semverPattern.MatchString(v) {
		return ""
	}
	return v
}

// compareSemver 比较两个 x.y.z 版本号；a > b 返回 1，a < b 返回 -1，相等返回 0。
func compareSemver(a, b string) int {
	pa := parseCoreSemver(a)
	pb := parseCoreSemver(b)
	for i := range 3 {
		if pa[i] > pb[i] {
			return 1
		}
		if pa[i] < pb[i] {
			return -1
		}
	}
	return 0
}

func parseCoreSemver(v string) [3]int {
	var out [3]int
	core, _, _ := strings.Cut(strings.TrimPrefix(strings.TrimSpace(v), "v"), "-")
	parts := strings.Split(core, ".")
	for i := 0; i < len(parts) && i < 3; i++ {
		out[i], _ = strconv.Atoi(parts[i])
	}
	return out
}

func (p *Plugin) getDesktopVersion() string {
	p.verMu.RLock()
	ver := p.desktopVersion
	p.verMu.RUnlock()
	if ver == "" {
		return defaultStepDesktopVersion
	}
	return ver
}

func (p *Plugin) setDesktopVersionIfNewer(candidate string) {
	ver := normalizeDesktopSemver(candidate)
	if ver == "" {
		return
	}
	p.verMu.Lock()
	if p.desktopVersion == "" || compareSemver(ver, p.desktopVersion) >= 0 {
		p.desktopVersion = ver
	}
	p.verMu.Unlock()
}

// refreshDesktopVersionOnce 从阶跃官方公开 CDN 拉取最新桌面端发布清单并更新内存缓存。
func (p *Plugin) refreshDesktopVersionOnce(parent context.Context) error {
	feedURL := strings.TrimSpace(p.desktopFeedURL)
	if feedURL == "" {
		return nil
	}
	u, err := url.Parse(feedURL)
	if err != nil {
		return err
	}
	q := u.Query()
	q.Set("noCache", strconv.FormatInt(time.Now().UnixMilli(), 36))
	u.RawQuery = q.Encode()

	ctx, cancel := context.WithTimeout(parent, 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Cache-Control", "no-cache")

	resp, err := p.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("desktop manifest HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return err
	}
	var manifest struct {
		Product string `json:"product"`
		Version string `json:"version"`
	}
	if err := json.Unmarshal(body, &manifest); err != nil {
		return err
	}
	if manifest.Product != stepDesktopClientName {
		return fmt.Errorf("unexpected manifest product %q", manifest.Product)
	}
	ver := normalizeDesktopSemver(manifest.Version)
	if ver == "" {
		return fmt.Errorf("invalid manifest semver %q", manifest.Version)
	}
	p.setDesktopVersionIfNewer(ver)
	return nil
}

// startDesktopVersionUpdater 后台启动非阻塞的桌面端版本同步协程，确保未安装客户端的环境也能实时保持最新版本。
func (p *Plugin) startDesktopVersionUpdater() {
	go func() {
		_ = p.refreshDesktopVersionOnce(p.ctx)
		ticker := time.NewTicker(desktopVersionRefreshInterval)
		defer ticker.Stop()
		for {
			select {
			case <-p.ctx.Done():
				return
			case <-ticker.C:
				_ = p.refreshDesktopVersionOnce(p.ctx)
			}
		}
	}()
}

// resolveStepQueueEndpoint 若请求发往阶跃官方网关，则返回对应的排队控制端点 <origin>/stepcode/v1/queue。
func (p *Plugin) resolveStepQueueEndpoint(apiBase string) string {
	if p.customQueueEndpoint != "" {
		return strings.TrimRight(p.customQueueEndpoint, "/")
	}
	u, err := url.Parse(strings.TrimSpace(apiBase))
	if err != nil || u == nil {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if u.Scheme == "https" && (host == "api.stepfun.com" || host == "api.stepfun.ai") {
		return "https://" + u.Host + "/stepcode/v1/queue"
	}
	return ""
}

// doCompletionWithStepQueue 对齐 StepCode 客户端 queuedFetch 状态机：高峰期收到 429 waiting 时自动轮询保号排队，取消时自动退队。
func (p *Plugin) doCompletionWithStepQueue(
	ctx context.Context,
	endpointURL string,
	baseHeaders http.Header,
	body []byte,
	queueEndpoint string,
) (*http.Response, error) {
	queueID := newRandomUUID()
	sendOnce := func() (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointURL, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		for k, vals := range baseHeaders {
			for _, v := range vals {
				req.Header.Add(k, v)
			}
		}
		if queueEndpoint != "" && queueID != "" {
			req.Header.Set(queueIDHeader, queueID)
		}
		return p.client.Do(req)
	}

	resp, err := sendOnce()
	if err != nil {
		return nil, pluginabi.NewError("upstream_transport", "Unable to reach Step Plan model endpoint: "+err.Error(), http.StatusBadGateway)
	}
	if queueEndpoint == "" || queueID == "" {
		return resp, nil
	}

	state := readQueueResponseState(resp)
	if state == "closed" {
		reason := strings.TrimSpace(resp.Header.Get(queueReasonHeader))
		_ = resp.Body.Close()
		return nil, queueClosedError(reason)
	}
	if state != "waiting" {
		return resp, nil
	}

	pollDelay := parseQueuePollDelay(resp.Header.Get(retryAfterMsHeader))
	_ = resp.Body.Close()

	controlHeaders := make(http.Header)
	for k, vals := range baseHeaders {
		low := strings.ToLower(k)
		if low == "content-type" || low == "content-length" || low == "accept" {
			continue
		}
		for _, v := range vals {
			controlHeaders.Add(k, v)
		}
	}
	controlHeaders.Set("Accept", "application/json")
	controlHeaders.Set(queueIDHeader, queueID)

	leaveQueue := func() {
		cctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		creq, err := http.NewRequestWithContext(cctx, http.MethodPost, queueEndpoint+"/cancel", nil)
		if err != nil {
			return
		}
		creq.Header = controlHeaders.Clone()
		if cresp, err := p.client.Do(creq); err == nil && cresp != nil {
			_ = cresp.Body.Close()
		}
	}

	deadline := time.Now().Add(maxQueueWaitDuration)
	lastSuccess := time.Now()
	failures := 0
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			leaveQueue()
			return nil, queueClosedError("max_wait_exceeded")
		}
		waitDur := min(pollDelay, remaining)
		timer := time.NewTimer(waitDur)
		select {
		case <-ctx.Done():
			timer.Stop()
			leaveQueue()
			return nil, ctx.Err()
		case <-timer.C:
		}

		qStatus, qReason, nextDelay, authResp, fatalPollErr, pollErr := p.pollStepQueueOnce(ctx, queueEndpoint, controlHeaders, pollDelay)
		if authResp != nil {
			return authResp, nil
		}
		if fatalPollErr != nil {
			leaveQueue()
			return nil, fatalPollErr
		}
		if pollErr != nil {
			if ctx.Err() != nil {
				leaveQueue()
				return nil, ctx.Err()
			}
			if time.Since(lastSuccess) < queuePollFailureBudget {
				shift := min(failures, 3)
				pollDelay = min(firstQueuePollBackoff<<shift, maxQueuePollBackoff)
				failures++
				continue
			}
			// 连续轮询探测网络波动超过 30 秒容忍预算时，按官方 StepCode 逻辑尝试带原 queueId 放行重发一次。
			qStatus = "ready"
		} else {
			lastSuccess = time.Now()
			failures = 0
			pollDelay = nextDelay
		}

		switch qStatus {
		case "closed":
			return nil, queueClosedError(qReason)
		case "waiting":
			continue
		case "ready":
			retryResp, retryErr := sendOnce()
			if retryErr != nil {
				if ctx.Err() == nil {
					leaveQueue()
				}
				return nil, pluginabi.NewError("upstream_transport", "Unable to reach Step Plan model endpoint: "+retryErr.Error(), http.StatusBadGateway)
			}
			retryState := readQueueResponseState(retryResp)
			if retryState == "closed" {
				reason := strings.TrimSpace(retryResp.Header.Get(queueReasonHeader))
				_ = retryResp.Body.Close()
				return nil, queueClosedError(reason)
			}
			if retryState == "waiting" {
				lastSuccess = time.Now()
				pollDelay = parseQueuePollDelay(retryResp.Header.Get(retryAfterMsHeader))
				_ = retryResp.Body.Close()
				continue
			}
			return retryResp, nil
		}
	}
}

func (p *Plugin) pollStepQueueOnce(
	ctx context.Context,
	queueEndpoint string,
	headers http.Header,
	fallbackDelay time.Duration,
) (state, closedReason string, nextDelay time.Duration, passthroughResp *http.Response, fatalErr *pluginabi.Error, retryableErr error) {
	pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(pctx, http.MethodGet, queueEndpoint, nil)
	if err != nil {
		return "", "", fallbackDelay, nil, nil, err
	}
	req.Header = headers.Clone()
	resp, err := p.client.Do(req)
	if err != nil {
		return "", "", fallbackDelay, nil, nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return "", "", fallbackDelay, resp, nil, nil
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return "closed", "", fallbackDelay, nil, nil, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// 对齐官方 queuedFetch：429 与 5xx 视为可恢复轮询抖动；其余 4xx 视为队列控制异常退出。
		if resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode < 500 {
			return "", "", fallbackDelay, nil, queueClosedError(""), nil
		}
		return "", "", fallbackDelay, nil, nil, fmt.Errorf("queue poll HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8192))
	if err != nil {
		return "", "", fallbackDelay, nil, nil, err
	}
	var payload struct {
		State        string `json:"state"`
		Reason       string `json:"reason"`
		RetryAfterMs int64  `json:"retry_after_ms"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return "", "", fallbackDelay, nil, nil, err
	}
	st := strings.ToLower(strings.TrimSpace(payload.State))
	if st != "waiting" && st != "ready" && st != "closed" {
		return "", "", fallbackDelay, nil, nil, fmt.Errorf("unexpected queue state %q", payload.State)
	}
	delay := fallbackDelay
	if payload.RetryAfterMs > 0 {
		delay = min(time.Duration(payload.RetryAfterMs)*time.Millisecond, maxQueuePollInterval)
	}
	return st, strings.TrimSpace(payload.Reason), delay, nil, nil, nil
}

func readQueueResponseState(resp *http.Response) string {
	if resp == nil || resp.StatusCode != http.StatusTooManyRequests {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(resp.Header.Get(queueStateHeader)))
}

func parseQueuePollDelay(rawMs string) time.Duration {
	ms, err := strconv.ParseInt(strings.TrimSpace(rawMs), 10, 64)
	if err != nil || ms <= 0 {
		return defaultQueuePollInterval
	}
	d := time.Duration(ms) * time.Millisecond
	if d > maxQueuePollInterval {
		return maxQueuePollInterval
	}
	return d
}

func queueClosedError(reason string) *pluginabi.Error {
	msg := "Step Plan request queue closed; please retry"
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "queue_full":
		msg = "Step Plan request queue is full (queue_full)"
	case "user_limit":
		msg = "Too many Step Plan requests waiting in queue (user_limit)"
	case "max_wait_exceeded":
		msg = "Step Plan request waited in queue too long (max_wait_exceeded)"
	}
	errObj := pluginabi.NewError("queue_closed", msg, http.StatusTooManyRequests)
	errObj.Retryable = true
	return errObj
}
