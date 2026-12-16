package store

import "path/filepath"

// DataDir returns the directory that holds the agent's persistent files.
func (s *Store) DataDir() string { return filepath.Dir(s.filePath) }
