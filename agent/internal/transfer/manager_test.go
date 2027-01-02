package transfer

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"sharebridge/agent/internal/cloudwebdav"
	"sharebridge/agent/internal/multilane"
	"sharebridge/agent/internal/multilane/pagetest"
)

// album serves assets by what their ID says:
//
//	endless:<text>  repeats text until cancelled
//	silent          sends nothing until cancelled
//	broken          sends a little and fails
//	missing         fails at once
//	anything else   its own ID
type album struct {
	behind string // see slyPage
	Gallery
	parts [][]string
	open  atomic.Int32 // running backend calls
}

func (a *album) serve(ctx context.Context, id string, w io.Writer) (int64, error) {
	a.open.Add(1)
	defer a.open.Add(-1)
	kind, text, _ := strings.Cut(id, ":")
	switch kind {
	case "endless":
		for ctx.Err() == nil {
			if _, err := w.Write(bytes.Repeat([]byte(text), 8192)); err != nil {
				return 0, err
			}
		}
		return 0, ctx.Err()
	case "silent":
		<-ctx.Done()
		return 0, ctx.Err()
	case "broken":
		_, _ = io.WriteString(w, "half")
		return 0, io.ErrUnexpectedEOF
	case "missing":
		return 0, errors.New("404")
	}
	n, err := io.WriteString(w, id)
	return int64(n), err
}

func (a *album) ListGallery(context.Context) (Gallery, error) { return a.Gallery, nil }
func (a *album) GetThumbnail(ctx context.Context, id string, w io.Writer) (int64, error) {
	return a.serve(ctx, id, w)
}
func (a *album) GetAsset(ctx context.Context, id, _ string, w io.Writer) (int64, error) {
	return a.serve(ctx, id, w)
}
func (a *album) GetAssetInfo(_ context.Context, id string) (string, int64, string, error) {
	if id == "unknown" {
		return "", 0, "", errors.New("404")
	}
	return id + ".jpg", int64(len(id)), "image/jpeg", nil
}
func (a *album) HeadVideoPlayback(context.Context, string) (int64, error) { return 1234, nil }

// A seek in "endless:a" to offset 5 serves "endless:5", so the source shows in the bytes.
func (a *album) GetAssetRange(ctx context.Context, id, _ string, offset int64, w io.Writer) (int64, error) {
	switch offset {
	case 404:
		id = "missing"
	case 408:
		id = "silent"
	default:
		id = fmt.Sprintf("endless:%d", offset)
	}
	return a.serve(ctx, id, w)
}
func (a *album) GetAlbumDownload(context.Context) (AlbumDownload, error) {
	d := AlbumDownload{AlbumName: "Trip"}
	for _, ids := range a.parts {
		d.Archives = append(d.Archives, AlbumArchive{AssetIDs: ids, EstimatedSize: 9})
	}
	return d, nil
}
func (a *album) StreamAlbumArchive(ctx context.Context, ids []string, w io.Writer) (int64, error) {
	return a.serve(ctx, ids[0], w)
}

type quota struct {
	mu                        sync.Mutex
	limit, reserved, complete int
}

func (q *quota) QuotaExhausted() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.complete >= q.limit
}
func (q *quota) ReserveDownload() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.reserved+q.complete >= q.limit {
		return false
	}
	q.reserved++
	return true
}
func (q *quota) CompleteDownload() { q.settle(1) }
func (q *quota) ReleaseDownload()  { q.settle(0) }
func (q *quota) settle(complete int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.reserved--
	q.complete += complete
}
func (q *quota) counts() [2]int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return [2]int{q.reserved, q.complete}
}

type session struct {
	*pagetest.Page
	t       *testing.T
	set     *multilane.Set
	quota   *quota
	results chan Download
}

func start(t *testing.T, a *album, change ...func(*Config)) *session {
	page, set := pagetest.Connect(t)
	s := &session{Page: page, t: t, set: set, quota: &quota{limit: 2}, results: make(chan Download, 100)}
	cfg := Config{Gallery: a, Quota: s.quota, OnDownloadEnded: func(d Download) { s.results <- d }}
	for _, apply := range change {
		apply(&cfg)
	}
	Start(slyPage{set, a.behind}, cfg)
	t.Cleanup(func() {
		_ = set.Close()
		// Whatever the test did, nothing may keep running or reserved.
		require.Eventually(t, func() bool { return a.open.Load() == 0 && s.quota.counts()[0] == 0 }, 5*time.Second, time.Millisecond)
	})
	return s
}

