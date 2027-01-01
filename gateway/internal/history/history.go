// Package history keeps the owner's recent share activity on this gateway.
package history

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

// Limits bound how many entries are kept and for how long.
type Limits struct{ Entries, Days int }

var DefaultLimits = Limits{Entries: 1000, Days: 30}

func (l Limits) cutoff() time.Time { return time.Now().Add(-time.Duration(l.Days) * 24 * time.Hour) }

type Entry struct {
	Kind      string    `json:"kind"`
	Start     time.Time `json:"start"`
	End       time.Time `json:"end"`
	ShareCode string    `json:"share_code"`
	ShareName string    `json:"share_name"`
	Source    string    `json:"source"`
	Recipient string    `json:"recipient,omitempty"`
	Route     string    `json:"route"`
	ItemName  string    `json:"item_name,omitempty"`
	ItemType  string    `json:"item_type,omitempty"`
	Bytes     int64     `json:"bytes"`
	Result    string    `json:"result,omitempty"`
}

type Store struct {
	mu      sync.Mutex
	path    string
	limits  Limits
	entries []Entry
	dirty   bool
}

func Open(path string, limits Limits) *Store {
	s := &Store{path: path, limits: limits}
	if path == "" {
		return s
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return s
	}
	if err != nil || !info.Mode().IsRegular() {
		log.Print("history unavailable: expected a regular file")
		s.path = ""
		return s
	}
	f, err := os.Open(path)
	if err != nil {
		log.Printf("read history: %v", err)
		return s
	}
	if err := f.Chmod(0600); err != nil {
		log.Printf("protect history: %v", err)
	}
	// Skip oversized corrupt records without losing the following lines.
	r := bufio.NewReaderSize(f, 1<<20)
	for {
		line, err := r.ReadSlice('\n')
		if err == bufio.ErrBufferFull {
			s.dirty = true
			for err == bufio.ErrBufferFull {
				_, err = r.ReadSlice('\n')
			}
			if err == nil {
				continue
			}
			line = nil
		}
		if len(line) > 0 {
			var e Entry
			if json.Unmarshal(line, &e) == nil && (e.Kind == "download" || e.Kind == "view") && !e.End.IsZero() {
				s.add(e)
			} else {
				s.dirty = true
			}
			// A final record without a newline would merge with the next append.
			if err != nil {
				s.dirty = true
			}
		}
		if err != nil {
			f.Close()
			if err != io.EOF {
				log.Printf("read history: %v", err)
				return s
			}
			break
		}
	}
	s.Prune()
	return s
}

func (s *Store) add(e Entry) {
	// Concurrent transfers can finish in a different order from their callbacks.
	i := len(s.entries)
	for i > 0 && e.End.Before(s.entries[i-1].End) {
		i--
	}
	s.entries = slices.Insert(s.entries, i, e)
	if len(s.entries) > s.limits.Entries {
		s.entries = slices.Delete(s.entries, 0, 1)
		s.dirty = true
	}
}

func (s *Store) trim() {
	cutoff := s.limits.cutoff()
	n := len(s.entries)
	s.entries = slices.DeleteFunc(s.entries, func(e Entry) bool { return e.End.Before(cutoff) })
	s.entries = slices.Delete(s.entries, 0, max(0, len(s.entries)-s.limits.Entries))
	s.dirty = s.dirty || n != len(s.entries)
}

// SetLimits applies new limits and deletes entries outside them.
func (s *Store) SetLimits(limits Limits) {
	s.mu.Lock()
	s.limits = limits
	s.mu.Unlock()
	s.Prune()
}

func (s *Store) Prune() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.trim()
	if s.dirty {
		s.save(nil)
	}
}

func (s *Store) Record(e Entry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.add(e)
	s.trim()
	s.save(&e)
}

func (s *Store) save(e *Entry) {
	if s.path == "" {
		return
	}
	var err error
	if s.dirty {
		err = s.rewrite(s.entries)
	} else {
		var f *os.File
		f, err = os.OpenFile(s.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err == nil {
			err = errors.Join(json.NewEncoder(f).Encode(e), f.Close())
		}
	}
	s.dirty = err != nil
	if err != nil {
		log.Printf("save history: %v", err)
	}
}

func (s *Store) rewrite(entries []Entry) error {
	f, err := os.CreateTemp(filepath.Dir(s.path), ".history-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	w := bufio.NewWriter(f)
	enc := json.NewEncoder(w)
	for _, e := range entries {
		if err := enc.Encode(e); err != nil {
			f.Close()
			return err
		}
	}
	if err := errors.Join(w.Flush(), f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), s.path)
}

func (s *Store) Clear() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.path != "" {
		if err := s.rewrite(nil); err != nil {
			return err
		}
	}
	s.entries = nil
	s.dirty = false
	return nil
}

// Recent accepts an empty code or kind for all shares or kinds, and zero for no limit.
func (s *Store) Recent(code, kind string, count int) []Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	cutoff := s.limits.cutoff()
	var out []Entry
	for _, e := range slices.Backward(s.entries) {
		if e.End.Before(cutoff) || code != "" && code != e.ShareCode || kind != "" && kind != e.Kind {
			continue
		}
		out = append(out, e)
		if len(out) == count {
			break
		}
	}
	return out
}
