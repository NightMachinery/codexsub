package codexsub

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func payload(id string, expiresIn float64) map[string]any {
	return map[string]any{
		"access_token": "access-" + id, "refresh_token": "refresh-" + id,
		"expires_in": expiresIn, "id_token": id,
	}
}

func fakeClaims(p map[string]any) (AccountClaims, error) {
	id := p["id_token"].(string)
	return AccountClaims{Subject: "sub-" + id, AccountID: id, Email: id + "@example.com", PlanType: "plus"}, nil
}

func newPool(t *testing.T) *Pool {
	p := NewPool(filepath.Join(t.TempDir(), "pool"))
	p.Spent = NewMemorySpent()
	p.Verify = fakeClaims
	return p
}

func addAll(t *testing.T, p *Pool, ids ...string) {
	for _, id := range ids {
		if _, err := p.Add(payload(id, 3600), 1); err != nil {
			t.Fatal(err)
		}
	}
}

func idsOf(t *testing.T, p *Pool) string {
	accounts, err := p.Accounts()
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, a := range accounts {
		ids = append(ids, a.AccountID)
	}
	return strings.Join(ids, ",")
}

func TestPoolOrderRenewMoveRemove(t *testing.T) {
	p := newPool(t)
	addAll(t, p, "aaa", "bbb", "ccc")
	if idsOf(t, p) != "aaa,bbb,ccc" {
		t.Fatal(idsOf(t, p))
	}
	accounts, _ := p.Accounts()
	if accounts[0].Label() != "aaa@example.com (plus)" {
		t.Fatal(accounts[0].Label())
	}
	renew := payload("aaa", 3600)
	renew["access_token"] = "new"
	if _, err := p.Add(renew, 2); err != nil {
		t.Fatal(err)
	}
	if token, account, _ := p.Credentials(context.Background(), "aaa"); token != "new" || account != "aaa" {
		t.Fatal(token, account)
	}
	if err := p.MoveToTop("ccc"); err != nil {
		t.Fatal(err)
	}
	if ok, _ := p.Remove("aaa"); !ok {
		t.Fatal("remove")
	}
	if ok, _ := p.Remove("aaa"); ok {
		t.Fatal("removed twice")
	}
	if idsOf(t, p) != "ccc,bbb" {
		t.Fatal(idsOf(t, p))
	}
	if p.MoveToTop("aaa") == nil {
		t.Fatal("moved a missing account")
	}
}

func TestRecordsArePrivate(t *testing.T) {
	p := newPool(t)
	addAll(t, p, "aaa")
	path, _ := p.AccountPath("aaa")
	info, _ := os.Stat(path)
	dir, _ := os.Stat(filepath.Dir(path))
	if info.Mode().Perm()&0o077 != 0 || dir.Mode().Perm()&0o077 != 0 {
		t.Fatal(info.Mode(), dir.Mode())
	}
	os.Chmod(path, 0o644)
	if _, _, err := p.Credentials(context.Background(), "aaa"); err == nil || !strings.Contains(err.Error(), "0600") {
		t.Fatal(err)
	}
}

func TestRefreshAndLapse(t *testing.T) {
	p := newPool(t)
	if _, err := p.Add(payload("aaa", 10), 1); err != nil {
		t.Fatal(err)
	}
	saved := RefreshFunc
	defer func() { RefreshFunc = saved }()
	RefreshFunc = func(ctx context.Context, r map[string]any, msg string, v func(map[string]any) (AccountClaims, error)) (map[string]any, error) {
		out := map[string]any{}
		for k, val := range r {
			out[k] = val
		}
		out["access_token"] = "fresh"
		out["expires_at"] = unixSeconds(time.Now()) + 3600
		return out, nil
	}
	if token, _, _ := p.Credentials(context.Background(), "aaa"); token != "fresh" {
		t.Fatal(token)
	}
	RefreshFunc = saved
	if token, _, _ := p.Credentials(context.Background(), "aaa"); token != "fresh" {
		t.Fatal("not saved")
	}
	if _, err := p.Add(payload("bbb", 10), 1); err != nil {
		t.Fatal(err)
	}
	RefreshFunc = func(context.Context, map[string]any, string, func(map[string]any) (AccountClaims, error)) (map[string]any, error) {
		return nil, &AuthError{Message: ConnectNeeded}
	}
	if _, _, err := p.Credentials(context.Background(), "bbb"); err == nil || !strings.Contains(err.Error(), "bbb@example.com") {
		t.Fatal(err)
	}
}

func TestActiveSticks(t *testing.T) {
	p := newPool(t)
	addAll(t, p, "aaa", "bbb")
	if a, _ := p.Active(); a.AccountID != "aaa" {
		t.Fatal(a)
	}
	soon := time.Now().Add(time.Hour)
	p.MarkSpent("aaa", soon)
	if a, _ := p.Active(); a.AccountID != "bbb" {
		t.Fatal(a)
	}
	if r, _ := p.EarliestReset(); !r.IsZero() {
		t.Fatal(r)
	}
	p.MarkSpent("bbb", soon.Add(time.Hour))
	if a, _ := p.Active(); a != nil {
		t.Fatal(a)
	}
	if r, _ := p.EarliestReset(); r.Sub(soon).Abs() > time.Second {
		t.Fatal(r)
	}
}

func TestFileSpentIsShared(t *testing.T) {
	root := filepath.Join(t.TempDir(), "pool")
	first := NewPool(root)
	first.Verify = fakeClaims
	addAll(t, first, "aaa")
	first.MarkSpent("aaa", time.Time{})
	second := NewPool(root)
	if until, _ := second.SpentUntil("aaa"); until.IsZero() {
		t.Fatal("not shared")
	}
}

// --- Rotation ---

