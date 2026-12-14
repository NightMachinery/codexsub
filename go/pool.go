package codexsub

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	NoAccount = "No ChatGPT account is logged in. Run `codexsub login`."
	Lapsed    = "The ChatGPT login of {label} has lapsed. Log it in again."
)

var poolAccountRE = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)

// Reserved names the store's own files, which an account id must not overwrite.
var Reserved = map[string]bool{"order": true, "spent": true, "aliases": true}

// Account is a pool account, without its credentials.
type Account struct {
	AccountID string
	OwnerID   any
	Email     string
	PlanType  string
	AddedAt   float64
}

func (a Account) Label() string {
	name := a.Email
	if name == "" {
		id := a.AccountID
		if len(id) > 8 {
			id = id[:8]
		}
		name = "account " + id
	}
	if a.PlanType != "" {
		return fmt.Sprintf("%s (%s)", name, a.PlanType)
	}
	return name
}

func accountFrom(id string, record map[string]any) Account {
	a := Account{AccountID: id, OwnerID: record["owner_id"]}
	a.Email, _ = record["email"].(string)
	a.PlanType, _ = record["plan_type"].(string)
	a.AddedAt, _ = record["added_at"].(float64)
	return a
}

// Pool is a set of logged-in accounts tried in order, with sticky rotation:
// requests use the first account not known to be spent.
type Pool struct {
	Root   string
	Spent  SpentMemory
	Verify func(map[string]any) (AccountClaims, error)
	// Refresh renews a record; nil means RefreshFunc.
	Refresh   func(context.Context, map[string]any) (map[string]any, error)
	NoAccount string
	Lapsed    string
}

// NewPool opens the pool at root ("~" is expanded), with marks in spent.json.
func NewPool(root string) *Pool {
	if strings.HasPrefix(root, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			root = filepath.Join(home, root[2:])
		}
	}
	return &Pool{
		Root: root, Spent: &FileSpent{Path: filepath.Join(root, "spent.json")},
		Verify: VerifiedClaims, NoAccount: NoAccount, Lapsed: Lapsed,
	}
}

func (p *Pool) AccountPath(id string) (string, error) {
	if Reserved[id] || !poolAccountRE.MatchString(id) {
		return "", errors.New("not a Codex account id")
	}
	return filepath.Join(p.Root, id+".json"), nil
}

func (p *Pool) orderPath() string { return filepath.Join(p.Root, "order.json") }

