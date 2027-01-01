// Package traffic measures the file data the gateway sends to recipients.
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

// GraphPoints covers the last minute at one-second intervals, including both endpoints.
const GraphPoints = 61

// Snapshot is the meter's state at one moment.
type Snapshot struct {
	BytesPerSecond        Totals
	AverageBytesPerSecond Totals
	Recent                [GraphPoints]Totals // One sample per second, from a minute ago through now.
	Last30Days            Totals
}

// Older files have route totals but no per-route timing. Only average new bytes.
type dailyUsage struct {
	Totals
	DirectTiming timing `json:"direct_timing"`
	RelayTiming  timing `json:"relay_timing"`
}

type timing struct {
	Bytes         int64 `json:"bytes"`
	ActiveSeconds int64 `json:"active_seconds"`
}

func (t *timing) record(bytes int64, active *bool) {
	if bytes == 0 {
		return
	}
	t.Bytes += bytes
	if !*active {
		t.ActiveSeconds++
		*active = true
	}
}

func (t timing) average() int64 {
	if t.ActiveSeconds == 0 {
		return 0
	}
	return t.Bytes / t.ActiveSeconds
}

type usageFile struct {
	Days map[string]dailyUsage `json:"days"`
}

type sample struct {
	at    time.Time
	total Totals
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
	activeThisTick [routeCount]bool
	recent         [GraphPoints]Totals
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
	m.activeThisTick = [routeCount]bool{}
	m.samples = append(m.samples, sample{at: now, total: m.folded})
	for len(m.samples) > 1 && now.Sub(m.samples[1].at) >= rateWindow {
		m.samples = m.samples[1:]
	}
	copy(m.recent[:], m.recent[1:])
	m.recent[len(m.recent)-1] = m.rateLocked(now)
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

	snap := Snapshot{BytesPerSecond: m.rateLocked(now), Recent: m.recent}
	snap.Recent[len(snap.Recent)-1] = snap.BytesPerSecond
	var direct, relay timing
	for _, day := range m.days {
		snap.Last30Days.Direct += day.Direct
		snap.Last30Days.Relay += day.Relay
		direct.Bytes += day.DirectTiming.Bytes
		direct.ActiveSeconds += day.DirectTiming.ActiveSeconds
		relay.Bytes += day.RelayTiming.Bytes
		relay.ActiveSeconds += day.RelayTiming.ActiveSeconds
	}
	snap.AverageBytesPerSecond = Totals{Direct: direct.average(), Relay: relay.average()}
	return snap
}

func (m *Meter) rateLocked(now time.Time) Totals {
	oldest := m.samples[0]
	elapsed := now.Sub(oldest.at).Seconds()
	if elapsed <= 0 {
		return Totals{}
	}
	return Totals{
		Direct: int64(float64(m.folded.Direct-oldest.total.Direct) / elapsed),
		Relay:  int64(float64(m.folded.Relay-oldest.total.Relay) / elapsed),
	}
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
		m.activeThisTick = [routeCount]bool{}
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
	direct, relay := sent.Direct-m.folded.Direct, sent.Relay-m.folded.Relay
	day.DirectTiming.record(direct, &m.activeThisTick[Direct])
	day.RelayTiming.record(relay, &m.activeThisTick[Relay])
	day.Direct += direct
	day.Relay += relay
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