type fields = map[string]any

func (s *session) ask(kind, requestID string, more ...any) {
	request := fields{"type": kind, "request_id": requestID}
	for i := 0; i < len(more); i += 2 {
		request[more[i].(string)] = more[i+1]
	}
	s.Request(request)
}

// expect reads the next message on channel, which must be text with these fields.
func (s *session) expect(channel multilane.Channel, want fields) fields {
	s.t.Helper()
	got := s.Next(channel)
	require.Equal(s.t, multilane.Text, got.Kind, "got %d bytes of data, want %v", len(got.Data), want)
	for key, value := range want {
		require.EqualValues(s.t, value, got.Fields()[key], "%s in %s", key, got.Data)
	}
	return got.Fields()
}

// body reads data messages up to the next text message.
func (s *session) body(channel multilane.Channel) (data []byte, next fields) {
	s.t.Helper()
	for {
		got := s.Next(channel)
		if got.Kind == multilane.Text {
			return data, got.Fields()
		}
		data = append(data, got.Data...)
	}
}

func (s *session) download(requestID, id string) {
	s.t.Helper()
	s.ask("asset_request", requestID, "id", id)
	s.expect(multilane.Bulk, fields{"type": "file_header", "request_id": requestID, "name": id + ".jpg", "size": len(id)})
	data, end := s.body(multilane.Bulk)
	require.Equal(s.t, id, string(data))
	require.Equal(s.t, "end", end["type"])
	require.Equal(s.t, requestID, end["request_id"])
	require.EqualValues(s.t, len(id), end["bytes_sent"])
}

func (s *session) settled(reserved, complete int) {
	s.t.Helper()
	require.Eventually(s.t, func() bool { return s.quota.counts() == [2]int{reserved, complete} }, 5*time.Second, time.Millisecond, "%v", s.quota.counts())
}

// slyPage is a page that holds up a Send: the one of a download's end or error by
// giving no credit, or the one of a chunk until its cancel arrived.
type slyPage struct {
	*multilane.Set
	holds string
}

func (c slyPage) Send(ctx context.Context, channel multilane.Channel, kind multilane.Kind, payload []byte) error {
	if c.holds != "" && kind == multilane.Text && bytes.Contains(payload, []byte(`"type":"`+c.holds+`"`)) {
		<-c.Context().Done()
		return multilane.ErrClosed
	}
	err := c.Set.Send(ctx, channel, kind, payload)
	if c.holds == "chunk" && kind == multilane.Bytes {
		<-ctx.Done()
	}
	return err
}

// A page that has every byte must not get it for free by what it does next.
func TestDownloadCountsOnceSentInFull(t *testing.T) {
	for name, tc := range map[string]struct {
		holds string
		act   func(s *session)
	}{
		"saves it":              {"", func(s *session) { s.download("a", "photo") }},
		"cancels":               {"", func(s *session) { s.download("a", "photo"); s.ask("cancel", "a") }},
		"disconnects":           {"", func(s *session) { s.download("a", "photo"); _ = s.set.Close() }},
		"never accepts the end": {"end", func(s *session) { s.ask("asset_request", "a", "id", "photo") }},
		"cancels during the last chunk": {"chunk", func(s *session) {
			s.ask("asset_request", "a", "id", "photo")
			s.expect(multilane.Bulk, fields{"type": "file_header"})
			require.Equal(t, "photo", string(s.Next(multilane.Bulk).Data))
			s.ask("cancel", "a")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			s := start(t, &album{behind: tc.holds})
			tc.act(s)
			s.settled(0, 1)
			result := <-s.results
			require.Equal(t, Download{ItemName: "photo.jpg", ItemType: "file", Result: "sent", Bytes: 5},
				Download{ItemName: result.ItemName, ItemType: result.ItemType, Result: result.Result, Bytes: result.Bytes})
			require.Empty(t, s.results)
		})
	}
}

func TestFailedDownloadFreesItsPlaceBeforeThePageHearsOfIt(t *testing.T) {
	s := start(t, &album{behind: "error"})
	s.ask("asset_request", "a", "id", "broken")
	require.Equal(t, "failed", (<-s.results).Result)
	s.settled(0, 0)
}

func TestDownloadRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		request []any
		config  func(*Config)
		want    string
		expires bool
	}{
		"no asset":        {request: []any{"asset_request"}, want: "unsupported download request"},
		"unknown quality": {request: []any{"asset_request", "id", "a", "quality", "raw"}, want: "unsupported download request"},
		"unknown asset":   {request: []any{"asset_request", "id", "unknown"}, want: "asset info unavailable"},
		"backend fails":   {request: []any{"asset_request", "id", "broken"}, want: "transfer failed"},
		"empty album":     {request: []any{"album_download_request"}, want: "album contains no downloadable assets"},
		"limit in use": {request: []any{"asset_request", "id", "a"}, want: "share download limit is currently in use, try again in a moment",
			config: func(c *Config) { c.Quota = &quota{limit: 1, reserved: 1} }},
		"limit reached": {request: []any{"asset_request", "id", "a"}, want: "share has reached its download limit", expires: true,
			config: func(c *Config) { c.Quota = &quota{} }},
		"share expired": {request: []any{"asset_request", "id", "a"}, want: "share has expired", expires: true,
			config: func(c *Config) { c.Expired = func() bool { return true } }},
	} {
		t.Run(name, func(t *testing.T) {
			var expired atomic.Bool
			s := start(t, &album{}, func(c *Config) {
				c.OnExpired = func() { expired.Store(true) }
				if tc.config != nil {
					tc.config(c)
				}
			})
			s.ask(tc.request[0].(string), "a", tc.request[1:]...)
			_, got := s.body(multilane.Bulk)
			if got["type"] == "file_header" {
				_, got = s.body(multilane.Bulk)
			}
			require.Equal(t, fields{"type": "error", "request_id": "a", "message": tc.want}, got)
			s.settled(0, 0)
			require.Eventually(t, func() bool { return expired.Load() == tc.expires }, time.Second, time.Millisecond)
		})
	}
}

// A download whose consumer never finishes must not hold up anything but the
// queue behind it, and cancelling it must free that too.
func TestStuckDownload(t *testing.T) {
	s := start(t, &album{Gallery: Gallery{Items: []GalleryItem{{ID: "thumb"}}}})
	s.expect(multilane.Control, fields{"type": "thumbnail_list"})
	s.Hold(multilane.Bulk)
	s.ask("asset_request", "stuck", "id", "endless:x")
	s.expect(multilane.Bulk, fields{"type": "file_header", "request_id": "stuck"})
	s.ask("asset_request", "never", "id", "b") // cancelled before its header
	s.ask("asset_request", "next", "id", "c")

	s.ask("asset_preview_request", "preview", "id", "picture")
	s.expect(multilane.Media, fields{"type": "asset_preview_header", "request_id": "preview"})
	s.ask("thumbnail_batch_request", "thumbs", "start", 0, "count", 1)
	require.Equal(t, "\x00\x00thumb", string(s.Next(multilane.Thumbs).Data))

	s.ask("cancel", "never")
	s.ask("cancel", "stuck")
	s.settled(1, 0) // the next one holds it, and waits for the window
	s.Release(multilane.Bulk)
	_, header := s.body(multilane.Bulk)
	require.Equal(t, "next", header["request_id"])
	require.Equal(t, "file_header", header["type"])
	require.ElementsMatch(t, []string{"cancelled", "sent"}, []string{(<-s.results).Result, (<-s.results).Result})
}

func TestAlbumPartsCountAsOneDownload(t *testing.T) {
	s := start(t, &album{parts: [][]string{{"first"}, {"second"}}})
	s.ask("album_download_request", "a")
	for i, content := range []string{"first", "second"} {
		header := s.expect(multilane.Bulk, fields{
			"type": "file_header", "request_id": "a", "part_index": i + 1, "part_count": 2, "size": 0, "estimated_size": 9,
		})
		require.Regexp(t, fmt.Sprintf(`^Trip\+%d-\d{8}_\d{6}\.zip$`, i+1), header["name"])
		data, end := s.body(multilane.Bulk)
		require.Equal(t, content, string(data))
		require.EqualValues(t, len(content), end["bytes_sent"])
	}
	s.settled(0, 1)
	require.EqualValues(t, len("firstsecond"), (<-s.results).Bytes)
}

