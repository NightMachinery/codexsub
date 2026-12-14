package codexsub

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"
)

// ReserveSlug bills to a meter of its own, so a limit there does not rotate.
const ReserveSlug = "gpt-reserve"

// TokenUsage is what a response consumed.
type TokenUsage struct {
	InputTokens     int `json:"input_tokens"`
	CachedTokens    int `json:"cached_tokens"`
	OutputTokens    int `json:"output_tokens"`
	ReasoningTokens int `json:"reasoning_tokens"`
}

// Result of one request.
type Result struct {
	Text        string
	Status      string // completed, failed, incomplete; "" when the stream never said
	Model       string // the slug the backend reports having run
	Usage       *TokenUsage
	WebSearches int
	AccountID   string
}

// CodexError is a failed request.
type CodexError struct {
	Message    string
	Result     Result // what was produced before the failure
	UsageLimit *UsageLimit
	StatusCode int
	Lapsed     bool // the account's login no longer works
}

func (e *CodexError) Error() string { return e.Message }

// JSONSchemaFormat is the text.format asking for output matching schema.
func JSONSchemaFormat(name string, schema any, strict bool) map[string]any {
	return map[string]any{"type": "json_schema", "name": name, "schema": schema, "strict": strict}
}

// Request is one Responses request. Model may be an alias or a slug.
type Request struct {
	Model          string
	Instructions   string
	Input          any // a string, or a list of input items
	Effort         string
	Tools          []map[string]any
	TextFormat     map[string]any
	PromptCacheKey string
	Timeout        time.Duration // default 10 minutes
}

// Body is the JSON body for slug.
func (r Request) Body(slug string) map[string]any {
	input := r.Input
	if s, ok := input.(string); ok {
		input = []map[string]any{{"role": "user", "content": s}}
	}
	body := map[string]any{
		"model": slug, "instructions": r.Instructions, "input": input,
		"store": false, "stream": true,
	}
	if r.Effort != "" {
		body["reasoning"] = map[string]any{"effort": r.Effort}
	}
	if len(r.Tools) > 0 {
		body["tools"] = r.Tools
	}
	if r.TextFormat != nil {
		body["text"] = map[string]any{"format": r.TextFormat}
	}
	if r.PromptCacheKey != "" {
		body["prompt_cache_key"] = r.PromptCacheKey
	}
	return body
}

// ParseSSE calls fn with each JSON event of a server-sent event stream.
func ParseSSE(r io.Reader, fn func(map[string]any)) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 64<<20)
	var data []string
	flush := func() error {
		if len(data) == 0 {
			return nil
		}
		payload := strings.Join(data, "\n")
		data = nil
		if payload == "[DONE]" {
			return nil
		}
		var event map[string]any
		if err := json.Unmarshal([]byte(payload), &event); err != nil {
			return fmt.Errorf("bad event: %w", err)
		}
		fn(event)
		return nil
	}
	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		if line == "" {
			if err := flush(); err != nil {
				return err
			}
			continue
		}
		if strings.HasPrefix(line, "data:") {
			data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	return flush()
}

type partKey struct {
	item    string
	content int
}

// Accumulator folds stream events into a Result.
type Accumulator struct {
	Result    Result
	Completed bool
	Err       *CodexError
	order     []partKey
	parts     map[partKey]string
	searches  map[string]bool
}

func NewAccumulator() *Accumulator {
	return &Accumulator{parts: map[partKey]string{}, searches: map[string]bool{}}
}

func intField(m map[string]any, name string) int {
	f, _ := m[name].(float64)
	return int(f)
}

func key(itemID any, outputIndex any, contentIndex any) partKey {
	k := partKey{}
	if s, ok := itemID.(string); ok {
		k.item = s
	} else if f, ok := outputIndex.(float64); ok {
		k.item = fmt.Sprintf("#%d", int(f))
	}
	if f, ok := contentIndex.(float64); ok {
		k.content = int(f)
	}
	return k
}

