package codexsub

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ReasoningLevels the Responses API takes, in order (no `minimal`, no `ultra`).
var (
	ReasoningLevels = []string{"none", "low", "medium", "high", "xhigh", "max"}
	NoNoneLevels    = ReasoningLevels[1:]
	slugRE          = regexp.MustCompile(`^gpt-(\d+(?:\.\d+)*)-([a-z]+)$`)
)

const CatalogClientVersion = "1.0.0"

// Family is a model family with a gpt-<name>-latest alias.
type Family struct {
	Name         string
	PinnedSlug   string
	PinnedLevels []string
}

func (f Family) Alias() string { return "gpt-" + f.Name + "-latest" }

// Families as of 2026-10-01 (probed: Sol and Astra reject `none`, Luna takes it).
var Families = []Family{
	{"sol", "gpt-6.1-sol", NoNoneLevels},
	{"astra", "gpt-6-astra", NoNoneLevels},
	{"luna", "gpt-6-luna", ReasoningLevels},
}

// Resolution is the model an alias points at.
type Resolution struct {
	Slug            string   `json:"slug"`
	ReasoningLevels []string `json:"levels"`
	InputModalities []string `json:"modalities"`
}

// DisplayName is `GPT-6.1 Sol` for `gpt-6.1-sol`.
func (r Resolution) DisplayName() string {
	m := slugRE.FindStringSubmatch(r.Slug)
	if m == nil {
		return r.Slug
	}
	return "GPT-" + m[1] + " " + strings.ToUpper(m[2][:1]) + m[2][1:]
}

func (r Resolution) equal(o Resolution) bool {
	return r.Slug == o.Slug && strings.Join(r.ReasoningLevels, ",") == strings.Join(o.ReasoningLevels, ",") &&
		strings.Join(r.InputModalities, ",") == strings.Join(o.InputModalities, ",")
}

// AliasChange reports an alias that moved; New is nil when its family vanished.
type AliasChange struct {
	AliasID string
	Old     Resolution
	New     *Resolution
}

func (c AliasChange) Message() string {
	if c.New == nil {
		return fmt.Sprintf("Codex alias `%s`: the catalog no longer offers any model of its family, so it stays on `%s`.", c.AliasID, c.Old.Slug)
	}
	text := fmt.Sprintf("Codex alias `%s`", c.AliasID)
	if c.New.Slug != c.Old.Slug {
		text += fmt.Sprintf(" now points at `%s` (%s), was `%s`.", c.New.Slug, c.New.DisplayName(), c.Old.Slug)
	} else {
		text += fmt.Sprintf(" still points at `%s`.", c.New.Slug)
	}
	if strings.Join(c.New.ReasoningLevels, ",") != strings.Join(c.Old.ReasoningLevels, ",") {
		text += fmt.Sprintf(" Reasoning levels: %s (were %s).", strings.Join(c.New.ReasoningLevels, ", "), strings.Join(c.Old.ReasoningLevels, ", "))
	}
	if strings.Join(c.New.InputModalities, ",") != strings.Join(c.Old.InputModalities, ",") {
		in := strings.Join(c.New.InputModalities, ", ")
		if in == "" {
			in = "unknown"
		}
		text += " Input: " + in
		if len(c.Old.InputModalities) > 0 {
			text += " (was " + strings.Join(c.Old.InputModalities, ", ") + ")"
		}
		text += "."
	}
	return text
}

func version(slug string) []int {
	m := slugRE.FindStringSubmatch(slug)
	if m == nil {
		return nil
	}
	var out []int
	for _, part := range strings.Split(m[1], ".") {
		n, _ := strconv.Atoi(part)
		out = append(out, n)
	}
	return out
}

func compareVersions(a, b []int) int {
	for i := 0; i < len(a) || i < len(b); i++ {
		var x, y int
		if i < len(a) {
			x = a[i]
		}
		if i < len(b) {
			y = b[i]
		}
		if x != y {
			if x < y {
				return -1
			}
			return 1
		}
	}
	// Python compares tuples: (6,) < (6, 0).
	return len(a) - len(b)
}

