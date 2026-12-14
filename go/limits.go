package codexsub

import (
	"encoding/json"
	"math"
	"strings"
	"time"
)

const (
	UsageLimitType = "usage_limit_reached"
	// MaxWindow bounds a plausible reset; a later deadline is discarded.
	MaxWindow = 45 * 24 * time.Hour
)

// UsageLimit is a parsed "usage limit reached" rejection.
type UsageLimit struct {
	Message  string
	PlanType string
	// ResetsAt is zero when the payload carried no usable deadline.
	ResetsAt time.Time
}

// positiveNumber rejects non-numbers, booleans, NaN, infinities and values <= 0.
func positiveNumber(v any) (float64, bool) {
	f, ok := v.(float64)
	if !ok || math.IsNaN(f) || math.IsInf(f, 0) || f <= 0 {
		return 0, false
	}
	return f, true
}

func epochSeconds(v any) (float64, bool) {
	s, ok := positiveNumber(v)
	if !ok {
		return 0, false
	}
	if s > 1e11 { // milliseconds
		s /= 1000
	}
	return s, true
}

func plausible(t, now time.Time) bool { return t.After(now) && !t.After(now.Add(MaxWindow)) }

func usageDeadline(fields map[string]any, now time.Time) time.Time {
	if s, ok := epochSeconds(fields["resets_at"]); ok {
		if t := fromUnixSeconds(s); plausible(t, now) {
			return t
		}
	}
	if s, ok := positiveNumber(fields["resets_in_seconds"]); ok && s < 1e12 {
		if t := now.Add(time.Duration(s * float64(time.Second))); plausible(t, now) {
			return t
		}
	}
	return time.Time{}
}

// ParseUsageLimit reads a usage limit out of payload: a decoded JSON object
// (an error body or stream event), or a JSON body as string or []byte. It
// returns nil when payload reports anything else, and never panics.
func ParseUsageLimit(payload any, now time.Time) *UsageLimit {
	var fields map[string]any
	switch v := payload.(type) {
	case map[string]any:
		fields = v
	case []byte:
		payload = string(v)
		return ParseUsageLimit(payload, now)
	case string:
		if len(v) > 8192 {
			return nil
		}
		if err := json.Unmarshal([]byte(strings.TrimSpace(v)), &fields); err != nil {
			return nil
		}
	default:
		return nil
	}
	if fields == nil {
		return nil
	}
	for _, key := range []string{"error", "detail"} {
		if nested, ok := fields[key].(map[string]any); ok {
			fields = nested
			break
		}
	}
	if fields["type"] != UsageLimitType && fields["code"] != UsageLimitType {
		return nil
	}
	limit := &UsageLimit{ResetsAt: usageDeadline(fields, now)}
	limit.Message, _ = fields["message"].(string)
	limit.PlanType, _ = fields["plan_type"].(string)
	return limit
}

// StreamErrorMessage renders a streamed error event, keeping its code and message.
func StreamErrorMessage(event map[string]any) string {
	var parts []string
	for _, key := range []string{"code", "message"} {
		if s, ok := event[key].(string); ok && s != "" {
			parts = append(parts, s)
		}
	}
	base := "Codex backend reported a streaming error."
	if len(parts) == 0 {
		return base
	}
	return base + " " + strings.Join(parts, " ")
}