func (a *Accumulator) add(k partKey, text any, delta bool) {
	s, ok := text.(string)
	if !ok || s == "" {
		return
	}
	old, seen := a.parts[k]
	if !seen {
		a.order = append(a.order, k)
	}
	if delta {
		a.parts[k] = old + s
	} else if !seen {
		a.parts[k] = s
	}
	var b strings.Builder
	for _, k := range a.order {
		b.WriteString(a.parts[k])
	}
	a.Result.Text = b.String()
}

func (a *Accumulator) item(v any, outputIndex any) {
	item, ok := v.(map[string]any)
	if !ok {
		return
	}
	switch item["type"] {
	case "web_search_call":
		id, _ := item["id"].(string)
		if id == "" {
			id = fmt.Sprintf("#%v", outputIndex)
		}
		a.searches[id] = true
		a.Result.WebSearches = len(a.searches)
	case "message":
		content, _ := item["content"].([]any)
		for i, p := range content {
			part, ok := p.(map[string]any)
			if !ok || (part["type"] != "output_text" && part["type"] != "refusal") {
				continue
			}
			text := part["text"]
			if s, _ := text.(string); s == "" {
				text = part["refusal"]
			}
			a.add(key(item["id"], outputIndex, float64(i)), text, false)
		}
	}
}

func usageFrom(response map[string]any) *TokenUsage {
	u, ok := response["usage"].(map[string]any)
	if !ok {
		return nil
	}
	in, _ := u["input_tokens_details"].(map[string]any)
	out, _ := u["output_tokens_details"].(map[string]any)
	return &TokenUsage{
		InputTokens: intField(u, "input_tokens"), CachedTokens: intField(in, "cached_tokens"),
		OutputTokens: intField(u, "output_tokens"), ReasoningTokens: intField(out, "reasoning_tokens"),
	}
}

// Feed takes one event.
func (a *Accumulator) Feed(event map[string]any) {
	kind, _ := event["type"].(string)
	switch kind {
	case "response.output_text.delta", "response.refusal.delta":
		a.add(key(event["item_id"], event["output_index"], event["content_index"]), event["delta"], true)
	case "response.output_text.done", "response.refusal.done":
		text := event["text"]
		if s, _ := text.(string); s == "" {
			text = event["refusal"]
		}
		a.add(key(event["item_id"], event["output_index"], event["content_index"]), text, false)
	case "response.output_item.done":
		a.item(event["item"], event["output_index"])
	case "response.completed", "response.failed", "response.incomplete":
		response, _ := event["response"].(map[string]any)
		if response == nil {
			response = map[string]any{}
		}
		status, _ := response["status"].(string)
		if status == "" {
			status = strings.TrimPrefix(kind, "response.")
		}
		a.Result.Status = status
		if m, _ := response["model"].(string); m != "" {
			a.Result.Model = m
		}
		a.Result.Usage = usageFrom(response)
		output, _ := response["output"].([]any)
		for i, it := range output {
			if m, ok := it.(map[string]any); ok && (m["status"] == nil || m["status"] == "completed") {
				a.item(m, float64(i))
			}
		}
		if kind == "response.completed" && status == "completed" {
			a.Completed = true
			return
		}
		msg := "Codex response ended with " + status
		errObj, _ := response["error"].(map[string]any)
		if errObj != nil {
			detail, _ := errObj["message"].(string)
			if detail == "" {
				detail, _ = errObj["code"].(string)
			}
			msg += ": " + detail
		}
		if details, ok := response["incomplete_details"].(map[string]any); ok {
			if reason, _ := details["reason"].(string); reason != "" {
				msg += " (" + reason + ")"
			}
		}
		a.Err = &CodexError{Message: msg + ".", Result: a.Result}
		if errObj != nil {
			a.Err.UsageLimit = ParseUsageLimit(errObj, time.Now())
		}
	case "error":
		a.Err = &CodexError{Message: StreamErrorMessage(event), Result: a.Result,
			UsageLimit: ParseUsageLimit(event, time.Now())}
	}
}