// Chunks carry no id, so each must belong to the newest header before it.
func TestPreviewsAndSeeks(t *testing.T) {
	s := start(t, &album{})
	chunk := func() string {
		got := s.Next(multilane.Media)
		require.Equal(t, multilane.Bytes, got.Kind, "%s", got.Data)
		require.Equal(t, len(got.Data), bytes.Count(got.Data, got.Data[:1]), "one source per chunk")
		return string(got.Data[:1])
	}
	// until skips the running stream's chunks up to the next text message.
	until := func(source string) fields {
		for {
			got := s.Next(multilane.Media)
			if got.Kind == multilane.Text {
				return got.Fields()
			}
			require.Equal(t, source, string(got.Data[:1]))
		}
	}

	s.ask("asset_preview_request", "a", "id", "endless:a", "quality", "video")
	s.expect(multilane.Media, fields{"type": "asset_preview_header", "request_id": "a", "size": 1234, "byte_offset": 0, "mimeType": "video/mp4"})
	require.Equal(t, "a", chunk())

	// A refused seek, or one for another item, leaves the stream running.
	s.ask("asset_preview_seek", "refused", "id", "endless:a", "quality", "video", "start_offset", 404)
	require.Equal(t, fields{"type": "error", "request_id": "refused", "message": "preview seek failed"}, until("a"))
	s.ask("asset_preview_seek", "other", "id", "endless:b", "quality", "video", "start_offset", 5)
	require.Equal(t, "other", until("a")["request_id"])

	// So does one the backend has not answered, until a newer one replaces it.
	s.ask("asset_preview_seek", "slow", "id", "endless:a", "quality", "video", "start_offset", 408)
	s.ask("asset_preview_seek", "b", "id", "endless:a", "quality", "video", "start_offset", 7)
	header := until("a")
	require.Equal(t, "b", header["request_id"])
	require.EqualValues(t, 7, header["byte_offset"])
	require.Equal(t, "7", chunk())

	// A new item replaces everything, even when the page reads nothing meanwhile.
	s.Hold(multilane.Media)
	s.ask("asset_preview_request", "c", "id", "picture")
	s.Release(multilane.Media)
	require.Equal(t, "c", until("7")["request_id"])
	data, end := s.body(multilane.Media)
	require.Equal(t, "picture", string(data))
	require.Equal(t, fields{"type": "end", "request_id": "c", "bytes_sent": 7.0}, end)

	// An item that was sent in full can still be seeked, a closed one cannot.
	s.ask("asset_preview_seek", "d", "id", "picture", "quality", "video", "start_offset", 3)
	s.expect(multilane.Media, fields{"type": "asset_preview_header", "request_id": "d"})
	require.Equal(t, "3", chunk())
	s.ask("cancel", "d")
	s.ask("asset_preview_seek", "e", "id", "picture", "quality", "video", "start_offset", 4)
	require.Equal(t, fields{"type": "error", "request_id": "e", "message": "preview seek failed"}, until("3"))
}

func TestPreviewRequestsDoNotPileUpBehindAFullChannel(t *testing.T) {
	s := start(t, &album{})
	s.ask("asset_preview_request", "a", "id", "endless:a", "quality", "video")
	s.expect(multilane.Media, fields{"type": "asset_preview_header"})
	s.Hold(multilane.Media)
	time.Sleep(200 * time.Millisecond) // the window fills up
	before := runtime.NumGoroutine()
	for i := range 200 {
		s.ask("asset_preview_seek", fmt.Sprint("seek", i), "id", "another")
		s.ask("asset_preview_request", fmt.Sprint("item", i), "id", "endless:b")
	}
	require.Eventually(t, func() bool { return runtime.NumGoroutine() < before+10 }, 5*time.Second, 10*time.Millisecond, "%d more", runtime.NumGoroutine()-before)
}

func TestEmptyAlbumListsNoItems(t *testing.T) {
	require.Contains(t, string(start(t, &album{}).Next(multilane.Control).Data), `"items":[]`)
}

func TestPreviewFailureAfterTheHeader(t *testing.T) {
	s := start(t, &album{})
	s.ask("asset_preview_request", "a", "id", "broken")
	s.expect(multilane.Media, fields{"type": "asset_preview_header"})
	data, end := s.body(multilane.Media)
	require.Equal(t, "half", string(data))
	require.Equal(t, fields{"type": "error", "request_id": "a", "message": "preview failed"}, end)
}

