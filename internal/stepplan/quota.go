package stepplan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/wenbaolu6666-design/cpa-plugin-step-plan/internal/pluginabi"
	"github.com/wenbaolu6666-design/cpa-plugin-step-plan/internal/pluginapi"
)

const (
	creditGrantsPath     = "/api/step.openapi.devcenter.Dashboard/ListMyCreditGrants"
	campaignStatusOK     = 1
	grantStatusActive    = 2
	grantStatusExhausted = 3
)

// cstZone 固定使用北京时间（UTC+8）格式化国内 Step Plan 到期日期，避免跨零点产生日期偏移且不依赖宿主机 tzdata。
var cstZone = time.FixedZone("CST", 8*3600)

type usageSnapshot struct {
	Account struct {
		ID string `json:"id"`
	} `json:"account"`
	Plan struct {
		Name         string `json:"name"`
		Subscription *struct {
			ExpiresAt int64 `json:"expires_at_ms"`
		} `json:"subscription"`
	} `json:"plan"`
	Quota struct {
		Windows []struct {
			ID          string   `json:"id"`
			Limited     bool     `json:"limited"`
			UsedPercent *float64 `json:"used_percent"`
			ResetsAt    int64    `json:"resets_at_ms"`
		} `json:"windows"`
		Buckets []struct {
			Type      string      `json:"type"`
			Total     json.Number `json:"total"`
			Remaining json.Number `json:"remaining"`
			ResetsAt  int64       `json:"resets_at_ms"`
			ExpiresAt int64       `json:"expires_at_ms"`
		} `json:"credit_buckets"`
	} `json:"quota"`
}

type creditGrantsSnapshot struct {
	Status     int         `json:"status"`
	ServerTime json.Number `json:"server_time"`
	Total      *struct {
		Total    json.Number `json:"credit_total"`
		Used     json.Number `json:"credit_used"`
		Residual json.Number `json:"credit_residual"`
	} `json:"total"`
	Grants []struct {
		Status    int         `json:"status"`
		Total     json.Number `json:"credit_total"`
		Residual  json.Number `json:"credit_residual"`
		ExpireAt  json.Number `json:"expire_at"`
		UsableNow *bool       `json:"usable_now"`
	} `json:"grants"`
}

// hasActiveUsableGrant 严格按「未耗尽且未过期」判定是否存在可用活动赠送包，并返回换算到本地时钟的最晚到期秒数。
func hasActiveUsableGrant(snapshot *creditGrantsSnapshot, localNowUnix int64) (usable bool, maxExpireLocalUnix int64) {
	if snapshot == nil || snapshot.Status != campaignStatusOK {
		return false, 0
	}
	if snapshot.Total != nil {
		if totalRes, err := strconv.ParseInt(strings.TrimSpace(snapshot.Total.Residual.String()), 10, 64); err == nil && totalRes <= 0 {
			return false, 0
		}
	}
	refUnix := localNowUnix
	if srvSec, err := strconv.ParseInt(strings.TrimSpace(snapshot.ServerTime.String()), 10, 64); err == nil && srvSec > 0 {
		refUnix = srvSec
	}
	var maxExpireSrvUnix int64
	for _, grant := range snapshot.Grants {
		if grant.Status != grantStatusActive {
			continue
		}
		res, err := strconv.ParseInt(strings.TrimSpace(grant.Residual.String()), 10, 64)
		if err != nil || res <= 0 {
			continue
		}
		exp, _ := strconv.ParseInt(strings.TrimSpace(grant.ExpireAt.String()), 10, 64)
		if exp > 0 && exp <= refUnix {
			continue
		}
		usable = true
		if exp > maxExpireSrvUnix {
			maxExpireSrvUnix = exp
		}
	}
	if usable && maxExpireSrvUnix > 0 {
		maxExpireLocalUnix = localNowUnix + (maxExpireSrvUnix - refUnix)
	}
	return usable, maxExpireLocalUnix
}

