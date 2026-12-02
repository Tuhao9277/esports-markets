// Package clock implements ports.Clock: a wall clock and a manual clock for
// tests and match-day replays.
package clock

import (
	"sort"
	"sync"
	"time"
)

// Shanghai is the exchange time zone. Trading days and session times are
// defined in it.
var Shanghai = time.FixedZone("Asia/Shanghai", 8*3600)

type Real struct{}

func (Real) Now() time.Time                         { return time.Now().In(Shanghai) }
func (Real) After(d time.Duration) <-chan time.Time { return time.After(d) }

// Simulated is a wall clock shifted so Now() starts at anchor and then
// advances with real elapsed time. Used by cmd/exchange -now for demos
// outside the main continuous session.
type Simulated struct {
	anchor time.Time
	wall   time.Time
}

func NewSimulated(anchor time.Time) Simulated {
	return Simulated{anchor: anchor.In(Shanghai), wall: time.Now()}
}

func (s Simulated) Now() time.Time {
	return s.anchor.Add(time.Since(s.wall)).In(Shanghai)
}

func (Simulated) After(d time.Duration) <-chan time.Time { return time.After(d) }

// Manual only moves when Advance or Set is called.
type Manual struct {
	mu     sync.Mutex
	now    time.Time
	timers []*timer
}

type timer struct {
	at time.Time
	ch chan time.Time
}

func NewManual(start time.Time) *Manual { return &Manual{now: start.In(Shanghai)} }

func (m *Manual) Now() time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.now
}

func (m *Manual) After(d time.Duration) <-chan time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	t := &timer{at: m.now.Add(d), ch: make(chan time.Time, 1)}
	if d <= 0 {
		t.ch <- m.now
		return t.ch
	}
	m.timers = append(m.timers, t)
	return t.ch
}

func (m *Manual) Advance(d time.Duration) { m.Set(m.Now().Add(d)) }

// Set moves the clock forward and fires due timers in time order.
func (m *Manual) Set(to time.Time) {
	m.mu.Lock()
	sort.SliceStable(m.timers, func(i, j int) bool { return m.timers[i].at.Before(m.timers[j].at) })
	var due []*timer
	rest := m.timers[:0]
	for _, t := range m.timers {
		if !t.at.After(to) {
			due = append(due, t)
		} else {
			rest = append(rest, t)
		}
	}
	m.timers = rest
	m.now = to.In(Shanghai)
	m.mu.Unlock()
	for _, t := range due {
		t.ch <- t.at
	}
}

// TradingDay returns YYYY-MM-DD in exchange time (calendar date).
func TradingDay(t time.Time) string { return t.In(Shanghai).Format("2006-01-02") }

// SessionTradingDay returns the trading day for an overnight continuous
// window. When the window crosses midnight, times before the close belong to
// the previous calendar day's session (the day the window opened).
func SessionTradingDay(t time.Time, open, close time.Duration) string {
	local := t.In(Shanghai)
	midnight := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, Shanghai)
	at := local.Sub(midnight)
	if close <= open {
		// Overnight: [open, 24h) U [0, close).
		if at < close {
			return midnight.AddDate(0, 0, -1).Format("2006-01-02")
		}
	}
	return midnight.Format("2006-01-02")
}
