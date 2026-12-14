package codexsub

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func load(t *testing.T, name string, v any) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, v); err != nil {
		t.Fatal(err)
	}
}

func catalogModels(t *testing.T) []map[string]any {
	var c struct {
		Models []map[string]any `json:"models"`
	}
	load(t, "catalog-2026-10-01.json", &c)
	return c.Models
}

func TestAliasResolution(t *testing.T) {
	var file struct {
		Cases []struct {
			Name    string
			Add     []map[string]any
			Remove  []string
			Changes *int
			Expect  map[string]struct {
				Slug       string
				Levels     []string
				Modalities []string
				Missing    bool
			}
		}
	}
	load(t, "aliases.json", &file)
	for _, c := range file.Cases {
		t.Run(c.Name, func(t *testing.T) {
			var models []map[string]any
			for _, m := range catalogModels(t) {
				if !contains(c.Remove, m["slug"].(string)) {
					models = append(models, m)
				}
			}
			models = append(models, c.Add...)
			aliases := &Aliases{}
			changes, err := aliases.Apply(models)
			if err != nil {
				t.Fatal(err)
			}
			if c.Changes != nil && len(changes) > *c.Changes {
				t.Errorf("%d changes, want at most %d", len(changes), *c.Changes)
			}
			for id, want := range c.Expect {
				got, ok := aliases.ResolutionFor(id)
				if !ok {
					t.Fatalf("%s is not an alias", id)
				}
				if got.Slug != want.Slug {
					t.Errorf("%s: slug %s, want %s", id, got.Slug, want.Slug)
				}
				if strings.Join(got.ReasoningLevels, ",") != strings.Join(want.Levels, ",") {
					t.Errorf("%s: levels %v, want %v", id, got.ReasoningLevels, want.Levels)
				}
				if want.Modalities != nil && strings.Join(got.InputModalities, ",") != strings.Join(want.Modalities, ",") {
					t.Errorf("%s: modalities %v, want %v", id, got.InputModalities, want.Modalities)
				}
				if want.Missing {
					found := false
					for _, ch := range changes {
						found = found || (ch.AliasID == id && ch.New == nil)
					}
					if !found {
						t.Errorf("%s: no missing-family change", id)
					}
				}
			}
		})
	}
}

func TestAliasChangeAnnouncedOnceAcrossProcesses(t *testing.T) {
	models := append(catalogModels(t), map[string]any{
		"slug": "gpt-6.2-sol", "priority": 1.0, "visibility": "list", "supported_in_api": true,
		"supported_reasoning_levels": []any{map[string]any{"effort": "high"}},
	})
	state := FileAliasState{Path: filepath.Join(t.TempDir(), "store", "aliases.json")}
	var notices []string
	fetch := func() ([]map[string]any, error) { return models, nil }
	notify := func(s string) { notices = append(notices, s) }
	if _, err := (&Aliases{State: state}).Refresh(fetch, notify); err != nil {
		t.Fatal(err)
	}
	second := &Aliases{State: state}
	if _, err := second.Refresh(fetch, notify); err != nil {
		t.Fatal(err)
	}
	if len(notices) != 1 || !strings.Contains(notices[0], "`gpt-6.2-sol` (GPT-6.2 Sol), was `gpt-6.1-sol`") {
		t.Fatalf("notices %q", notices)
	}
	if second.SlugFor("gpt-sol-latest") != "gpt-6.2-sol" || second.SlugFor("gpt-reserve") != "gpt-reserve" {
		t.Fatal("wrong slugs")
	}
}

func epochOf(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return float64(t.UnixNano()) / 1e9
}

