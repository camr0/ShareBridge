package history

import (
	"github.com/stretchr/testify/require"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRecoveryAndClear(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.jsonl")
	s := Open(path)
	e := Entry{Kind: "view", ShareCode: "a", End: time.Now().UTC()}
	s.Record(e)
	appendLine := func(line string) {
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0600)
		require.NoError(t, err)
		_, err = f.WriteString(line)
		require.NoError(t, err)
		require.NoError(t, f.Close())
	}
	appendLine("bad\n")
	other := Entry{Kind: "download", ShareCode: "b", End: e.End.Add(time.Second)}
	s.Record(other)
	appendLine("{")
	s = Open(path)
	s.Record(other)
	s = Open(path)
	require.Equal(t, []Entry{other, other, e}, s.Recent("", "", 0))
	require.Equal(t, []Entry{e}, s.Recent("a", "", 1))
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0600), info.Mode().Perm())
	require.NoError(t, s.Clear())
	require.Empty(t, Open(path).Recent("", "", 0))
}

func TestRetention(t *testing.T) {
	s := Open(filepath.Join(t.TempDir(), "history.jsonl"))
	for i := range limit + 1 {
		s.Record(Entry{Kind: "download", End: time.Now(), Bytes: int64(i)})
	}
	s.Record(Entry{Kind: "view", End: time.Now().Add(-retention)})
	got := Open(s.path).Recent("", "", 0)
	require.Len(t, got, limit)
	require.EqualValues(t, limit, got[0].Bytes)
	require.EqualValues(t, 1, got[limit-1].Bytes)
}
