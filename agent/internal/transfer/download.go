package transfer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"path"
	"strings"
	"sync"
	"time"

	"sharebridge/agent/internal/multilane"
)

// errRefused carries a message meant for the recipient.
type errRefused string

func (e errRefused) Error() string { return string(e) }

// file is one part of a download: a header and where its bytes come from.
type file struct {
	header  message
	produce func(context.Context, io.Writer) error
}

// download answers one request on the bulk channel. All of it goes there, so the
// page sees the header before the bytes and the end after them.
func (m *manager) download(j *job) {
	if m.expired(j.ctx, multilane.Bulk, j.RequestID) {
		return
	}
	if j.Type == "list_request" {
		m.list(j)
		return
	}
	if !m.Quota.ReserveDownload() {
		if !m.Quota.QuotaExhausted() {
			m.sendError(j.ctx, multilane.Bulk, j.RequestID, "share download limit is currently in use, try again in a moment")
			return
		}
		m.sendError(j.ctx, multilane.Bulk, j.RequestID, "share has reached its download limit")
		if m.OnExpired != nil {
			m.OnExpired()
		}
		return
	}
	d := &openDownload{manager: m, Download: Download{Start: time.Now()}}

	err := m.stream(j, d)
	switch {
	case err == nil:
	case m.ctx.Err() == nil && j.ctx.Err() != nil:
		d.finish("cancelled")
	default:
		log.Printf("transfer: download failed request_id=%s: %v", j.RequestID, err)
		text := "transfer failed"
		var refused errRefused
		if errors.As(err, &refused) {
			text = refused.Error()
		}
		d.finish("failed") // first, as a page that gives no credit holds up the error
		m.sendError(j.ctx, multilane.Bulk, j.RequestID, text)
	}
}

func (m *manager) stream(j *job, d *openDownload) error {
	files, err := m.resolve(j, d)
	if err != nil {
		return err
	}
	for i, f := range files {
		f.header["type"], f.header["request_id"] = "file_header", j.RequestID
		if err := m.send(j.ctx, multilane.Bulk, f.header); err != nil {
			return err
		}
		src := open(j.ctx, f.produce)
		sent, err := m.copyChunks(j.ctx, multilane.Bulk, src, nil)
		src.Close()
		d.Bytes += sent
		if err != nil {
			return err
		}
		if i == len(files)-1 {
			// The page has it all now, so what it says or withholds from here on must
			// not decide whether this counts.
			d.finish("sent")
		}
		if err := m.sendEnd(j.ctx, multilane.Bulk, j.RequestID, sent); err != nil {
			return err
		}
	}
	return nil
}

func (m *manager) resolve(j *job, d *openDownload) ([]file, error) {
	switch j.Type {
	case "file_request":
		return m.resolveFile(j, d)
	case "album_download_request":
		return m.resolveAlbum(j, d)
	default:
		return m.resolveAsset(j, d)
	}
}

func (m *manager) resolveAsset(j *job, d *openDownload) ([]file, error) {
	quality := j.Quality
	if quality == "" {
		quality = "original"
	}
	if m.Gallery == nil || j.ID == "" || (quality != "original" && quality != "thumbnail" && quality != "video") {
		return nil, errRefused("unsupported download request")
	}
	if quality == "original" {
		d.ItemType = "file"
	}
	name, size, mimeType, err := m.Gallery.GetAssetInfo(j.ctx, j.ID)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errRefused("asset info unavailable"), err)
	}
	d.ItemName = name
	return []file{{
		header: message{"name": name, "size": size, "mimeType": mimeType},
		produce: func(ctx context.Context, w io.Writer) error {
			if quality == "thumbnail" {
				_, err := m.Gallery.GetThumbnail(ctx, j.ID, w)
				return err
			}
			_, err := m.Gallery.GetAsset(ctx, j.ID, quality, w)
			return err
		},
	}}, nil
}

