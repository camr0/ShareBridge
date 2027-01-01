//go:build e2eparity

package e2eparity

import (
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"io"
	"strings"
	"sync"

	"sharebridge/gateway/internal/cloudwebdav"
)

const memBlockSize = 64 * 1024

// memStorage is a fast, deterministic in-memory transfer.StorageBackend that
// serves a single file ("bench.bin") with a real precomputed SHA-1 checksum.
type memStorage struct {
	size         int64
	sha1Hex      string
	block        []byte
	startOnce    sync.Once
	onStartRead  func()
}

func newMemStorage(sizeBytes int64, onStartRead func()) *memStorage {
	block := make([]byte, memBlockSize)
	var state uint64 = 0x243f6a8885a308d3
	for i := range block {
		state ^= state << 13
		state ^= state >> 7
		state ^= state << 17
		block[i] = byte(state)
	}

	h := sha1.New()
	var remaining int64 = sizeBytes
	for remaining > 0 {
		n := int64(len(block))
		if remaining < n {
			n = remaining
		}
		_, _ = h.Write(block[:n])
		remaining -= n
	}

	return &memStorage{
		size:        sizeBytes,
		sha1Hex:     hex.EncodeToString(h.Sum(nil)),
		block:       block,
		onStartRead: onStartRead,
	}
}

func (s *memStorage) ListFiles(_ string) ([]cloudwebdav.FileInfo, error) {
	return []cloudwebdav.FileInfo{
		{
			Name:        "bench.bin",
			Size:        s.size,
			ContentType: "application/octet-stream",
			SHA1:        s.sha1Hex,
			RequestPath: "bench.bin",
		},
	}, nil
}

func (s *memStorage) GetFile(filePath string, w io.Writer) (int64, error) {
	clean := strings.TrimPrefix(filePath, "/")
	if clean != "bench.bin" {
		return 0, fmt.Errorf("unknown file %q", filePath)
	}
	if s.onStartRead != nil {
		s.startOnce.Do(s.onStartRead)
	}
	var written int64
	for written < s.size {
		n := int64(len(s.block))
		if rem := s.size - written; rem < n {
			n = rem
		}
		nw, err := w.Write(s.block[:n])
		written += int64(nw)
		if err != nil {
			return written, err
		}
	}
	return written, nil
}

func (s *memStorage) GetSHA1(_ string) string {
	return s.sha1Hex
}