func TestUsageLimit(t *testing.T) {
	var file struct {
		Now   float64
		Cases []struct {
			Name       string
			PythonOnly bool `json:"python_only"`
			Payload    any
			Expect     *struct {
				Message  *string
				PlanType *string  `json:"plan_type"`
				ResetsAt *float64 `json:"resets_at"`
			}
		}
	}
	load(t, "usage_limit.json", &file)
	now := fromUnixSeconds(file.Now)
	for _, c := range file.Cases {
		if c.PythonOnly {
			continue
		}
		t.Run(c.Name, func(t *testing.T) {
			got := ParseUsageLimit(c.Payload, now)
			if c.Expect == nil {
				if got != nil {
					t.Fatalf("got %+v, want nil", got)
				}
				return
			}
			if got == nil {
				t.Fatal("got nil")
			}
			str := func(p *string) string {
				if p == nil {
					return ""
				}
				return *p
			}
			if got.Message != str(c.Expect.Message) || got.PlanType != str(c.Expect.PlanType) {
				t.Errorf("got %+v", got)
			}
			want := any(nil)
			if c.Expect.ResetsAt != nil {
				want = *c.Expect.ResetsAt
			}
			if g := epochOf(got.ResetsAt); g != want {
				t.Errorf("resets_at %v, want %v", g, want)
			}
		})
	}
}

func TestUsageMeters(t *testing.T) {
	var file struct {
		Payload any
		Expect  struct {
			PlanType   string `json:"plan_type"`
			Primary    map[string]any
			Additional []map[string]any
		}
	}
	load(t, "usage.json", &file)
	got := UsageFromPayload(file.Payload)
	if got.PlanType != file.Expect.PlanType {
		t.Fatal(got.PlanType)
	}
	check := func(m Meter, want map[string]any) {
		if m.Name != want["name"] || m.Allowed != want["allowed"] {
			t.Errorf("meter %+v, want %v", m, want)
		}
		if (m.UsedPercent == nil) != (want["used_percent"] == nil) || (m.UsedPercent != nil && *m.UsedPercent != want["used_percent"]) {
			t.Errorf("used %v, want %v", m.UsedPercent, want["used_percent"])
		}
		if epochOf(m.ResetsAt) != want["resets_at"] {
			t.Errorf("reset %v, want %v", epochOf(m.ResetsAt), want["resets_at"])
		}
		if (m.WindowSeconds == nil) != (want["window_seconds"] == nil) {
			t.Errorf("window %v, want %v", m.WindowSeconds, want["window_seconds"])
		}
	}
	check(*got.Primary, file.Expect.Primary)
	if len(got.Additional) != len(file.Expect.Additional) {
		t.Fatalf("%d additional", len(got.Additional))
	}
	for i := range got.Additional {
		check(got.Additional[i], file.Expect.Additional[i])
	}
	if got.Reserve() == nil {
		t.Fatal("no reserve")
	}
}

func TestStreams(t *testing.T) {
	var file struct {
		Cases []struct {
			File   string
			Expect *struct {
				Text        string
				Status      string
				Model       string
				WebSearches int `json:"web_searches"`
				Usage       TokenUsage
			}
			Error *struct {
				UsageLimit  bool `json:"usage_limit"`
				Contains    string
				PartialText string `json:"partial_text"`
			}
		}
	}
	load(t, "sse/cases.json", &file)
	for _, c := range file.Cases {
		t.Run(c.File, func(t *testing.T) {
			f, err := os.Open(filepath.Join("..", "testdata", "sse", c.File))
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			acc := NewAccumulator()
			if err := ParseSSE(f, acc.Feed); err != nil {
				t.Fatal(err)
			}
			result, err := acc.Finish()
			if c.Expect != nil {
				if err != nil {
					t.Fatal(err)
				}
				w := c.Expect
				if result.Text != w.Text || result.Status != w.Status || result.Model != w.Model ||
					result.WebSearches != w.WebSearches || result.Usage == nil || *result.Usage != w.Usage {
					t.Fatalf("got %+v usage %+v", result, result.Usage)
				}
				return
			}
			ce, ok := err.(*CodexError)
			if !ok {
				t.Fatalf("err %v", err)
			}
			if (ce.UsageLimit != nil) != c.Error.UsageLimit || !strings.Contains(ce.Message, c.Error.Contains) ||
				ce.Result.Text != c.Error.PartialText {
				t.Fatalf("got %+v", ce)
			}
		})
	}
}