// LatestEntry is the listed, API-served entry of family with the highest version.
func LatestEntry(models []map[string]any, family Family) map[string]any {
	var best map[string]any
	for _, entry := range models {
		slug, _ := entry["slug"].(string)
		m := slugRE.FindStringSubmatch(slug)
		if m == nil || m[2] != family.Name {
			continue
		}
		if api, _ := entry["supported_in_api"].(bool); !api || entry["visibility"] != "list" {
			continue
		}
		if best == nil {
			best = entry
			continue
		}
		c := compareVersions(version(slug), version(best["slug"].(string)))
		bp, _ := best["priority"].(float64)
		ep, _ := entry["priority"].(float64)
		if c > 0 || (c == 0 && ep < bp) {
			best = entry
		}
	}
	return best
}

func entryLevels(entry map[string]any, family Family) []string {
	listed := map[string]bool{}
	items, _ := entry["supported_reasoning_levels"].([]any)
	for _, item := range items {
		switch v := item.(type) {
		case map[string]any:
			if s, ok := v["effort"].(string); ok {
				listed[s] = true
			}
		case string:
			listed[v] = true
		}
	}
	var levels []string
	for _, level := range ReasoningLevels {
		if listed[level] {
			levels = append(levels, level)
		}
	}
	if len(levels) == 0 {
		return family.PinnedLevels
	}
	if contains(family.PinnedLevels, "none") && !listed["none"] {
		levels = append([]string{"none"}, levels...)
	}
	return levels
}

func contains(list []string, s string) bool {
	for _, item := range list {
		if item == s {
			return true
		}
	}
	return false
}

// ResolveEntry is the resolution for a catalog entry of family.
func ResolveEntry(entry map[string]any, family Family) Resolution {
	r := Resolution{ReasoningLevels: entryLevels(entry, family), InputModalities: []string{}}
	r.Slug, _ = entry["slug"].(string)
	if mods, ok := entry["input_modalities"].([]any); ok {
		for _, m := range mods {
			if s, ok := m.(string); ok {
				r.InputModalities = append(r.InputModalities, s)
			}
		}
	}
	return r
}

func pinned(f Family) Resolution {
	return Resolution{Slug: f.PinnedSlug, ReasoningLevels: f.PinnedLevels, InputModalities: []string{}}
}

// AliasState persists alias resolutions (docs/store-format.md).
type AliasState interface {
	Load() ([]byte, error) // nil when there is no state yet
	Save([]byte) error
}

// FileAliasState keeps the state in a store file.
type FileAliasState struct{ Path string }

func (f FileAliasState) Load() ([]byte, error) {
	var raw json.RawMessage
	ok, err := Read(f.Path, &raw)
	if err != nil || !ok {
		return nil, err
	}
	return raw, nil
}

func (f FileAliasState) Save(data []byte) error {
	return Locked(f.Path, func() error { return Write(f.Path, json.RawMessage(data)) })
}

// Aliases says where each family's alias points.
type Aliases struct {
	State    AliasState // may be nil
	Prefix   string
	Families []Family

	mu       sync.Mutex
	resolved map[string]Resolution
	missing  map[string]bool
}

// NewAliases with state in <pool root>/aliases.json.
func NewAliases(pool *Pool) *Aliases {
	return &Aliases{State: FileAliasState{Path: filepath.Join(pool.Root, "aliases.json")}}
}

func (a *Aliases) families() []Family {
	if a.Families != nil {
		return a.Families
	}
	return Families
}

func (a *Aliases) init() {
	if a.resolved == nil {
		a.resolved = map[string]Resolution{}
		a.missing = map[string]bool{}
	}
}

func (a *Aliases) familyFor(model string) (Family, bool) {
	for _, f := range a.families() {
		if a.Prefix+f.Alias() == model {
			return f, true
		}
	}
	return Family{}, false
}

