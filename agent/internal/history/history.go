// Package history keeps the owner's recent share activity on this agent.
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

const (
	limit     = 1000
	retention = 30 * 24 * time.Hour
)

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
	entries []Entry
	dirty   bool
}

func Open(path string) *Store {
	s := &Store{path: path}
	if path == "" {
		return s
	}
	f, err := os.Open(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Printf("read history: %v", err)
		}
		return s
	}
	if err := f.Chmod(0600); err != nil {
		log.Printf("protect history: %v", err)
	}
	r := bufio.NewReader(f)
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 {
			var e Entry
			if json.Unmarshal(line, &e) == nil && (e.Kind == "download" || e.Kind == "view") && !e.End.IsZero() {
				s.entries = append(s.entries, e)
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

func (s *Store) trim() {
	cutoff := time.Now().Add(-retention)
	n := len(s.entries)
	s.entries = slices.DeleteFunc(s.entries, func(e Entry) bool { return e.End.Before(cutoff) })
	if len(s.entries) > limit {
		s.entries = slices.Delete(s.entries, 0, len(s.entries)-limit)
	}
	s.dirty = s.dirty || n != len(s.entries)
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
	s.entries = append(s.entries, e)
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
	cutoff := time.Now().Add(-retention)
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