// resolveAlbum returns the ZIP parts of the album. They count as one download.
func (m *manager) resolveAlbum(j *job, d *openDownload) ([]file, error) {
	d.ItemType = "album"
	backend, ok := m.Gallery.(AlbumDownloadBackend)
	if !ok {
		return nil, errRefused("album download unavailable")
	}
	album, err := backend.GetAlbumDownload(j.ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errRefused("album download unavailable"), err)
	}
	if len(album.Archives) == 0 {
		return nil, errRefused("album contains no downloadable assets")
	}
	d.ItemName = album.AlbumName
	stamp := time.Now().Format("20060102_150405")
	files := make([]file, len(album.Archives))
	for i, archive := range album.Archives {
		suffix := ""
		if len(files) > 1 {
			suffix = fmt.Sprintf("+%d", i+1)
		}
		files[i] = file{
			header: message{
				"name": album.AlbumName + suffix + "-" + stamp + ".zip", "mimeType": "application/zip",
				"size": 0, "estimated_size": archive.EstimatedSize, "part_index": i + 1, "part_count": len(files),
			},
			produce: func(ctx context.Context, w io.Writer) error {
				_, err := backend.StreamAlbumArchive(ctx, archive.AssetIDs, w)
				return err
			},
		}
	}
	return files, nil
}

func (m *manager) resolveFile(j *job, d *openDownload) ([]file, error) {
	if m.Storage == nil || j.Path == "" || strings.Contains(j.Path, "..") {
		return nil, errRefused("invalid path")
	}
	dir, name := path.Dir(j.Path), path.Base(j.Path)
	if dir == "." {
		dir = ""
	}
	d.ItemName, d.ItemType = name, "file"
	files, err := m.Storage.ListFiles(dir)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errRefused("share unavailable"), err)
	}
	for _, info := range files {
		if info.Name != name {
			continue
		}
		header := message{"name": name, "size": info.Size, "mimeType": info.ContentType}
		sha1 := info.SHA1
		if sha1 == "" {
			// Nextcloud public shares have no checksum in PROPFIND.
			sha1 = m.Storage.GetSHA1(j.Path)
		}
		if sha1 != "" {
			header["sha1"] = sha1
		}
		requestPath := info.RequestPath
		if requestPath != "" && dir != "" {
			requestPath = path.Join(dir, requestPath)
		}
		return []file{{header: header, produce: func(_ context.Context, w io.Writer) error {
			_, err := m.Storage.GetFile(requestPath, w)
			return err
		}}}, nil
	}
	return nil, errRefused("file not found: " + name)
}

func (m *manager) list(j *job) {
	if m.Storage == nil {
		m.sendError(j.ctx, multilane.Bulk, j.RequestID, "share unavailable")
		return
	}
	files, err := m.Storage.ListFiles(j.Path)
	if err != nil {
		log.Printf("transfer: list files: %v", err)
		m.sendError(j.ctx, multilane.Bulk, j.RequestID, "share unavailable")
		return
	}
	_ = m.send(j.ctx, multilane.Bulk, message{"type": "file_list", "request_id": j.RequestID, "files": files})
}

// openDownload holds a place under the share's download limit until it finishes.
type openDownload struct {
	Download
	manager *manager
	once    sync.Once
}

// finish settles the download once; the first result counts.
func (d *openDownload) finish(result string) {
	d.once.Do(func() {
		if result == "sent" {
			d.manager.Quota.CompleteDownload()
		} else {
			d.manager.Quota.ReleaseDownload()
		}
		d.Result, d.End = result, time.Now()
		// These write to disk and the network, which the control handler must not wait for.
		go func() {
			if result == "sent" && d.manager.OnDownloadComplete != nil {
				d.manager.OnDownloadComplete(d.Bytes)
			}
			// Thumbnails and transcoded previews are not listed as downloads.
			if d.ItemType != "" && d.manager.OnDownloadEnded != nil {
				d.manager.OnDownloadEnded(d.Download)
			}
		}()
	})
}
