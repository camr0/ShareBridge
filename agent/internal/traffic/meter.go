// Package traffic measures the file data the agent sends to recipients.
package traffic

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// Route is the path a payload took to the recipient.
type Route uint8

const (
	Direct Route = iota
	Relay
	routeCount
)

const (
	// TickInterval is how often the owner must call Tick.
	TickInterval = time.Second

	rateWindow   = 5 * time.Second
	saveInterval = time.Minute
	keepDays     = 30
	dayFormat    = "2006-01-02"
)

// Totals is payload bytes sent by route.
type Totals struct {
	Direct int64 `json:"direct"`
	Relay  int64 `json:"relay"`
}

// Snapshot is the meter's state at one moment.
type Snapshot struct {
	BytesPerSecond        int64
	AverageBytesPerSecond int64
	Last30Days            Totals
}

// Keep timed bytes separate because older usage files only have route totals.
type dailyUsage struct {
	Totals
	TimedBytes    int64 `json:"timed_bytes"`
	ActiveSeconds int64 `json:"active_seconds"`
}

type usageFile struct {
	Days map[string]dailyUsage `json:"days"`
}

type sample struct {
	at    time.Time
	total int64
}

// Meter tracks the current send rate and daily totals.
type Meter struct {
	sent [routeCount]atomic.Int64 // since start; the only state Add touches

	mu             sync.Mutex
	path           string // empty keeps totals in memory only
	now            func() time.Time
	today          string
	days           map[string]dailyUsage
	folded         Totals   // part of sent already in days
	samples        []sample // oldest first; the first is the rate baseline
	activeThisTick bool
	dirty          bool
	lastSave       time.Time
}

// Open returns a meter that persists to path. An unreadable file only loses
// past totals, so it is logged rather than returned.
func Open(path string) *Meter {
	return open(path, time.Now)
}

func open(path string, now func() time.Time) *Meter {
	start := now()
	m := &Meter{
		path:     path,
		now:      now,
		days:     make(map[string]dailyUsage),
		samples:  []sample{{at: start}},
		lastSave: start,
	}
	if path == "" {
		return m
	}
	days, err := load(path)
	if err != nil {
		log.Printf("warning: starting with empty traffic totals: %v", err)
	}
	if days != nil {
		m.days = days
	}
	return m
}

func load(path string) (map[string]dailyUsage, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var file usageFile
	if err := json.Unmarshal(raw, &file); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return file.Days, nil
}

// Add records n payload bytes handed to the transport. It runs once per chunk,
// so it is a single atomic add: no lock, clock read or allocation.
func (m *Meter) Add(route Route, n int) {
	m.sent[route].Add(int64(n))
}

// Tick advances the rate window and saves changed totals at most once a minute.
func (m *Meter) Tick() {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	m.foldLocked(now)
	m.activeThisTick = false
	m.samples = append(m.samples, sample{at: now, total: m.folded.Direct + m.folded.Relay})
	for len(m.samples) > 1 && now.Sub(m.samples[1].at) >= rateWindow {
		m.samples = m.samples[1:]
	}
	if m.dirty && now.Sub(m.lastSave) >= saveInterval {
		m.lastSave = now // also spaces out retries after a failed save
		if err := m.saveLocked(); err != nil {
			log.Printf("warning: could not save traffic totals: %v", err)
		}
	}
}

// Snapshot returns the current rate and 30-day totals.
func (m *Meter) Snapshot() Snapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	m.foldLocked(now)

	var snap Snapshot
	var timedBytes, activeSeconds int64
	for _, day := range m.days {
		snap.Last30Days.Direct += day.Direct
		snap.Last30Days.Relay += day.Relay
		timedBytes += day.TimedBytes
		activeSeconds += day.ActiveSeconds
	}
	if activeSeconds > 0 {
		snap.AverageBytesPerSecond = timedBytes / activeSeconds
	}
	oldest := m.samples[0]
	if elapsed := now.Sub(oldest.at).Seconds(); elapsed > 0 {
		sent := m.folded.Direct + m.folded.Relay - oldest.total
		snap.BytesPerSecond = int64(float64(sent) / elapsed)
	}
	return snap
}

// Flush saves unsaved totals immediately.
func (m *Meter) Flush() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.foldLocked(m.now())
	if !m.dirty {
		return nil
	}
	return m.saveLocked()
}

// foldLocked credits bytes sent since the last call to today and drops days
// that have left the 30-day window.
func (m *Meter) foldLocked(now time.Time) {
	if today := now.Format(dayFormat); today != m.today {
		m.today = today
		m.activeThisTick = false
		oldest := now.AddDate(0, 0, 1-keepDays).Format(dayFormat)
		for day := range m.days {
			if day < oldest {
				delete(m.days, day)
				m.dirty = true
			}
		}
	}

	sent := Totals{Direct: m.sent[Direct].Load(), Relay: m.sent[Relay].Load()}
	if sent == m.folded {
		return
	}
	day := m.days[m.today]
	// Snapshot and Flush can fold several times between one-second ticks.
	// Concurrent uploads share the same second, regardless of route.
	if !m.activeThisTick {
		day.ActiveSeconds++
		m.activeThisTick = true
	}
	day.TimedBytes += (sent.Direct - m.folded.Direct) + (sent.Relay - m.folded.Relay)
	day.Direct += sent.Direct - m.folded.Direct
	day.Relay += sent.Relay - m.folded.Relay
	m.days[m.today] = day
	m.folded = sent
	m.dirty = true
}

func (m *Meter) saveLocked() error {
	if m.path == "" {
		m.dirty = false
		return nil
	}
	raw, err := json.MarshalIndent(usageFile{Days: m.days}, "", "  ")
	if err != nil {
		return err
	}
	temp := m.path + ".tmp"
	if err := os.WriteFile(temp, raw, 0600); err != nil {
		return err
	}
	if err := os.Rename(temp, m.path); err != nil {
		_ = os.Remove(temp)
		return err
	}
	m.dirty = false
	return nil
}
