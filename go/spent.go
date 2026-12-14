package codexsub

import (
	"sync"
	"time"
)

// DefaultSpent is how long an account counts as spent when the backend named no reset.
const DefaultSpent = time.Hour

// SpentMemory remembers which accounts are over their usage limit, and until when.
type SpentMemory interface {
	// Mark records accountID as spent until until (zero: DefaultSpent from now).
	Mark(accountID string, until time.Time) error
	// Until is when accountID frees up; zero when it is not spent.
	Until(accountID string) (time.Time, error)
}

func deadline(until time.Time, now time.Time) time.Time {
	if until.IsZero() {
		return now.Add(DefaultSpent)
	}
	return until
}

// MemorySpent keeps the marks in one process.
type MemorySpent struct {
	mu    sync.Mutex
	until map[string]time.Time
	Now   func() time.Time
}

func NewMemorySpent() *MemorySpent {
	return &MemorySpent{until: map[string]time.Time{}, Now: time.Now}
}

func (m *MemorySpent) Mark(accountID string, until time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.Now()
	if d := deadline(until, now); d.After(now) {
		m.until[accountID] = d
	}
	return nil
}

func (m *MemorySpent) Until(accountID string) (time.Time, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	value, ok := m.until[accountID]
	if !ok || !value.After(m.Now()) {
		delete(m.until, accountID)
		return time.Time{}, nil
	}
	return value, nil
}

// FileSpent keeps the marks in spent.json in the store: {"<id>": <epoch seconds>}.
type FileSpent struct {
	Path string
	Now  func() time.Time
}

func (f *FileSpent) now() time.Time {
	if f.Now != nil {
		return f.Now()
	}
	return time.Now()
}

func (f *FileSpent) load() (map[string]float64, error) {
	data := map[string]float64{}
	if _, err := Read(f.Path, &data); err != nil {
		return nil, err
	}
	return data, nil
}

func (f *FileSpent) Mark(accountID string, until time.Time) error {
	now := f.now()
	d := deadline(until, now)
	if !d.After(now) {
		return nil
	}
	return Locked(f.Path, func() error {
		data, err := f.load()
		if err != nil {
			return err
		}
		kept := map[string]float64{}
		for id, value := range data {
			if value > unixSeconds(now) {
				kept[id] = value
			}
		}
		kept[accountID] = unixSeconds(d)
		return Write(f.Path, kept)
	})
}

func (f *FileSpent) Until(accountID string) (time.Time, error) {
	data, err := f.load()
	if err != nil {
		return time.Time{}, err
	}
	value, ok := data[accountID]
	if !ok || value <= unixSeconds(f.now()) {
		return time.Time{}, nil
	}
	return fromUnixSeconds(value), nil
}

func unixSeconds(t time.Time) float64 { return float64(t.UnixNano()) / 1e9 }

func fromUnixSeconds(s float64) time.Time {
	sec := int64(s)
	return time.Unix(sec, int64((s-float64(sec))*1e9)).UTC()
}