func (p *Pool) order() ([]string, error) {
	var raw []any
	if _, err := Read(p.orderPath(), &raw); err != nil {
		return nil, err
	}
	var out []string
	for _, item := range raw {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out, nil
}

// Accounts lists the pool's accounts, in the order they are tried.
func (p *Pool) Accounts() ([]Account, error) {
	order, err := p.order()
	if err != nil {
		return nil, err
	}
	var found []Account
	for _, id := range order {
		path, err := p.AccountPath(id)
		if err != nil {
			continue
		}
		record := map[string]any{}
		ok, err := Read(path, &record)
		if err != nil || !ok {
			continue
		}
		found = append(found, accountFrom(id, record))
	}
	return found, nil
}

// Add adds the account a device login returned, or renews it in place.
func (p *Pool) Add(payload map[string]any, ownerID any) (Account, error) {
	claims, err := p.Verify(payload)
	if err != nil {
		return Account{}, err
	}
	path, err := p.AccountPath(claims.AccountID)
	if err != nil {
		return Account{}, err
	}
	var record map[string]any
	err = Locked(p.orderPath(), func() error {
		if err := Locked(path, func() error {
			previous := map[string]any{}
			if _, err := Read(path, &previous); err != nil {
				return err
			}
			added, _ := previous["added_at"].(float64)
			if added == 0 {
				added = unixSeconds(time.Now())
			}
			base := map[string]any{
				"mode": "codex-device", "subject": claims.Subject, "account_id": claims.AccountID,
				"client_id": ClientID, "owner_id": ownerID, "email": nilIfEmpty(claims.Email),
				"plan_type": nilIfEmpty(claims.PlanType), "added_at": added,
			}
			for k, v := range base {
				previous[k] = v
			}
			var err error
			if record, err = TokenRecord(payload, previous); err != nil {
				return err
			}
			return Write(path, record)
		}); err != nil {
			return err
		}
		order, err := p.order()
		if err != nil {
			return err
		}
		for _, id := range order {
			if id == claims.AccountID {
				return nil
			}
		}
		return Write(p.orderPath(), append(order, claims.AccountID))
	})
	if err != nil {
		return Account{}, err
	}
	return accountFrom(claims.AccountID, record), nil
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// Remove logs id out of the pool; false when it was not in it.
func (p *Pool) Remove(id string) (bool, error) {
	path, err := p.AccountPath(id)
	if err != nil {
		return false, err
	}
	present := false
	err = Locked(p.orderPath(), func() error {
		order, err := p.order()
		if err != nil {
			return err
		}
		kept := []string{}
		for _, item := range order {
			if item == id {
				present = true
			} else {
				kept = append(kept, item)
			}
		}
		if _, err := os.Stat(path); err == nil {
			present = true
		}
		if err := Write(p.orderPath(), kept); err != nil {
			return err
		}
		return Locked(path, func() error {
			err := os.Remove(path)
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		})
	})
	return present, err
}

// MoveToTop tries id first from now on.
func (p *Pool) MoveToTop(id string) error {
	return Locked(p.orderPath(), func() error {
		order, err := p.order()
		if err != nil {
			return err
		}
		out := []string{id}
		found := false
		for _, item := range order {
			if item == id {
				found = true
			} else {
				out = append(out, item)
			}
		}
		if !found {
			return errors.New("that account is not in the pool")
		}
		return Write(p.orderPath(), out)
	})
}

// RefreshFunc renews a record; a variable so tests can replace it.
var RefreshFunc = Refresh

// Credentials are id's bearer token and ChatGPT account id, refreshed near expiry.
func (p *Pool) Credentials(ctx context.Context, id string) (token, account string, err error) {
	path, err := p.AccountPath(id)
	if err != nil {
		return "", "", err
	}
	err = Locked(path, func() error {
		record := map[string]any{}
		ok, err := Read(path, &record)
		if err != nil {
			return err
		}
		if !ok {
			return &AuthError{Message: p.NoAccount}
		}
		expires, _ := record["expires_at"].(float64)
		if expires <= unixSeconds(time.Now())+30 {
			var fresh map[string]any
			var err error
			if p.Refresh != nil {
				fresh, err = p.Refresh(ctx, record)
			} else {
				fresh, err = RefreshFunc(ctx, record, ConnectNeeded, p.Verify)
			}
			if err != nil {
				var ae *AuthError
				if errors.As(err, &ae) {
					return &AuthError{Message: strings.ReplaceAll(p.Lapsed, "{label}", accountFrom(id, record).Label())}
				}
				return err
			}
			if err := Write(path, fresh); err != nil {
				return err
			}
			record = fresh
		}
		token, _ = record["access_token"].(string)
		account, _ = record["account_id"].(string)
		return nil
	})
	return token, account, err
}

func (p *Pool) MarkSpent(id string, until time.Time) error { return p.Spent.Mark(id, until) }

func (p *Pool) SpentUntil(id string) (time.Time, error) { return p.Spent.Until(id) }

// Active is the account requests use now: the first one not known to be spent.
func (p *Pool) Active(exclude ...string) (*Account, error) {
	accounts, err := p.Accounts()
	if err != nil {
		return nil, err
	}
	skip := map[string]bool{}
	for _, id := range exclude {
		skip[id] = true
	}
	for _, a := range accounts {
		if skip[a.AccountID] {
			continue
		}
		until, err := p.SpentUntil(a.AccountID)
		if err != nil {
			return nil, err
		}
		if until.IsZero() {
			a := a
			return &a, nil
		}
	}
	return nil, nil
}

// EarliestReset is when the first spent account frees up; zero when one is free now.
func (p *Pool) EarliestReset() (time.Time, error) {
	accounts, err := p.Accounts()
	if err != nil {
		return time.Time{}, err
	}
	var earliest time.Time
	for _, a := range accounts {
		until, err := p.SpentUntil(a.AccountID)
		if err != nil {
			return time.Time{}, err
		}
		if until.IsZero() {
			return time.Time{}, nil
		}
		if earliest.IsZero() || until.Before(earliest) {
			earliest = until
		}
	}
	return earliest, nil
}
