package stepplan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	Status int `json:"status"`
	Total  *struct {
		Total    json.Number `json:"credit_total"`
		Residual json.Number `json:"credit_residual"`
	} `json:"total"`
	Grants []struct {
		Status   int         `json:"status"`
		Total    json.Number `json:"credit_total"`
		Residual json.Number `json:"credit_residual"`
		ExpireAt json.Number `json:"expire_at"`
	} `json:"grants"`
}

func (p *Plugin) readPlanJSON(path, key string, out any) error {
	ctx, cancel := context.WithTimeout(p.ctx, 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.apiBase+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Accept", "application/json")
	resp, err := p.client.Do(req)
	if err != nil {
		return pluginabi.NewError("upstream_transport", "Unable to reach Step Plan"+path, http.StatusBadGateway)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return upstreamError(resp.StatusCode, "Step Plan"+path)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxLoginResponse+1))
	if err != nil || len(body) > maxLoginResponse || json.Unmarshal(body, out) != nil {
		return fmt.Errorf("invalid Step Plan response for %s", path)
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
		return pluginabi.NewError("upstream_transport", "Unable to reach Step Plan dashboard"+path, http.StatusBadGateway)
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
	if snapshot.Total != nil {
		tVal, errT := strconv.ParseInt(snapshot.Total.Total.String(), 10, 64)
		rVal, errR := strconv.ParseInt(snapshot.Total.Residual.String(), 10, 64)
		if errT != nil || errR != nil {
			return empty, false
		}
		total, remaining = tVal, rVal
	}
	if total <= 0 || remaining < 0 {
		return empty, false
	}
	windowDays := 7
	resetTime := ""
	desc := fmt.Sprintf("剩余 %d / %d 积分", remaining, total)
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
		RemainingFraction: min(float64(remaining)/float64(total), 1),
		ResetTime:         resetTime,
		Description:       desc,
	}, true
}

func bucketWindowLabel(bucketType string) string {
	switch bucketType {
	case "subscription":
		return "月度订阅额度"
	case "campaign":
		return "活动额度（7天）"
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
		snapshot usageSnapshot
		grants   creditGrantsSnapshot
		balance  *accountBalanceSnapshot
		errUsage error
		errGrant error
		wg       sync.WaitGroup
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
		wg.Add(1)
		go func() {
			defer wg.Done()
			balance, _ = p.fetchAccountBalance(cacheKey, req.Host.AuthDir, req.AuthID, initialSess)
		}()
	}
	wg.Wait()

	if !hasInitialSess && errUsage == nil && snapshot.Account.ID != "" {
		if localSess, ok := p.discoverLocalDashboardSession(snapshot.Account.ID, req.Host.AuthDir); ok {
			balance, _ = p.fetchAccountBalance(cacheKey, req.Host.AuthDir, req.AuthID, localSess)
		}
	}

	var group pluginapi.QuotaGroup
	hasCampaign := false
	if errGrant == nil {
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
			row := pluginapi.QuotaBucket{
				Window:            bucketWindowLabel(bucket.Type),
				RemainingFraction: min(float64(remaining)/float64(total), 1),
				Description:       fmt.Sprintf("剩余 %d / %d 积分", remaining, total),
			}
			if bucket.ResetsAt > 0 {
				row.ResetTime = time.UnixMilli(bucket.ResetsAt).UTC().Format(time.RFC3339)
			}
			if bucket.ExpiresAt > 0 {
				row.Description += " · 到期 " + time.UnixMilli(bucket.ExpiresAt).In(cstZone).Format("2006-01-02")
			}
			group.Buckets = append(group.Buckets, row)
		}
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
	if snapshot.Plan.Subscription != nil && snapshot.Plan.Subscription.ExpiresAt > 0 {
		expStr := time.UnixMilli(snapshot.Plan.Subscription.ExpiresAt).In(cstZone).Format("2006-01-02 15:04")
		prefix := "套餐有效期至 "
		if strings.Contains(strings.ToLower(snapshot.Plan.Name), "plus") {
			prefix = "Plus 有效期至 "
		}
		out.Summary = append(out.Summary, pluginapi.QuotaMetric{
			Key:    "plan_expiry",
			Label:  prefix + expStr,
			Value:  100,
			Unit:   "%",
			Format: "number",
		})
	}
	return out, nil
}
