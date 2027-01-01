package transfer

import (
	"bytes"
	"io"
	"testing"

	"github.com/stretchr/testify/require"
	"sharebridge/gateway/internal/relaychannel"
)

func TestChunkPipeCoalescesBufferedWritesIntoFullChunks(t *testing.T) {
	pipe := newChunkPipe(7)
	data := bytes.Repeat([]byte("abcdefgh"), chunkSize/4) // two chunks
	go func() {
		for rest := data; len(rest) > 0; {
			n := min(16*1024, len(rest)) // TLS-record-sized writes
			_, _ = pipe.Write(rest[:n])
			rest = rest[n:]
		}
		pipe.CloseWithError(nil)
	}()
	var got []byte
	for {
		frame, err := pipe.Next()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		operation, generation, payload, err := decodeChunkFrame(frame)
		require.NoError(t, err)
		require.Equal(t, uint64(7), operation)
		require.Zero(t, generation)
		got = append(got, payload...)
	}
	require.Equal(t, data, got)
}

func TestChunkPipeReturnsPartialChunkWhileWriterStalls(t *testing.T) {
	pipe := newChunkPipe(1)
	_, err := pipe.Write([]byte("abc"))
	require.NoError(t, err)
	frame, err := pipe.Next()
	require.NoError(t, err)
	require.Equal(t, "abc", string(frame[chunkEnvelopeSize:]))

	pipe.CloseWithError(io.ErrUnexpectedEOF)
	_, err = pipe.Next()
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
}

func TestChunkPipeCloseFailsBlockedWriter(t *testing.T) {
	pipe := newChunkPipe(1)
	done := make(chan error)
	go func() {
		_, err := pipe.Write(make([]byte, 2*chunkSize))
		done <- err
	}()
	pipe.Close()
	require.ErrorIs(t, <-done, io.ErrClosedPipe)
}

func TestFileChunkFrameFitsOneRelayRecord(t *testing.T) {
	require.LessOrEqual(t, cap(newChunkFrameBuffer(1)), relaychannel.MaxRecordPayloadBytes)
}
