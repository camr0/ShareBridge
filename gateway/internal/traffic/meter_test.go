package traffic

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type fakeClock struct{ at time.Time }

func (c *fakeClock) now() time.Time { return c.at }

func newTestMeter(t *testing.T) (*Meter, *fakeClock, string) {
	t.Helper()
	clock := &fakeClock{at: time.Date(2026, 12, 16, 12, 0, 0, 0, time.Local)}
	path := filepath.Join(t.TempDir(), "usage.json")
	return open(path, clock.now), clock, path
}

// run ticks once a second, sending perSecond bytes before each tick.
func run(m *Meter, clock *fakeClock, seconds, perSecond int) {
	for range seconds {
		m.Add(Direct, perSecond)
		clock.at = clock.at.Add(TickInterval)
		m.Tick()
	}
}

func TestRateFollowsTheLastFewSeconds(t *testing.T) {
	m, clock, _ := newTestMeter(t)
	require.Zero(t, m.Snapshot().BytesPerSecond.Direct)

	run(m, clock, 10, 1000)
	require.EqualValues(t, 1000, m.Snapshot().BytesPerSecond.Direct)

	run(m, clock, 5, 4000)
	require.EqualValues(t, 4000, m.Snapshot().BytesPerSecond.Direct)

	run(m, clock, 5, 0)
	require.Zero(t, m.Snapshot().BytesPerSecond.Direct)
}

func TestTotalsRollOverAndExpireWhileRunning(t *testing.T) {
	m, clock, _ := newTestMeter(t)
	m.Add(Direct, 100)
	m.Add(Relay, 7)
	m.Tick()

	clock.at = clock.at.AddDate(0, 0, 29)
	m.Add(Direct, 20)
	require.Equal(t, Totals{Direct: 120, Relay: 7}, m.Snapshot().Last30Days)

	clock.at = clock.at.AddDate(0, 0, 1)
	require.Equal(t, Totals{Direct: 20}, m.Snapshot().Last30Days)
}

func TestTotalsSurviveRestart(t *testing.T) {
	m, clock, path := newTestMeter(t)
	m.Add(Direct, 100)
	m.Add(Relay, 7)
	require.NoError(t, m.Flush())

	reopened := open(path, clock.now)
	reopened.Add(Relay, 3)
	require.Equal(t, Totals{Direct: 100, Relay: 10}, reopened.Snapshot().Last30Days)

	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0600), info.Mode().Perm())
}

func TestTickSavesAtMostOncePerMinuteWhenChanged(t *testing.T) {
	m, clock, path := newTestMeter(t)

	run(m, clock, 59, 1)
	require.NoFileExists(t, path)
	run(m, clock, 1, 1)
	require.FileExists(t, path)

	require.NoError(t, os.Remove(path))
	run(m, clock, 59, 1)
	require.NoFileExists(t, path)
	run(m, clock, 1, 0)
	require.FileExists(t, path)

	require.NoError(t, os.Remove(path))
	run(m, clock, 120, 0)
	require.NoFileExists(t, path)
}

func TestUnusableFileStartsEmpty(t *testing.T) {
	for name, content := range map[string]string{
		"truncated":  `{"days":{"2026-12-16":{"dir`,
		"wrong type": `{"days":{"2026-12-16":{"direct":5},"2026-12-15":"x"}}`,
		"null":       `null`,
		"empty":      ``,
	} {
		t.Run(name, func(t *testing.T) {
			_, clock, path := newTestMeter(t)
			require.NoError(t, os.WriteFile(path, []byte(content), 0600))

			m := open(path, clock.now)
			m.Add(Direct, 5)
			require.NoError(t, m.Flush())
			require.Equal(t, Totals{Direct: 5}, open(path, clock.now).Snapshot().Last30Days)
		})
	}
}

func TestConcurrentAddsAreNotLost(t *testing.T) {
	m, _, _ := newTestMeter(t)
	var wg sync.WaitGroup
	for worker := range 8 {
		wg.Go(func() {
			for range 1000 {
				m.Add(Route(worker%2), 3)
				if worker == 0 {
					m.Tick()
				}
			}
		})
	}
	wg.Wait()
	require.Equal(t, Totals{Direct: 12000, Relay: 12000}, m.Snapshot().Last30Days)
}

func BenchmarkAdd(b *testing.B) {
	m := Open("")
	b.ReportAllocs()
	for b.Loop() {
		m.Add(Direct, 64*1024)
	}
}

func BenchmarkAddParallel(b *testing.B) {
	m := Open("")
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			m.Add(Direct, 64*1024)
		}
	})
}

func TestAverageOnlyCountsSecondsWithTraffic(t *testing.T) {
	m, clock, path := newTestMeter(t)
	m.Add(Direct, 2000)
	m.Snapshot()
	m.Add(Direct, 2000)
	m.Add(Relay, 9000)
	clock.at = clock.at.Add(TickInterval)
	m.Tick()
	run(m, clock, 10, 0)
	require.Zero(t, m.Snapshot().BytesPerSecond.Direct)
	require.Equal(t, Totals{Direct: 4000, Relay: 9000}, m.Snapshot().AverageBytesPerSecond)
	require.NoError(t, m.Flush())

	m = open(path, clock.now)
	clock.at = clock.at.AddDate(0, 0, 1)
	run(m, clock, 2, 1000)
	require.Equal(t, Totals{Direct: 2000, Relay: 9000}, m.Snapshot().AverageBytesPerSecond)
	clock.at = clock.at.AddDate(0, 0, 29)
	require.Equal(t, Totals{Direct: 1000}, m.Snapshot().AverageBytesPerSecond)
	clock.at = clock.at.AddDate(0, 0, 1)
	require.Zero(t, m.Snapshot().AverageBytesPerSecond)
}

func TestAverageExcludesLegacyBytes(t *testing.T) {
	_, clock, path := newTestMeter(t)
	require.NoError(t, os.WriteFile(path, []byte(`{"days":{"2026-12-16":{"direct":9000,"relay":200,"timed_bytes":9200,"active_seconds":3}}}`), 0600))
	m := open(path, clock.now)
	require.Zero(t, m.Snapshot().AverageBytesPerSecond)
	run(m, clock, 1, 1000)
	require.Equal(t, Totals{Direct: 1000}, m.Snapshot().AverageBytesPerSecond)
	require.Equal(t, Totals{Direct: 10000, Relay: 200}, m.Snapshot().Last30Days)
}

func TestGraphRecordsBothRoutesWithoutDashboardPolling(t *testing.T) {
	m, clock, _ := newTestMeter(t)
	m.Add(Relay, 3000)
	run(m, clock, 1, 1000)
	require.Equal(t, Totals{Direct: 1000, Relay: 3000}, m.Snapshot().BytesPerSecond)
	run(m, clock, 60, 2000)
	snap := m.Snapshot()
	require.Equal(t, Totals{Direct: 1000, Relay: 3000}, snap.Recent[0])
	require.Equal(t, Totals{Direct: 2000}, snap.Recent[60])
	require.Equal(t, snap.Recent, m.Snapshot().Recent)
	run(m, clock, 65, 0)
	require.Zero(t, m.Snapshot().Recent)
}
