package stepplan

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/wenbaolu6666-design/cpa-plugin-step-plan/internal/pluginabi"
	"github.com/wenbaolu6666-design/cpa-plugin-step-plan/internal/pluginapi"
)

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
	var snapshot struct {
		Plan struct {
			Name string `json:"name"`
		} `json:"plan"`
		Quota struct {
			Buckets []struct {
				Type      string      `json:"type"`
				Total     json.Number `json:"total"`
				Remaining json.Number `json:"remaining"`
				ResetsAt  int64       `json:"resets_at_ms"`
				ExpiresAt int64       `json:"expires_at_ms"`
			} `json:"credit_buckets"`
		} `json:"quota"`
	}
	if err := p.readPlanJSON("/usage", key, &snapshot); err != nil {
		return out, err
	}
	group := pluginapi.QuotaGroup{DisplayName: "Step Plan"}
	for _, bucket := range snapshot.Quota.Buckets {
		total, errTotal := strconv.ParseInt(bucket.Total.String(), 10, 64)
		remaining, errRemaining := strconv.ParseInt(bucket.Remaining.String(), 10, 64)
		if errTotal != nil || errRemaining != nil || total <= 0 || remaining < 0 {
			continue
		}
		window := "附加积分"
		if bucket.Type == "subscription" {
			window = "套餐积分"
		}
		row := pluginapi.QuotaBucket{
			Window: window, RemainingFraction: min(float64(remaining)/float64(total), 1),
			Description: fmt.Sprintf("剩余 %d / %d 积分", remaining, total),
		}
		if bucket.ResetsAt > 0 {
			row.ResetTime = time.UnixMilli(bucket.ResetsAt).UTC().Format(time.RFC3339)
		}
		if bucket.ExpiresAt > 0 {
			row.Description += " · 到期 " + time.UnixMilli(bucket.ExpiresAt).UTC().Format("2006-01-02")
		}
		group.Buckets = append(group.Buckets, row)
	}
	if len(group.Buckets) == 0 {
		return out, fmt.Errorf("Step Plan did not report a credit bucket")
	}
	out.Groups = []pluginapi.QuotaGroup{group}
	if snapshot.Plan.Name != "" {
		out.Subscription = &pluginapi.QuotaSubscription{Plan: snapshot.Plan.Name}
	}
	return out, nil
}
