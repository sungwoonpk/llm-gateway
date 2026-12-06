package usage

import (
	"context"
	"sync"
	"time"
)

// Memory is a Store held in this process. It forgets a day once it is older than Retention, and what it holds is gone
// when the process stops.
type Memory struct {
	mu    sync.Mutex
	now   func() time.Time
	slots map[Slot]Counts
	swept time.Time
}

// NewMemory returns an empty store. now may be nil.
func NewMemory(now func() time.Time) *Memory {
	if now == nil {
		now = time.Now
	}
	return &Memory{now: now, slots: map[Slot]Counts{}}
}

func (m *Memory) Add(_ context.Context, s Slot, c Counts) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.slots[s] = m.slots[s].Add(c)
	m.forget()
	return nil
}

func (m *Memory) Read(_ context.Context, teams []string, from, to string) ([]Row, error) {
	want := map[string]bool{}
	for _, t := range teams {
		want[t] = true
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var rows []Row
	for s, c := range m.slots {
		if want[s.Team] && s.Day >= from && s.Day <= to && !c.IsZero() {
			rows = append(rows, Row{Slot: s, Counts: c})
		}
	}
	return rows, nil
}

// forget drops days that are past Retention, at most once a minute so that the cost is not paid by every request.
func (m *Memory) forget() {
	now := m.now()
	if now.Sub(m.swept) < time.Minute {
		return
	}
	m.swept = now
	oldest := now.UTC().AddDate(0, 0, -Retention).Format(DayFormat)
	for s := range m.slots {
		if s.Day < oldest {
			delete(m.slots, s)
		}
	}
}
