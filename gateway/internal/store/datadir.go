package store

import "path/filepath"

// DataDir returns the directory that holds the gateway's persistent files.
func (s *Store) DataDir() string { return filepath.Dir(s.filePath) }