// deskCostEnvelope 对应自定义专属网关 /desk/v2/open/cost 返回的预算池与用量汇总结构。
type deskCostEnvelope struct {
	Code int    `json:"code"`
	Msg  string `json:"msg"`
	Data *struct {
		Usages []struct {
			ChannelName string      `json:"channel_name"`
			ResetCycle  string      `json:"reset_cycle"`
			PeriodKey   string      `json:"period_key"`
			Used        json.Number `json:"used"`
			Total       json.Number `json:"total"`
			Unlimited   bool        `json:"unlimited"`
			Currency    string      `json:"cost_currency"`
			TotalCalls  int64       `json:"total_calls"`
			TotalTokens int64       `json:"total_tokens"`
		} `json:"usages"`
		UsageSummary *struct {
			ResetCycle  string      `json:"reset_cycle"`
			PeriodKey   string      `json:"period_key"`
			Used        json.Number `json:"used"`
			Total       json.Number `json:"total"`
			Unlimited   bool        `json:"unlimited"`
			Currency    string      `json:"cost_currency"`
			TotalCalls  int64       `json:"total_calls"`
			TotalTokens int64       `json:"total_tokens"`
		} `json:"usage_summary"`
		BudgetPools []struct {
			PoolName         string      `json:"pool_name"`
			BindingEnabled   bool        `json:"binding_enabled"`
			TotalQuota       json.Number `json:"total_quota"`
			BindingLimit     json.Number `json:"binding_quota_limit"`
			BindingUnlimited bool        `json:"binding_unlimited"`
			RemainingQuota   json.Number `json:"remaining_quota"`
			Used             json.Number `json:"used"`
			Currency         string      `json:"cost_currency"`
			ResetCycle       string      `json:"reset_cycle"`
			PeriodKey        string      `json:"period_key"`
			TotalCalls       int64       `json:"total_calls"`
			TotalTokens      int64       `json:"total_tokens"`
		} `json:"budget_pool_usages"`
	} `json:"data"`
}

func (p *Plugin) readPlanJSON(path, key string, out any) error {
	return p.readURLJSON(strings.TrimRight(p.apiBase, "/")+path, key, out)
}

// readURLJSON 向指定完整 URL 发起带 Bearer 凭据的 GET JSON 请求。
func (p *Plugin) readURLJSON(fullURL, key string, out any) error {
	ctx, cancel := context.WithTimeout(p.ctx, 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fullURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Accept", "application/json")
	resp, err := p.client.Do(req)
	if err != nil {
		return pluginabi.NewError("upstream_transport", "Unable to reach Step Plan endpoint: "+err.Error(), http.StatusBadGateway)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return upstreamErrorFromResponse(resp, "Step Plan request")
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxLoginResponse+1))
	if err != nil || len(body) > maxLoginResponse || json.Unmarshal(body, out) != nil {
		return fmt.Errorf("invalid Step Plan JSON response")
	}
	return nil
}