// Finish returns the result, or the error the stream ended with.
func (a *Accumulator) Finish() (Result, error) {
	if a.Err != nil {
		a.Err.Result = a.Result
		return a.Result, a.Err
	}
	if !a.Completed {
		return a.Result, &CodexError{Message: "Codex stream ended before the response completed.", Result: a.Result}
	}
	if strings.TrimSpace(a.Result.Text) == "" {
		return a.Result, &CodexError{Message: "Codex returned an empty result.", Result: a.Result}
	}
	return a.Result, nil
}

// StreamOnce runs one request with one account's credentials.
func StreamOnce(ctx context.Context, token, accountID string, body map[string]any, timeout time.Duration) (Result, error) {
	if timeout == 0 {
		timeout = 10 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	data, err := json.Marshal(body)
	if err != nil {
		return Result{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, BackendURL+"/responses", bytes.NewReader(data))
	if err != nil {
		return Result{}, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("ChatGPT-Account-ID", accountID)
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return Result{}, &CodexError{Message: fmt.Sprintf("Could not reach the Codex backend (%v).", err)}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		snippet := string(raw)
		if len(snippet) > 300 {
			snippet = snippet[:300]
		}
		return Result{}, &CodexError{
			Message:    fmt.Sprintf("Codex backend answered HTTP %d: %s", resp.StatusCode, snippet),
			StatusCode: resp.StatusCode, UsageLimit: ParseUsageLimit(raw, time.Now()),
			Lapsed: resp.StatusCode == http.StatusUnauthorized,
		}
	}
	acc := NewAccumulator()
	if err := ParseSSE(resp.Body, acc.Feed); err != nil {
		return acc.Result, &CodexError{Message: fmt.Sprintf("Codex stream broke: %v", err), Result: acc.Result}
	}
	result, err := acc.Finish()
	result.AccountID = accountID
	return result, err
}

// StreamOnceFunc runs one request; a variable so tests can replace it.
var StreamOnceFunc = StreamOnce

// Complete runs req on the pool, rotating past spent or lapsed accounts.
// aliases may be nil. When every account is spent, the error's UsageLimit
// carries the earliest reset.
func Complete(ctx context.Context, pool *Pool, aliases *Aliases, req Request) (Result, error) {
	slug := req.Model
	if aliases != nil {
		slug = aliases.SlugFor(req.Model)
	}
	body := req.Body(slug)
	rotate := slug != ReserveSlug
	var tried []string
	var last *CodexError
	for {
		account, err := pool.Active(tried...)
		if err != nil {
			return Result{}, err
		}
		if account == nil {
			break
		}
		token, chatgpt, err := pool.Credentials(ctx, account.AccountID)
		if err != nil {
			var ae *AuthError
			if !errors.As(err, &ae) {
				return Result{}, err
			}
			log.Printf("codexsub: %v; trying the next account.", err)
			last = &CodexError{Message: err.Error(), Lapsed: true}
			tried = append(tried, account.AccountID)
			continue
		}
		result, err := StreamOnceFunc(ctx, token, chatgpt, body, req.Timeout)
		if err == nil {
			return result, nil
		}
		var ce *CodexError
		if !errors.As(err, &ce) || ce.Result.Text != "" {
			return result, err
		}
		switch {
		case ce.Lapsed:
			log.Printf("codexsub: the login of %s has lapsed; trying the next account.", account.Label())
		case rotate && ce.UsageLimit != nil:
			if err := pool.MarkSpent(account.AccountID, ce.UsageLimit.ResetsAt); err != nil {
				return Result{}, err
			}
			log.Printf("codexsub: %s is over its usage limit; trying the next account.", account.Label())
		default:
			return result, err
		}
		last = ce
		tried = append(tried, account.AccountID)
	}
	if last == nil {
		accounts, err := pool.Accounts()
		if err != nil {
			return Result{}, err
		}
		if len(accounts) == 0 {
			return Result{}, &CodexError{Message: pool.NoAccount}
		}
		last = &CodexError{Message: "Every Codex account is over its usage limit.", UsageLimit: &UsageLimit{}}
	}
	if reset, err := pool.EarliestReset(); err == nil && !reset.IsZero() && last.UsageLimit != nil {
		limit := *last.UsageLimit
		limit.ResetsAt = reset
		last.UsageLimit = &limit
	}
	return Result{}, last
}