// IDs lists the alias ids.
func (a *Aliases) IDs() []string {
	var out []string
	for _, f := range a.families() {
		out = append(out, a.Prefix+f.Alias())
	}
	return out
}

// ResolutionFor is what alias model points at; false when model is not an alias.
func (a *Aliases) ResolutionFor(model string) (Resolution, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.init()
	f, ok := a.familyFor(model)
	if !ok {
		return Resolution{}, false
	}
	if r, ok := a.resolved[model]; ok {
		return r, true
	}
	return pinned(f), true
}

// SlugFor is the slug to send for model: an alias's target, else model itself.
func (a *Aliases) SlugFor(model string) string {
	if r, ok := a.ResolutionFor(model); ok {
		return r.Slug
	}
	return model
}

type aliasStateJSON struct {
	Aliases map[string]Resolution `json:"aliases"`
	Missing []string              `json:"missing"`
}

// Load reads the saved state, replacing what this process knows.
func (a *Aliases) Load() error {
	if a.State == nil {
		return nil
	}
	raw, err := a.State.Load()
	if err != nil || raw == nil {
		return err
	}
	var state aliasStateJSON
	if err := json.Unmarshal(raw, &state); err != nil {
		log.Printf("codexsub: ignoring unreadable alias state: %v", err)
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.resolved = map[string]Resolution{}
	a.missing = map[string]bool{}
	for id, r := range state.Aliases {
		if _, ok := a.familyFor(id); ok {
			if r.InputModalities == nil {
				r.InputModalities = []string{}
			}
			a.resolved[id] = r
		}
	}
	for _, id := range state.Missing {
		if _, ok := a.familyFor(id); ok {
			a.missing[id] = true
		}
	}
	return nil
}

func (a *Aliases) save() error {
	if a.State == nil {
		return nil
	}
	state := aliasStateJSON{Aliases: a.resolved, Missing: []string{}}
	for id := range a.missing {
		state.Missing = append(state.Missing, id)
	}
	sort.Strings(state.Missing)
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return a.State.Save(data)
}

// Apply points each alias at its family's newest model in models.
func (a *Aliases) Apply(models []map[string]any) ([]AliasChange, error) {
	if err := a.Load(); err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.init()
	before := len(a.missing)
	var changes []AliasChange
	changedMissing := false
	for _, f := range a.families() {
		id := a.Prefix + f.Alias()
		old, ok := a.resolved[id]
		if !ok {
			old = pinned(f)
		}
		entry := LatestEntry(models, f)
		if entry == nil {
			if !a.missing[id] {
				a.missing[id] = true
				changes = append(changes, AliasChange{AliasID: id, Old: old})
			}
			continue
		}
		if a.missing[id] {
			delete(a.missing, id)
			changedMissing = true
		}
		next := ResolveEntry(entry, f)
		if !next.equal(old) {
			a.resolved[id] = next
			n := next
			changes = append(changes, AliasChange{AliasID: id, Old: old, New: &n})
		}
	}
	if len(changes) > 0 || changedMissing || len(a.missing) != before {
		if err := a.save(); err != nil {
			return changes, err
		}
	}
	return changes, nil
}

// Refresh fetches the catalog and applies it; notify gets one message per change.
func (a *Aliases) Refresh(fetch func() ([]map[string]any, error), notify func(string)) ([]AliasChange, error) {
	models, err := fetch()
	if err != nil {
		return nil, err
	}
	changes, err := a.Apply(models)
	for _, c := range changes {
		log.Print(c.Message())
		if notify != nil {
			notify(c.Message())
		}
	}
	return changes, err
}

// FetchCatalog reads the backend's catalog with one account's credentials.
func FetchCatalog(ctx context.Context, token, accountID string) ([]map[string]any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		BackendURL+"/models?client_version="+CatalogClientVersion, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("ChatGPT-Account-ID", accountID)
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("catalog: HTTP %d", resp.StatusCode)
	}
	var body struct {
		Models []map[string]any `json:"models"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&body); err != nil {
		return nil, err
	}
	return body.Models, nil
}