// readDashboardJSON 请求阶跃开放平台 Connect-RPC 接口，用于拉取账号活动赠送额度。
func (p *Plugin) readDashboardJSON(path, key string, out any) error {
	ctx, cancel := context.WithTimeout(p.ctx, 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.authBase+path, strings.NewReader("{}"))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Connect-Protocol-Version", "1")
	resp, err := p.client.Do(req)
	if err != nil {
		return pluginabi.NewError("upstream_transport", "Unable to reach Step Plan dashboard"+path+": "+err.Error(), http.StatusBadGateway)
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

// parseCampaignBucket 对齐 StepCode 客户端逻辑：筛选生效中或期内已耗尽（status 2/3）的活动赠送包并汇总剩余比例与最晚到期日。
func parseCampaignBucket(snapshot *creditGrantsSnapshot) (pluginapi.QuotaBucket, bool) {
	var empty pluginapi.QuotaBucket
	if snapshot == nil || snapshot.Status != campaignStatusOK {
		return empty, false
	}
	var (
		validCount   int
		maxExpireSec int64
		sumTotal     int64
		sumRemaining int64
	)
	for _, grant := range snapshot.Grants {
		if grant.Status != grantStatusActive && grant.Status != grantStatusExhausted {
			continue
		}
		validCount++
		if exp, err := strconv.ParseInt(grant.ExpireAt.String(), 10, 64); err == nil && exp > maxExpireSec {
			maxExpireSec = exp
		}
		if gt, err := strconv.ParseInt(grant.Total.String(), 10, 64); err == nil && gt > 0 {
			sumTotal += gt
		}
		if gr, err := strconv.ParseInt(grant.Residual.String(), 10, 64); err == nil && gr >= 0 {
			sumRemaining += gr
		}
	}
	if validCount == 0 {
		return empty, false
	}
	total, remaining := sumTotal, sumRemaining
	var explicitUsed int64 = -1
	if snapshot.Total != nil {
		tVal, errT := strconv.ParseInt(snapshot.Total.Total.String(), 10, 64)
		rVal, errR := strconv.ParseInt(snapshot.Total.Residual.String(), 10, 64)
		if errT != nil || errR != nil {
			return empty, false
		}
		total, remaining = tVal, rVal
		if uVal, errU := strconv.ParseInt(strings.TrimSpace(snapshot.Total.Used.String()), 10, 64); errU == nil && uVal >= 0 {
			explicitUsed = uVal
		}
	}
	if total <= 0 || remaining < 0 {
		return empty, false
	}
	used := max(total-remaining, 0)
	if explicitUsed >= 0 {
		used = explicitUsed
	}
	windowDays := 7
	resetTime := ""
	desc := fmt.Sprintf("已用 %s · 剩余 %s / %s 积分", formatCredits(used), formatRemainingCredits(remaining, total), formatCredits(total))
	if maxExpireSec > 0 {
		if remSec := maxExpireSec - time.Now().Unix(); remSec > 7*86400 {
			days := int((remSec + 86399) / 86400)
			if days > 365 {
				days = 365
			}
			windowDays = days
		}
		resetTime = time.Unix(maxExpireSec, 0).UTC().Format(time.RFC3339)
		desc += " · 到期 " + time.Unix(maxExpireSec, 0).In(cstZone).Format("2006-01-02")
	}
	return pluginapi.QuotaBucket{
		Window:            fmt.Sprintf("活动额度（%d天）", windowDays),
		RemainingFraction: clampQuotaFraction(float64(remaining), float64(total), used > 0),
		ResetTime:         resetTime,
		Description:       desc,
	}, true
}

func bucketWindowLabel(bucketType string) string {
	lower := strings.ToLower(strings.TrimSpace(bucketType))
	switch {
	case lower == "subscription":
		return "月度订阅额度"
	case lower == "campaign":
		return "活动额度（7天）"
	case strings.Contains(lower, "deepseek"):
		return "DeepSeek 专项配额"
	default:
		return "加油包"
	}
}

func (p *Plugin) quotaForAuth(raw []byte) (pluginapi.QuotaFetchResponse, error) {
	var req pluginapi.QuotaFetchRequest
	var out pluginapi.QuotaFetchResponse
	if err := json.Unmarshal(raw, &req); err != nil {
		return out, err
	}
	key := readKey(req.StorageJSON, req.Metadata)
	if !requirePlanCredential(req.Provider, key) {
		return out, pluginabi.NewError("unauthorized", "A Step Plan OAuth credential is required", http.StatusUnauthorized)
	}
	opts := p.resolveCredentialOptions(req.StorageJSON, req.Metadata)
	if opts.QuotaURL != "" {
		return p.quotaForCustomDesk(opts, key)
	}
	_ = p.ensureResearchCredentialSynced()

	cacheKey := strings.TrimSpace(req.AuthID)
	if cacheKey == "" {
		cacheKey = key
	}
	initialSess, hasInitialSess := p.getCachedSession(cacheKey)
	if !hasInitialSess {
		if storedSess, ok := readStoredDashboardSession(req.StorageJSON, req.Metadata); ok {
			initialSess = storedSess
			hasInitialSess = true
		}
	}

	var (
		snapshot   usageSnapshot
		grants     creditGrantsSnapshot
		balance    *accountBalanceSnapshot
		rateLimits *stepPlanRateLimitSnapshot
		errUsage   error
		errGrant   error
		wg         sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		errUsage = p.readPlanJSON("/usage", key, &snapshot)
	}()
	go func() {
		defer wg.Done()
		errGrant = p.readDashboardJSON(creditGrantsPath, key, &grants)
	}()
	if hasInitialSess {
		wg.Add(2)
		go func() {
			defer wg.Done()
			balance, _ = p.fetchAccountBalance(cacheKey, req.Host.AuthDir, req.AuthID, initialSess)
		}()
		go func() {
			defer wg.Done()
			rateLimits, _ = p.fetchStepPlanRateLimits(cacheKey, req.Host.AuthDir, req.AuthID, initialSess)
		}()
	}
	wg.Wait()

	if !hasInitialSess && errUsage == nil && snapshot.Account.ID != "" {
		if localSess, ok := p.discoverLocalDashboardSession(snapshot.Account.ID, req.Host.AuthDir); ok {
			var dashWG sync.WaitGroup
			dashWG.Add(2)
			go func() {
				defer dashWG.Done()
				balance, _ = p.fetchAccountBalance(cacheKey, req.Host.AuthDir, req.AuthID, localSess)
			}()
			go func() {
				defer dashWG.Done()
				rateLimits, _ = p.fetchStepPlanRateLimits(cacheKey, req.Host.AuthDir, req.AuthID, localSess)
			}()
			dashWG.Wait()
		}
	}

	var group pluginapi.QuotaGroup
	hasCampaign := false
	hasDeepSeekBucket := false
	if errGrant == nil {
		p.recordCampaignGrantSnapshot(key, &grants)
		if row, ok := parseCampaignBucket(&grants); ok {
			group.Buckets = append(group.Buckets, row)
			hasCampaign = true
		}
	}
	if errUsage != nil {
		var abiErr *pluginabi.Error
		if (errors.As(errUsage, &abiErr) && abiErr.StatusCode() == http.StatusUnauthorized) || !hasCampaign {
			return out, errUsage
		}
	} else {
		planExpStr := ""
		if snapshot.Plan.Subscription != nil && snapshot.Plan.Subscription.ExpiresAt > 0 {
			planExpStr = time.UnixMilli(snapshot.Plan.Subscription.ExpiresAt).In(cstZone).Format("2006-01-02 15:04")
		}
		for _, w := range snapshot.Quota.Windows {
			if !w.Limited || w.UsedPercent == nil {
				continue
			}
			wLabel := ""
			switch w.ID {
			case "five_hour":
				wLabel = "5 小时限额"
			case "weekly":
				wLabel = "周限额"
			default:
				continue
			}
			remFrac := max(0, min(1, (100.0-*w.UsedPercent)/100.0))
			row := pluginapi.QuotaBucket{
				Window:            wLabel,
				RemainingFraction: remFrac,
			}
			if w.ResetsAt > 0 {
				row.ResetTime = time.UnixMilli(w.ResetsAt).UTC().Format(time.RFC3339)
			}
			group.Buckets = append(group.Buckets, row)
		}
		for _, bucket := range snapshot.Quota.Buckets {
			if bucket.Type == "campaign" && hasCampaign {
				continue
			}
			total, errTotal := strconv.ParseInt(bucket.Total.String(), 10, 64)
			remaining, errRemaining := strconv.ParseInt(bucket.Remaining.String(), 10, 64)
			if errTotal != nil || errRemaining != nil || total <= 0 || remaining < 0 {
				continue
			}
			used := max(total-remaining, 0)
			label := bucketWindowLabel(bucket.Type)
			if strings.Contains(strings.ToLower(bucket.Type), "deepseek") {
				hasDeepSeekBucket = true
			}
			row := pluginapi.QuotaBucket{
				Window:            label,
				RemainingFraction: clampQuotaFraction(float64(remaining), float64(total), used > 0),
				Description:       fmt.Sprintf("已用 %s · 剩余 %s / %s 积分", formatCredits(used), formatRemainingCredits(remaining, total), formatCredits(total)),
			}
			if bucket.ResetsAt > 0 {
				row.ResetTime = time.UnixMilli(bucket.ResetsAt).UTC().Format(time.RFC3339)
			}
			if bucket.Type == "subscription" && planExpStr != "" {
				row.Description += " · 有效期至 " + planExpStr
			} else if bucket.ExpiresAt > 0 {
				row.Description += " · 到期 " + time.UnixMilli(bucket.ExpiresAt).In(cstZone).Format("2006-01-02")
			}
			group.Buckets = append(group.Buckets, row)
		}
		if !hasDeepSeekBucket && rateLimits != nil {
			group.Buckets = append(group.Buckets, parseModelPoolRateLimitBuckets(rateLimits)...)
			hasDeepSeekBucket = true
		}
	}
	if !hasDeepSeekBucket && rateLimits != nil {
		group.Buckets = append(group.Buckets, parseModelPoolRateLimitBuckets(rateLimits)...)
	}
	if len(group.Buckets) == 0 {
		return out, fmt.Errorf("Step Plan did not report a credit bucket")
	}
	out.Groups = []pluginapi.QuotaGroup{group}
	if snapshot.Plan.Name != "" {
		out.Subscription = &pluginapi.QuotaSubscription{Plan: snapshot.Plan.Name}
	}
	if balance != nil {
		if bYuan, ok := parseCentsToYuan(balance.Balance); ok {
			out.Summary = append(out.Summary, pluginapi.QuotaMetric{
				Key:      "platform_balance",
				Label:    "开放平台现金余额",
				Value:    bYuan,
				Format:   "currency",
				Currency: "CNY",
			})
		}
		if cYuan, ok := parseCentsToYuan(balance.CostTotal); ok {
			out.Summary = append(out.Summary, pluginapi.QuotaMetric{
				Key:      "cost_total",
				Label:    "累计消费",
				Value:    cYuan,
				Format:   "currency",
				Currency: "CNY",
			})
		}
	}
	return out, nil
}

// parseModelPoolRateLimitBuckets 将 QueryStepPlanRateLimit 返回的模型子池限额（如 DeepSeek 10% 月度上限）转换为标准配额条。
func parseModelPoolRateLimitBuckets(snapshot *stepPlanRateLimitSnapshot) []pluginapi.QuotaBucket {
	if snapshot == nil || snapshot.Status != campaignStatusOK || len(snapshot.ModelPoolRateLimits) == 0 {
		return nil
	}
	buckets := make([]pluginapi.QuotaBucket, 0, len(snapshot.ModelPoolRateLimits))
	for _, pool := range snapshot.ModelPoolRateLimits {
		poolKey := strings.ToLower(strings.TrimSpace(pool.PoolKey))
		if poolKey == "" {
			continue
		}
		limit, errLimit := strconv.ParseInt(strings.TrimSpace(pool.Limit.String()), 10, 64)
		used, errUsed := strconv.ParseInt(strings.TrimSpace(pool.Used.String()), 10, 64)
		remaining, errRem := strconv.ParseInt(strings.TrimSpace(pool.Remaining.String()), 10, 64)
		if errLimit != nil || limit <= 0 {
			continue
		}
		if errUsed != nil || used < 0 {
			if errRem == nil && remaining >= 0 {
				used = max(limit-remaining, 0)
			} else {
				used = 0
			}
		}
		if errRem != nil || remaining < 0 {
			remaining = max(limit-used, 0)
		}
		frac := clampQuotaFraction(float64(remaining), float64(limit), used > 0)
		if pool.LeftRate != nil && remaining == 0 && limit == 0 {
			frac = max(0, min(1, *pool.LeftRate))
		}
		displayName := poolKey
		ruleSuffix := ""
		windowWord := "月度额度"
		switch strings.ToLower(strings.TrimSpace(pool.Window)) {
		case "week", "weekly":
			windowWord = "周额度"
		case "day", "daily":
			windowWord = "每日额度"
		}
		if poolKey == "deepseek" {
			displayName = "DeepSeek"
			// 避开“月度/month/30d”等窗口触发词，使 ECPA 仅渲染进度条而不挂出混计全账号的三张统计小卡片。
			windowWord = "专项配额"
			ruleSuffix = "（高峰 2x / 低谷 1x）"
		}
		desc := fmt.Sprintf("已用 %s · 剩余 %s / %s 积分", formatCredits(used), formatRemainingCredits(remaining, limit), formatCredits(limit))
		resetRFC := ""
		if resetSec, err := strconv.ParseInt(strings.TrimSpace(pool.ResetTime.String()), 10, 64); err == nil && resetSec > 0 {
			resetRFC = time.Unix(resetSec, 0).UTC().Format(time.RFC3339)
			desc += " · 重置 " + time.Unix(resetSec, 0).In(cstZone).Format("2006-01-02 15:04")
		}
		desc += ruleSuffix
		buckets = append(buckets, pluginapi.QuotaBucket{
			Window:            displayName + " " + windowWord,
			RemainingFraction: frac,
			ResetTime:         resetRFC,
			Description:       desc,
		})
	}
	return buckets
}

// quotaForCustomDesk 查询并解析独立科研凭据的预算池额度。
func (p *Plugin) quotaForCustomDesk(opts credentialOptions, key string) (pluginapi.QuotaFetchResponse, error) {
	var out pluginapi.QuotaFetchResponse
	bucket, displayPlan, err := p.fetchCustomDeskBucket(opts.QuotaURL, key, opts.ExpiresAt)
	if err != nil {
		return out, err
	}
	out.Groups = []pluginapi.QuotaGroup{{Buckets: []pluginapi.QuotaBucket{bucket}}}
	out.Subscription = &pluginapi.QuotaSubscription{Plan: displayPlan}
	return out, nil
}

// fetchCustomDeskBucket 请求并构造科研专属预算池的进度条桶与套餐显示名。
func (p *Plugin) fetchCustomDeskBucket(quotaURL, key string, expiresAt time.Time) (pluginapi.QuotaBucket, string, error) {
	var (
		empty    pluginapi.QuotaBucket
		envelope deskCostEnvelope
	)
	if err := p.readURLJSON(quotaURL, key, &envelope); err != nil {
		return empty, "", err
	}
	if (envelope.Code != 0 && envelope.Code != http.StatusOK) || envelope.Data == nil {
		msg := strings.TrimSpace(envelope.Msg)
		if msg == "" {
			msg = "missing quota data"
		}
		return empty, "", fmt.Errorf("Step Plan quota response invalid: %s", msg)
	}

	var (
		planName      string
		resetCycle    string
		periodKey     string
		currency      = "CNY"
		unlimited     bool
		total         float64
		used          float64
		poolRemaining = -1.0
		hasQuota      bool
		totalCalls    int64
		totalTokens   int64
	)

	if s := envelope.Data.UsageSummary; s != nil {
		unlimited = s.Unlimited
		resetCycle = strings.TrimSpace(s.ResetCycle)
		periodKey = strings.TrimSpace(s.PeriodKey)
		if cur := strings.TrimSpace(s.Currency); cur != "" {
			currency = strings.ToUpper(cur)
		}
		used, _ = strconv.ParseFloat(strings.TrimSpace(s.Used.String()), 64)
		if tVal, err := strconv.ParseFloat(strings.TrimSpace(s.Total.String()), 64); err == nil && tVal > 0 {
			total = tVal
			hasQuota = true
		}
		totalCalls = s.TotalCalls
		totalTokens = s.TotalTokens
	}

	for _, pool := range envelope.Data.BudgetPools {
		if !pool.BindingEnabled && len(envelope.Data.BudgetPools) > 1 {
			continue
		}
		if name := strings.TrimSpace(pool.PoolName); name != "" && planName == "" {
			planName = name
		}
		if !hasQuota && !unlimited {
			if pool.BindingUnlimited {
				unlimited = true
			} else if bVal, err := strconv.ParseFloat(strings.TrimSpace(pool.BindingLimit.String()), 64); err == nil && bVal > 0 {
				total = bVal
				hasQuota = true
			} else if tVal, err := strconv.ParseFloat(strings.TrimSpace(pool.TotalQuota.String()), 64); err == nil && tVal > 0 {
				total = tVal
				hasQuota = true
			}
			if uVal, err := strconv.ParseFloat(strings.TrimSpace(pool.Used.String()), 64); err == nil && used == 0 {
				used = uVal
			}
		}
		if rVal, err := strconv.ParseFloat(strings.TrimSpace(pool.RemainingQuota.String()), 64); err == nil && rVal >= 0 {
			poolRemaining = rVal
		}
		if resetCycle == "" {
			resetCycle = strings.TrimSpace(pool.ResetCycle)
		}
		if periodKey == "" {
			periodKey = strings.TrimSpace(pool.PeriodKey)
		}
		if cur := strings.TrimSpace(pool.Currency); cur != "" && currency == "" {
			currency = strings.ToUpper(cur)
		}
		if totalCalls == 0 && pool.TotalCalls > 0 {
			totalCalls = pool.TotalCalls
		}
		if totalTokens == 0 && pool.TotalTokens > 0 {
			totalTokens = pool.TotalTokens
		}
		break
	}

	if len(envelope.Data.Usages) > 0 {
		if planName == "" {
			planName = strings.TrimSpace(envelope.Data.Usages[0].ChannelName)
		}
		if totalTokens == 0 && envelope.Data.Usages[0].TotalTokens > 0 {
			totalTokens = envelope.Data.Usages[0].TotalTokens
		}
	}
	if !unlimited && (!hasQuota || total <= 0) {
		return empty, "", fmt.Errorf("Step Plan custom quota did not report a valid limit")
	}
	if used < 0 {
		used = 0
	}

	windowLabel := deskQuotaWindowLabel(resetCycle, periodKey, expiresAt)
	resetTime, expiryDisplay := resolveDeskResetAndExpiry(expiresAt, periodKey)

	var bucket pluginapi.QuotaBucket
	if unlimited {
		desc := fmt.Sprintf("已用 %s（不限额）", formatCurrencyAmount(used, currency))
		if expiryDisplay != "" {
			desc += " · " + expiryDisplay
		}
		bucket = pluginapi.QuotaBucket{
			Window:            windowLabel,
			RemainingFraction: 1,
			ResetTime:         resetTime,
			Description:       desc,
		}
	} else {
		remaining := max(total-used, 0)
		if poolRemaining >= 0 && poolRemaining <= total {
			remaining = poolRemaining
		}
		usedSummary := fmt.Sprintf("已用 %s", formatCurrencyAmount(used, currency))
		if detailMeta := formatDeskUsageMeta(totalTokens, totalCalls); detailMeta != "" && (used > 0 || totalCalls > 0) {
			usedSummary += fmt.Sprintf("（%s）", detailMeta)
		}
		desc := fmt.Sprintf("%s · 剩余 %s / %s", usedSummary, formatRemainingCurrency(remaining, total, used > 0, currency), formatCurrencyAmount(total, currency))
		if expiryDisplay != "" {
			desc += " · " + expiryDisplay
		}
		if totalCalls == 0 && used == 0 {
			desc += " · 待首次调用激活"
		}
		bucket = pluginapi.QuotaBucket{
			Window:            windowLabel,
			RemainingFraction: clampQuotaFraction(remaining, total, used > 0),
			ResetTime:         resetTime,
			Description:       desc,
		}
	}

	displayPlan := "科研专属计划"
	if planName != "" {
		if strings.EqualFold(planName, "StepThesis") {
			displayPlan = "StepThesis 科研计划"
		} else {
			displayPlan = planName
		}
	}
	return bucket, displayPlan, nil
}

func deskQuotaWindowLabel(resetCycle, periodKey string, expiresAt time.Time) string {
	switch strings.ToLower(strings.TrimSpace(resetCycle)) {
	case "daily", "day":
		return "每日科研专属额度"
	case "weekly", "week":
		return "每周科研专属额度"
	case "monthly", "month":
		return "月度科研专属额度"
	default:
		if len(periodKey) == 10 && periodKey[4] == '-' && periodKey[7] == '-' {
			return "每日科研专属额度"
		}
		if len(periodKey) == 7 && periodKey[4] == '-' {
			return "月度科研专属额度"
		}
		// 对齐原版 ECPA 客户端 credentialWindowUsage.ts 窗口跨度匹配规则（如「（30天）」），
		// 既准确表达非按月循环重置的总额池属性，又让原版客户端直接渲染凭据详情页第 3 张三栏统计大卡片。
		spanDays := 30
		if !expiresAt.IsZero() {
			if remSec := expiresAt.Unix() - time.Now().Unix(); remSec > 0 {
				days := int((remSec + 86399) / 86400)
				if days < 1 {
					days = 1
				} else if days > 365 {
					days = 365
				}
				spanDays = days
			}
		}
		return fmt.Sprintf("科研专属额度（%d天）", spanDays)
	}
}

func resolveDeskResetAndExpiry(configuredExpiry time.Time, periodKey string) (resetRFC3339, expiryClause string) {
	if !configuredExpiry.IsZero() {
		inCST := configuredExpiry.In(cstZone)
		if inCST.Hour() == 0 && inCST.Minute() == 0 && inCST.Second() == 0 {
			return configuredExpiry.UTC().Format(time.RFC3339), "到期 " + inCST.Format("2006-01-02")
		}
		return configuredExpiry.UTC().Format(time.RFC3339), "有效期至 " + inCST.Format("2006-01-02 15:04")
	}
	// 当 period_key 形如 "2026-12" 时自动锚定到下月 1 日 00:00（UTC+8）。
	if len(periodKey) == 7 && periodKey[4] == '-' {
		if t, err := time.ParseInLocation("2006-01", periodKey, cstZone); err == nil {
			nextMonth := t.AddDate(0, 1, 0)
			return nextMonth.UTC().Format(time.RFC3339), "到期 " + nextMonth.Add(-time.Second).In(cstZone).Format("2006-01-02")
		}
	}
	return "", ""
}

// clampQuotaFraction 钳制剩余比例，避免产生实际扣减后仍被前端四舍五入显示为 100%，或仍有余额时被显示为 0%。
func clampQuotaFraction(remaining, total float64, hasUsed bool) float64 {
	if total <= 0 || remaining <= 0 {
		return 0
	}
	frac := min(max(remaining/total, 0), 1)
	if hasUsed && remaining < total && frac > 0.99 {
		return 0.99
	}
	if remaining > 0 && frac < 0.01 {
		return 0.01
	}
	return frac
}

// formatCredits 将大额积分格式化为易读的「亿 / 万」中文单位，小额积分保持精确整数。
func formatCredits(v int64) string {
	if v < 0 {
		v = 0
	}
	if v >= 100_000_000 {
		return trimTrailingFloatZeros(fmt.Sprintf("%.2f", float64(v)/1e8)) + "亿"
	}
	if v >= 10_000 {
		return trimTrailingFloatZeros(fmt.Sprintf("%.2f", float64(v)/1e4)) + "万"
	}
	return strconv.FormatInt(v, 10)
}

func formatRemainingCredits(remaining, total int64) string {
	if remaining <= 0 {
		return "0"
	}
	formatted := formatCredits(remaining)
	if remaining < total && formatted == formatCredits(total) {
		if remaining >= 100_000_000 {
			floored := math.Floor((float64(remaining)/1e8)*100) / 100
			return trimTrailingFloatZeros(fmt.Sprintf("%.2f", floored)) + "亿"
		}
		if remaining >= 10_000 {
			floored := math.Floor((float64(remaining)/1e4)*100) / 100
			return trimTrailingFloatZeros(fmt.Sprintf("%.2f", floored)) + "万"
		}
	}
	return formatted
}

func trimTrailingFloatZeros(s string) string {
	if !strings.Contains(s, ".") {
		return s
	}
	s = strings.TrimRight(s, "0")
	return strings.TrimRight(s, ".")
}

func formatDeskUsageMeta(tokens, calls int64) string {
	var parts []string
	if tokens > 0 {
		parts = append(parts, formatCompactTokenLabel(tokens))
	}
	if calls > 0 {
		parts = append(parts, fmt.Sprintf("%d 次", calls))
	}
	return strings.Join(parts, " · ")
}

func formatCompactTokenLabel(tokens int64) string {
	switch {
	case tokens >= 1_000_000_000:
		return trimTrailingFloatZeros(fmt.Sprintf("%.1f", float64(tokens)/1e9)) + "B tok"
	case tokens >= 1_000_000:
		return trimTrailingFloatZeros(fmt.Sprintf("%.1f", float64(tokens)/1e6)) + "M tok"
	case tokens >= 1_000:
		return trimTrailingFloatZeros(fmt.Sprintf("%.1f", float64(tokens)/1e3)) + "K tok"
	default:
		return fmt.Sprintf("%d tok", tokens)
	}
}

func formatRemainingCurrency(remaining, total float64, hasUsed bool, currency string) string {
	formatted := formatCurrencyAmount(remaining, currency)
	if hasUsed && remaining < total && formatted == formatCurrencyAmount(total, currency) && remaining >= 0.01 {
		floored := math.Floor(remaining*100) / 100
		if floored >= total {
			floored = max(total-0.01, 0)
		}
		return formatCurrencyAmount(floored, currency)
	}
	return formatted
}

func formatCurrencyAmount(val float64, currency string) string {
	switch strings.ToUpper(strings.TrimSpace(currency)) {
	case "CNY", "RMB", "":
		return fmt.Sprintf("¥%.2f", val)
	case "USD":
		return fmt.Sprintf("$%.2f", val)
	default:
		return fmt.Sprintf("%.2f %s", val, strings.ToUpper(strings.TrimSpace(currency)))
	}
}
