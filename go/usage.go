package codexsub

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	UsageURL         = "https://chatgpt.com/backend-api/wham/usage"
	ReserveHeader    = "x-openai-codex-luna-reserve"
	ReserveLimitName = "gpt-reserve"
)

// Meter is one rate-limit window.
type Meter struct {
	Name          string
	Allowed       bool
	UsedPercent   *float64
	ResetsAt      time.Time
	WindowSeconds *int
}

// Usage is an account's regular allowance plus any separately metered pools.
type Usage struct {
	PlanType   string
	Primary    *Meter
	Additional []Meter
}

func (u *Usage) Reserve() *Meter {
	for i := range u.Additional {
		if strings.EqualFold(u.Additional[i].Name, ReserveLimitName) {
			return &u.Additional[i]
		}
	}
	return nil
}

func meterFrom(name string, v any) *Meter {
	rateLimit, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	window, _ := rateLimit["primary_window"].(map[string]any)
	m := &Meter{Name: name}
	m.Allowed, _ = rateLimit["allowed"].(bool)
	if used, ok := window["used_percent"].(float64); ok {
		m.UsedPercent = &used
	}
	if s, ok := epochSeconds(window["reset_at"]); ok {
		m.ResetsAt = fromUnixSeconds(s)
	}
	if s, ok := window["limit_window_seconds"].(float64); ok && s == float64(int(s)) {
		n := int(s)
		m.WindowSeconds = &n
	}
	return m
}

// UsageFromPayload reads the usage endpoint's decoded JSON; nil when it is not an object.
func UsageFromPayload(payload any) *Usage {
	data, ok := payload.(map[string]any)
	if !ok {
		return nil
	}
	u := &Usage{}
	u.PlanType, _ = data["plan_type"].(string)
	u.Primary = meterFrom("primary", data["rate_limit"])
	extra, _ := data["additional_rate_limits"].([]any)
	for _, item := range extra {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		name, ok := entry["limit_name"].(string)
		if !ok {
			continue
		}
		if m := meterFrom(name, entry["rate_limit"]); m != nil {
			u.Additional = append(u.Additional, *m)
		}
	}
	return u
}

// FetchUsage reads one account's meters; nil when the lookup fails.
func FetchUsage(ctx context.Context, token, accountID string) *Usage {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, UsageURL, nil)
	if err != nil {
		return nil
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("ChatGPT-Account-ID", accountID)
	req.Header.Set(ReserveHeader, "1")
	resp, err := (&http.Client{Timeout: 20 * time.Second}).Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	var payload any
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&payload); err != nil {
		return nil
	}
	return UsageFromPayload(payload)
}
