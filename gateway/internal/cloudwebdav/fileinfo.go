package cloudwebdav

// FileInfo describes a file or directory exposed by a storage backend.
type FileInfo struct {
	Name        string `json:"name"`
	Size        int64  `json:"size"`
	ContentType string `json:"mimeType"`
	IsDir       bool   `json:"isDir"`
	SHA1        string `json:"-"`
	RequestPath string `json:"-"`
}
