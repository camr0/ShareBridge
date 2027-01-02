package transfer

import (
	"context"
	"io"
	"time"

	"sharebridge/agent/internal/cloudwebdav"
)

type StorageBackend interface {
	ListFiles(subpath string) ([]cloudwebdav.FileInfo, error)
	GetFile(filePath string, w io.Writer) (int64, error)
	GetSHA1(subpath string) string
}

type GalleryBackend interface {
	ListGallery(ctx context.Context) (Gallery, error)
	GetThumbnail(ctx context.Context, id string, w io.Writer) (int64, error)
	GetAsset(ctx context.Context, id string, quality string, w io.Writer) (int64, error)
	GetAssetInfo(ctx context.Context, id string) (string, int64, string, error) // name, size, mimeType
	HeadVideoPlayback(ctx context.Context, id string) (int64, error)            // Content-Length of transcoded video (0 if unknown)
	GetAssetRange(ctx context.Context, id string, quality string, startOffset int64, w io.Writer) (int64, error)
}

type AlbumDownloadBackend interface {
	GetAlbumDownload(ctx context.Context) (AlbumDownload, error)
	StreamAlbumArchive(ctx context.Context, assetIDs []string, w io.Writer) (int64, error)
}

type AlbumArchive struct {
	AssetIDs      []string
	EstimatedSize int64
}

type AlbumDownload struct {
	AlbumName string
	TotalSize int64
	Archives  []AlbumArchive
}

type Gallery struct {
	AlbumName        string        `json:"albumName"`
	AlbumDescription string        `json:"albumDescription"`
	Items            []GalleryItem `json:"items"`
}

type GalleryItem struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	MimeType string   `json:"mimeType"`
	Width    int      `json:"width"`
	Height   int      `json:"height"`
	Size     int64    `json:"size"`
	Duration *float64 `json:"duration"`
	SHA1     string   `json:"sha1,omitempty"`
}

type Download struct {
	ItemName, ItemType, Result string
	Start, End                 time.Time
	Bytes                      int64
}

// DownloadQuota enforces share-wide download limits across concurrent requests
// and multiple browser connections.
type DownloadQuota interface {
	QuotaExhausted() bool
	ReserveDownload() bool
	CompleteDownload()
	ReleaseDownload()
}