type outcome struct {
	text string
	err  *CodexError
}

func withOutcomes(t *testing.T, outcomes map[string]outcome) *[]string {
	calls := &[]string{}
	saved := StreamOnceFunc
	t.Cleanup(func() { StreamOnceFunc = saved })
	StreamOnceFunc = func(ctx context.Context, token, account string, body map[string]any, timeout time.Duration) (Result, error) {
		*calls = append(*calls, account)
		o := outcomes[account]
		if o.err != nil {
			return o.err.Result, o.err
		}
		return Result{Text: o.text, Status: "completed", AccountID: account}, nil
	}
	return calls
}

func usageErr(hours int, text string) *CodexError {
	return &CodexError{Message: "usage limit", Result: Result{Text: text},
		UsageLimit: &UsageLimit{ResetsAt: time.Now().Add(time.Duration(hours) * time.Hour)}}
}

func run(p *Pool, model string) (Result, error) {
	return Complete(context.Background(), p, nil, Request{Model: model, Input: "hi"})
}

func TestSpentAccountHandsOver(t *testing.T) {
	p := newPool(t)
	addAll(t, p, "aaa", "bbb")
	calls := withOutcomes(t, map[string]outcome{"aaa": {err: usageErr(2, "")}, "bbb": {text: "hi"}})
	if r, err := run(p, "gpt-6.1-sol"); err != nil || r.Text != "hi" {
		t.Fatal(r, err)
	}
	if strings.Join(*calls, ",") != "aaa,bbb" {
		t.Fatal(*calls)
	}
	*calls = nil
	run(p, "gpt-6.1-sol")
	if strings.Join(*calls, ",") != "bbb" {
		t.Fatal(*calls)
	}
}

func TestAllSpentGivesEarliestReset(t *testing.T) {
	p := newPool(t)
	addAll(t, p, "aaa", "bbb")
	withOutcomes(t, map[string]outcome{"aaa": {err: usageErr(3, "")}, "bbb": {err: usageErr(1, "")}})
	_, err := run(p, "gpt-6.1-sol")
	var ce *CodexError
	if !errors.As(err, &ce) || ce.UsageLimit == nil || ce.UsageLimit.ResetsAt.Sub(time.Now().Add(time.Hour)).Abs() > 5*time.Second {
		t.Fatal(err)
	}
}

func TestLapsedSkippedNotSpent(t *testing.T) {
	p := newPool(t)
	addAll(t, p, "aaa", "bbb")
	withOutcomes(t, map[string]outcome{"aaa": {err: &CodexError{Message: "401", Lapsed: true}}, "bbb": {text: "hi"}})
	if r, err := run(p, "x"); err != nil || r.Text != "hi" {
		t.Fatal(err)
	}
	if u, _ := p.SpentUntil("aaa"); !u.IsZero() {
		t.Fatal("marked spent")
	}
}

func TestPartialOutputNotRetried(t *testing.T) {
	p := newPool(t)
	addAll(t, p, "aaa", "bbb")
	calls := withOutcomes(t, map[string]outcome{"aaa": {err: usageErr(1, "half")}})
	if _, err := run(p, "x"); err == nil || len(*calls) != 1 {
		t.Fatal(err, *calls)
	}
}

func TestReserveDoesNotRotate(t *testing.T) {
	p := newPool(t)
	addAll(t, p, "aaa", "bbb")
	calls := withOutcomes(t, map[string]outcome{"aaa": {err: usageErr(1, "")}})
	if _, err := run(p, ReserveSlug); err == nil || len(*calls) != 1 {
		t.Fatal(err, *calls)
	}
	if u, _ := p.SpentUntil("aaa"); !u.IsZero() {
		t.Fatal("marked spent")
	}
}

func TestEmptyPoolAndOtherErrors(t *testing.T) {
	p := newPool(t)
	withOutcomes(t, map[string]outcome{"aaa": {err: &CodexError{Message: "boom"}}})
	if _, err := run(p, "x"); err == nil || !strings.Contains(err.Error(), "codexsub login") {
		t.Fatal(err)
	}
	addAll(t, p, "aaa", "bbb")
	if _, err := run(p, "x"); err == nil || err.Error() != "boom" {
		t.Fatal(err)
	}
}

func TestRequestBodyResolvesAliases(t *testing.T) {
	p := newPool(t)
	addAll(t, p, "aaa")
	var body map[string]any
	saved := StreamOnceFunc
	defer func() { StreamOnceFunc = saved }()
	StreamOnceFunc = func(ctx context.Context, token, account string, b map[string]any, timeout time.Duration) (Result, error) {
		body = b
		return Result{Text: "ok"}, nil
	}
	_, err := Complete(context.Background(), p, &Aliases{}, Request{
		Model: "gpt-sol-latest", Instructions: "x", Input: "hi", Effort: "high",
		Tools: []map[string]any{{"type": "web_search"}}, TextFormat: JSONSchemaFormat("t", map[string]any{"type": "object"}, true),
	})
	if err != nil {
		t.Fatal(err)
	}
	if body["model"] != "gpt-6.1-sol" || body["store"] != false || body["stream"] != true {
		t.Fatal(body)
	}
	if body["reasoning"].(map[string]any)["effort"] != "high" {
		t.Fatal(body)
	}
	if body["text"].(map[string]any)["format"].(map[string]any)["type"] != "json_schema" {
		t.Fatal(body)
	}
}

func TestStoreFileNamesAreNotAccountIDs(t *testing.T) {
	p := NewPool(t.TempDir())
	for _, name := range []string{"order", "spent", "aliases", "", "a/b"} {
		if _, err := p.AccountPath(name); err == nil {
			t.Errorf("AccountPath(%q) accepted a reserved or invalid id", name)
		}
	}
}