func TestThumbnailBatches(t *testing.T) {
	items := make([]GalleryItem, 10)
	for i := range items {
		items[i].ID = fmt.Sprint("t", i)
	}
	items[4].ID, items[7].ID = "missing", "broken"
	s := start(t, &album{Gallery: Gallery{Items: items}})
	s.expect(multilane.Control, fields{"type": "thumbnail_list"})

	for _, bad := range [][2]int{{-1, 5}, {10, 1}, {0, 0}, {0, maxThumbnailBatch + 1}} {
		s.ask("thumbnail_batch_request", "bad", "start", bad[0], "count", bad[1])
		s.expect(multilane.Thumbs, fields{"type": "error", "request_id": "bad"})
	}
	s.ask("thumbnail_batch_request", "a", "start", 0, "count", 3)
	s.ask("thumbnail_batch_request", "b", "start", 3, "count", 100) // clamped to the gallery
	for _, want := range []struct {
		id           string
		start, count int
		failed       []any
	}{{"a", 0, 3, []any{}}, {"b", 3, 7, []any{4.0, 7.0}}} {
		got := map[int]string{}
		for range want.count - len(want.failed) {
			frame := s.Next(multilane.Thumbs).Data
			got[int(binary.BigEndian.Uint16(frame))] = string(frame[2:])
		}
		for i := want.start; i < want.start+want.count; i++ {
			if i != 4 && i != 7 {
				require.Equal(t, items[i].ID, got[i])
			}
		}
		end := s.expect(multilane.Thumbs, fields{
			"type": "thumbnail_batch_complete", "request_id": want.id, "start": want.start, "count": want.count,
		})
		require.Equal(t, want.failed, end["failed_indices"])
	}
}

func TestLongGalleryIsSentInParts(t *testing.T) {
	items := make([]GalleryItem, maxGalleryItems+5)
	for i := range items {
		items[i] = GalleryItem{ID: fmt.Sprint(i), Name: strings.Repeat("ü", 20)}
	}
	s := start(t, &album{Gallery: Gallery{AlbumName: "Trip", AlbumDescription: "x", Items: items}})
	count, parts := 0, 0
	for more := true; more; parts++ {
		part := s.expect(multilane.Control, fields{"type": "thumbnail_list"})
		for _, item := range part["items"].([]any) {
			require.Equal(t, fmt.Sprint(count), item.(fields)["id"])
			count++
		}
		if more = part["more"].(bool); !more {
			require.Equal(t, "Trip", part["albumName"])
		}
	}
	require.Equal(t, maxGalleryItems, count)
	require.Greater(t, parts, 2)
}

type folder struct{ sha1 string }

func (f folder) ListFiles(path string) ([]cloudwebdav.FileInfo, error) {
	if path != "sub" {
		return nil, errors.New("404")
	}
	return []cloudwebdav.FileInfo{{Name: "a b.txt", RequestPath: "a%20b.txt", Size: 11, ContentType: "text/plain", SHA1: f.sha1}}, nil
}
func (f folder) GetFile(path string, w io.Writer) (int64, error) {
	n, err := io.WriteString(w, path)
	return int64(n), err
}
func (f folder) GetSHA1(string) string { return "from extension" }

func TestFileShares(t *testing.T) {
	for listed, want := range map[string]string{"listed": "listed", "": "from extension"} {
		s := start(t, &album{}, func(c *Config) { c.Gallery, c.Storage = nil, folder{sha1: listed} })
		s.expect(multilane.Control, fields{"type": "hello"})
		s.ask("list_request", "l", "path", "sub")
		require.Len(t, s.expect(multilane.Bulk, fields{"type": "file_list", "request_id": "l"})["files"], 1)
		s.ask("file_request", "f", "path", "sub/a b.txt")
		s.expect(multilane.Bulk, fields{"type": "file_header", "name": "a b.txt", "size": 11, "sha1": want})
		data, _ := s.body(multilane.Bulk)
		require.Equal(t, "sub/a%20b.txt", string(data))
		for path, message := range map[string]string{
			"../secret": "invalid path", "": "invalid path", "sub/none": "file not found: none", "gone/a": "share unavailable",
		} {
			s.ask("file_request", "x", "path", path)
			s.expect(multilane.Bulk, fields{"type": "error", "message": message})
		}
	}
}
