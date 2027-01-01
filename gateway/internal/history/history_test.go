package history

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRecoveryAndClear(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.jsonl")
	s := Open(path, DefaultLimits)
	e := Entry{Kind: "view", ShareCode: "a", End: time.Now().UTC()}
	s.Record(e)
	appendLine := func(line string) {
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0600)
		require.NoError(t, err)
		_, err = f.WriteString(line)
		require.NoError(t, err)
		require.NoError(t, f.Close())
	}
	appendLine("bad\n" + strings.Repeat("x", 2<<20) + "\n")
	other := Entry{Kind: "download", ShareCode: "b", End: e.End.Add(time.Second)}
	s.Record(other)
	appendLine("{")
	s = Open(path, DefaultLimits)
	s.Record(other)
	s = Open(path, DefaultLimits)
	require.Equal(t, []Entry{other, other, e}, s.Recent("", "", 0))
	require.Equal(t, []Entry{e}, s.Recent("a", "", 1))
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0600), info.Mode().Perm())
	require.NoError(t, s.Clear())
	require.Empty(t, Open(path, DefaultLimits).Recent("", "", 0))
}

func TestLimits(t *testing.T) {
	s := Open(filepath.Join(t.TempDir(), "history.jsonl"), Limits{Entries: 4, Days: 30})
	now := time.Now()
	for i, daysAgo := range []int{40, 20, 3, 2, 1, 0} {
		s.Record(Entry{Kind: "download", End: now.AddDate(0, 0, -daysAgo), Bytes: int64(i)})
	}
	check := func(limits Limits, want ...int64) {
		t.Helper()
		for _, store := range []*Store{s, Open(s.path, limits)} {
			var got []int64
			for _, e := range store.Recent("", "", 0) {
				got = append(got, e.Bytes)
			}
			require.Equal(t, want, got)
		}
	}
	check(s.limits, 5, 4, 3, 2)
	for _, tc := range []struct {
		limits Limits
		want   []int64
	}{{Limits{3, 30}, []int64{5, 4, 3}}, {Limits{3, 1}, []int64{5}}, {Limits{100, 365}, []int64{5}}} {
		s.SetLimits(tc.limits)
		check(Limits{100, 365}, tc.want...)
	}
}

func TestRetryAfterWriteFailure(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "missing")
	path := filepath.Join(dir, "history.jsonl")
	s := Open(path, DefaultLimits)
	now := time.Now().UTC()
	latest := Entry{Kind: "view", End: now}
	earlier := Entry{Kind: "view", End: now.Add(-time.Second)}
	s.Record(latest)
	require.Equal(t, []Entry{latest}, s.Recent("", "", 0))
	require.NoError(t, os.Mkdir(dir, 0700))
	s.Record(earlier)
	require.Equal(t, []Entry{latest, earlier}, Open(path, DefaultLimits).Recent("", "", 0))
}
