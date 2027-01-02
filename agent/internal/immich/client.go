package immich

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Config struct {
	BaseURL     string
	AllowedHost string
	APIKey      string
	ShareKey    string
	Password    string
}

type Client struct {
	baseURL       *url.URL
	allowed       string
	apiKey        string
	shareKey      string
	passwordMu    sync.Mutex
	password      string
	httpClient    *http.Client
	versionMu     sync.Mutex
	version       serverVersion
	versionLoaded bool
	versionDone   chan struct{}
}

type serverVersion struct {
	Major      int  `json:"major"`
	Minor      int  `json:"minor"`
	Patch      int  `json:"patch"`
	Prerelease *int `json:"prerelease"`
}

type SharedLink struct {
	ExpiresAt time.Time `json:"expiresAt"`
	Key       string    `json:"key"`
	Password  string    `json:"password"`
	Type      string    `json:"type"`
	Album     *Album    `json:"album"`
	Assets    []Asset   `json:"assets"`
}

type Album struct {
	ID          string `json:"id"`
	Name        string `json:"albumName"`
	Description string `json:"description"`
}

type Asset struct {
	ID               string        `json:"id"`
	OriginalFileName string        `json:"originalFileName"`
	OriginalMimeType string        `json:"originalMimeType"`
	Type             string        `json:"type"`
	Duration         assetDuration `json:"duration"`
	Checksum         string        `json:"checksum"`
	ExifInfo         *ExifInfo     `json:"exifInfo"`
}

// assetDuration accepts both Immich's legacy timestamp strings and integer milliseconds.
type assetDuration struct {
	legacy       string
	milliseconds *float64
}

func (d assetDuration) MarshalJSON() ([]byte, error) {
	if d.milliseconds != nil {
		return json.Marshal(*d.milliseconds)
	}
	if d.legacy != "" {
		return json.Marshal(d.legacy)
	}
	return []byte("null"), nil
}

func (d *assetDuration) UnmarshalJSON(data []byte) error {
	if bytes.Equal(data, []byte("null")) {
		*d = assetDuration{}
		return nil
	}
	if len(data) > 0 && data[0] == '"' {
		var legacy string
		if err := json.Unmarshal(data, &legacy); err != nil {
			return fmt.Errorf("decode duration string: %w", err)
		}
		*d = assetDuration{legacy: legacy}
		return nil
	}
	var ms float64
	if err := json.Unmarshal(data, &ms); err != nil {
		return fmt.Errorf("duration must be a string, number, or null: %w", err)
	}
	if ms < 0 || math.IsInf(ms, 0) || math.IsNaN(ms) || math.Trunc(ms) != ms {
		return fmt.Errorf("duration milliseconds must be a non-negative integer")
	}
	*d = assetDuration{milliseconds: &ms}
	return nil
}

func (d assetDuration) seconds() *float64 {
	if d.milliseconds != nil {
		s := *d.milliseconds / 1000
		return &s
	}
	return parseDurationSeconds(d.legacy)
}

type ExifInfo struct {
	ExifImageWidth  int   `json:"exifImageWidth"`
	ExifImageHeight int   `json:"exifImageHeight"`
	FileSizeInByte  int64 `json:"fileSizeInByte"`
}

func (a Asset) FileSize() int64 {
	if a.ExifInfo != nil {
		return a.ExifInfo.FileSizeInByte
	}
	return 0
}

func (s SharedLink) IsPasswordProtected() bool { return s.Password != "" }

type Gallery struct {
	AlbumName        string
	AlbumDescription string
	Items            []GalleryItem
}

type GalleryItem struct {
	ID       string
	Name     string
	MimeType string
	Width    int
	Height   int
	Size     int64
	Duration *float64
	SHA1     string
}

type DownloadArchive struct {
	AssetIDs []string `json:"assetIds"`
	Size     int64    `json:"size"`
}

type AlbumDownload struct {
	AlbumName string
	TotalSize int64             `json:"totalSize"`
	Archives  []DownloadArchive `json:"archives"`
}

const maxHTTPErrorBody = 4 * 1024

func New(cfg Config) (*Client, error) {
	baseURL, err := url.Parse(cfg.BaseURL)
	if err != nil {
		return nil, errors.New("invalid Immich server URL")
	}
	if (baseURL.Scheme != "http" && baseURL.Scheme != "https") || baseURL.Hostname() == "" || baseURL.User != nil || baseURL.RawQuery != "" || baseURL.Fragment != "" {
		return nil, fmt.Errorf("invalid Immich server URL")
	}
	if cfg.AllowedHost == "" {
		cfg.AllowedHost = baseURL.Host
	}
	if !hostAllowed(baseURL.Host, cfg.AllowedHost) {
		return nil, fmt.Errorf("host %q not allowed", baseURL.Host)
	}

	if baseURL.Scheme == "http" && !strings.EqualFold(baseURL.Hostname(), "localhost") && !net.ParseIP(baseURL.Hostname()).IsLoopback() {
		return nil, errors.New("Immich requires HTTPS outside loopback")
	}

	return &Client{
		baseURL:  baseURL,
		allowed:  cfg.AllowedHost,
		apiKey:   cfg.APIKey,
		shareKey: cfg.ShareKey,
		password: cfg.Password,
		httpClient: &http.Client{
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 10 || (baseURL.Scheme == "https" && req.URL.Scheme != "https") || !hostAllowed(req.URL.Host, cfg.AllowedHost) {
					return fmt.Errorf("redirect host %q not allowed", req.URL.Host)
				}
				return nil
			},
			Transport: &http.Transport{
				DialContext:           (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
				TLSHandshakeTimeout:   10 * time.Second,
				ResponseHeaderTimeout: 30 * time.Second,
			},
		},
	}, nil
}

func hostAllowed(got, allowed string) bool {
	if allowed == "" {
		return false
	}
	return strings.EqualFold(strings.TrimSuffix(got, "."), strings.TrimSuffix(allowed, "."))
}

// PollShares lists all shared links (authenticated with API key).
func (c *Client) PollShares(ctx context.Context) ([]SharedLink, error) {
	log.Printf("immich poll: GET /api/shared-links host=%s", c.baseURL.Host)
	req, err := c.newRequest(ctx, http.MethodGet, "/api/shared-links", false, nil)
	if err != nil {
		return nil, err
	}
	if c.apiKey != "" {
		req.Header.Set("x-api-key", c.apiKey)
	}
	var shares []SharedLink
	if err := c.doJSONStatus(req, http.StatusOK, &shares); err != nil {
		return nil, err
	}
	if shares == nil {
		return nil, fmt.Errorf("missing Immich share list")
	}
	log.Printf("immich poll: loaded %d shared links", len(shares))
	return shares, nil
}

// ValidatePassword tries the Immich share endpoint with a password.
func (c *Client) ValidatePassword(ctx context.Context, password string) (bool, error) {
	log.Printf("immich auth: validating password share=%s", redactKey(c.shareKey))
	u := c.resolvePath("/api/shared-links/me", true)
	q := u.Query()
	q.Set("password", password)
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return false, c.sanitizeError(err, password)
	}
	resp, err := c.do(req, password)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		log.Printf("immich auth: rejected password status=%d share=%s", resp.StatusCode, redactKey(c.shareKey))
		return false, nil
	}
	c.passwordMu.Lock()
	c.password = password
	c.passwordMu.Unlock()
	log.Printf("immich auth: password accepted share=%s", redactKey(c.shareKey))
	return true, nil
}

// ListGallery returns the album gallery for the shared link.
func (c *Client) ListGallery(ctx context.Context) (Gallery, error) {
	link, err := c.getSharedLink(ctx)
	if err != nil {
		return Gallery{}, err
	}
	var albumID, albumName string
	if link.Album != nil {
		albumID, albumName = link.Album.ID, link.Album.Name
	}
	log.Printf("immich gallery: share=%s type=%s album_id=%s album_name=%q inline_assets=%d",
		redactKey(c.shareKey), link.Type, albumID, albumName, len(link.Assets))

	assets := link.Assets
	if len(assets) == 0 && strings.EqualFold(link.Type, "ALBUM") && albumID != "" {
		if assets, err = c.loadAlbumAssets(ctx, albumID); err != nil {
			return Gallery{}, err
		}
	}

	gallery := Gallery{Items: make([]GalleryItem, 0, len(assets))}
	if link.Album != nil {
		gallery.AlbumName = link.Album.Name
		gallery.AlbumDescription = link.Album.Description
	}
	for _, asset := range assets {
		gallery.Items = append(gallery.Items, galleryItemFromAsset(asset))
	}
	log.Printf("immich gallery: share=%s produced %d items", redactKey(c.shareKey), len(gallery.Items))
	return gallery, nil
}

func (c *Client) loadAlbumAssets(ctx context.Context, albumID string) ([]Asset, error) {
	if version, err := c.getServerVersion(ctx); err == nil {
		if version.Major >= 3 {
			log.Printf("immich gallery: using paginated asset search API (Immich v3-compatible)")
			return c.searchAlbumAssets(ctx, albumID)
		}
		log.Printf("immich gallery: using legacy album assets API (Immich v2-compatible)")
		return c.listAlbumAssets(ctx, albumID)
	} else {
		log.Printf("immich gallery: server version detection failed, using capability fallback: %v", err)
	}

	assets, legacyErr := c.listAlbumAssets(ctx, albumID)
	if legacyErr == nil && len(assets) > 0 {
		log.Printf("immich gallery: capability fallback selected legacy album assets API")
		return assets, nil
	}
	if legacyErr != nil {
		log.Printf("immich gallery: legacy album API failed, trying paginated asset search API: %v", legacyErr)
	} else {
		log.Printf("immich gallery: legacy album response empty, trying paginated asset search API")
	}
	searchAssets, searchErr := c.searchAlbumAssets(ctx, albumID)
	if searchErr != nil && legacyErr != nil {
		return nil, fmt.Errorf("legacy album API failed: %v; paginated asset search API failed: %w", legacyErr, searchErr)
	}
	return searchAssets, searchErr
}

func (c *Client) getServerVersion(ctx context.Context) (serverVersion, error) {
	for {
		c.versionMu.Lock()
		if c.versionLoaded {
			v := c.version
			c.versionMu.Unlock()
			return v, nil
		}
		if c.versionDone != nil {
			done := c.versionDone
			c.versionMu.Unlock()
			select {
			case <-done:
				continue
			case <-ctx.Done():
				return serverVersion{}, ctx.Err()
			}
		}
		done := make(chan struct{})
		c.versionDone = done
		c.versionMu.Unlock()

		var version serverVersion
		err := c.doJSONRequest(ctx, http.MethodGet, "/api/server/version", false, nil, http.StatusOK, &version)
		c.versionMu.Lock()
		if err == nil {
			c.version = version
			c.versionLoaded = true
		}
		c.versionDone = nil
		close(done)
		c.versionMu.Unlock()
		if err != nil {
			return serverVersion{}, err
		}
		log.Printf("immich api: detected server version %d.%d.%d", version.Major, version.Minor, version.Patch)
		return version, nil
	}
}

func (c *Client) GetAlbumDownloadInfo(ctx context.Context) (AlbumDownload, error) {
	link, err := c.getSharedLink(ctx)
	if err != nil {
		return AlbumDownload{}, err
	}
	if !strings.EqualFold(link.Type, "ALBUM") || link.Album == nil || link.Album.ID == "" {
		return AlbumDownload{}, fmt.Errorf("shared link is not an album")
	}

	result := AlbumDownload{AlbumName: link.Album.Name}
	body := struct {
		AlbumID string `json:"albumId"`
	}{AlbumID: link.Album.ID}
	if err := c.doJSONRequest(ctx, http.MethodPost, "/api/download/info", true, body, http.StatusCreated, &result); err != nil {
		return AlbumDownload{}, err
	}
	return result, nil
}

func (c *Client) DownloadArchive(ctx context.Context, assetIDs []string, w io.Writer) (int64, error) {
	body := struct {
		AssetIDs []string `json:"assetIds"`
		Edited   bool     `json:"edited"`
	}{AssetIDs: assetIDs, Edited: true}
	req, err := c.newRequest(ctx, http.MethodPost, "/api/download/archive", true, body)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Accept", "application/octet-stream")

	resp, err := c.do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, responseStatusError(req, resp)
	}
	return io.Copy(w, resp.Body)
}

func (c *Client) getSharedLink(ctx context.Context) (SharedLink, error) {
	log.Printf("immich gallery: GET /api/shared-links/me share=%s", redactKey(c.shareKey))
	var link SharedLink
	if err := c.doJSONRequest(ctx, http.MethodGet, "/api/shared-links/me", true, nil, http.StatusOK, &link); err != nil {
		return SharedLink{}, err
	}
	return link, nil
}

func (c *Client) listAlbumAssets(ctx context.Context, albumID string) ([]Asset, error) {
	log.Printf("immich gallery: GET /api/albums/%s share=%s", albumID, redactKey(c.shareKey))
	var album struct {
		Assets []Asset `json:"assets"`
	}
	if err := c.doJSONRequest(ctx, http.MethodGet, "/api/albums/"+albumID, true, nil, http.StatusOK, &album); err != nil {
		return nil, err
	}
	log.Printf("immich gallery: album_id=%s returned %d assets", albumID, len(album.Assets))
	return album.Assets, nil
}

func (c *Client) searchAlbumAssets(ctx context.Context, albumID string) ([]Asset, error) {
	const pageSize = 1000
	page := 1
	seenPages := map[int]bool{}
	var assets []Asset
	for {
		if seenPages[page] {
			return nil, fmt.Errorf("Immich search pagination repeated page %d", page)
		}
		seenPages[page] = true

		body := struct {
			AlbumIDs []string `json:"albumIds"`
			Page     int      `json:"page"`
			Size     int      `json:"size"`
			WithExif bool     `json:"withExif"`
		}{AlbumIDs: []string{albumID}, Page: page, Size: pageSize, WithExif: true}
		var result struct {
			Assets struct {
				Items    []Asset `json:"items"`
				NextPage *string `json:"nextPage"`
			} `json:"assets"`
		}
		if err := c.doJSONRequest(ctx, http.MethodPost, "/api/search/metadata", true, body, http.StatusOK, &result); err != nil {
			return nil, err
		}
		assets = append(assets, result.Assets.Items...)
		log.Printf("immich gallery: search page=%d returned=%d accumulated=%d", page, len(result.Assets.Items), len(assets))
		if result.Assets.NextPage == nil {
			log.Printf("immich gallery: paginated asset search complete album_id=%s assets=%d", albumID, len(assets))
			return assets, nil
		}
		nextPage, err := strconv.Atoi(*result.Assets.NextPage)
		if err != nil || nextPage < 1 {
			return nil, fmt.Errorf("invalid Immich search nextPage %q", *result.Assets.NextPage)
		}
		page = nextPage
	}
}

func galleryItemFromAsset(asset Asset) GalleryItem {
	item := GalleryItem{
		ID:       asset.ID,
		Name:     asset.OriginalFileName,
		MimeType: asset.OriginalMimeType,
		Size:     asset.FileSize(),
		Duration: asset.Duration.seconds(),
		SHA1:     decodeBase64SHA1(asset.Checksum),
	}
	if asset.ExifInfo != nil {
		item.Width = asset.ExifInfo.ExifImageWidth
		item.Height = asset.ExifInfo.ExifImageHeight
	}
	return item
}

func (c *Client) GetThumbnail(ctx context.Context, id string, w io.Writer) (int64, error) {
	u, err := c.assetURL(id, "/thumbnail")
	if err != nil {
		return 0, err
	}
	return c.getAsset(ctx, u.String(), 0, w)
}

func (c *Client) GetPreview(ctx context.Context, id string, w io.Writer) (int64, error) {
	u, err := c.assetURL(id, "/thumbnail")
	if err != nil {
		return 0, err
	}
	q := u.Query()
	q.Set("size", "preview")
	u.RawQuery = q.Encode()
	return c.getAsset(ctx, u.String(), 0, w)
}

func (c *Client) GetAssetInfo(ctx context.Context, id string) (Asset, error) {
	u, err := c.assetURL(id, "")
	if err != nil {
		return Asset{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return Asset{}, err
	}
	var asset Asset
	if err := c.doJSONStatus(req, http.StatusOK, &asset); err != nil {
		return Asset{}, err
	}
	return asset, nil
}

func (c *Client) GetFile(ctx context.Context, id string, w io.Writer) (int64, error) {
	u, err := c.assetURL(id, "/original")
	if err != nil {
		return 0, err
	}
	return c.getAsset(ctx, u.String(), 0, w)
}

func (c *Client) GetVideoPlayback(ctx context.Context, id string, w io.Writer) (int64, error) {
	u, err := c.assetURL(id, "/video/playback")
	if err != nil {
		return 0, err
	}
	return c.getAsset(ctx, u.String(), 0, w)
}

func (c *Client) GetVideoPlaybackRange(ctx context.Context, id string, startOffset int64, w io.Writer) (int64, error) {
	u, err := c.assetURL(id, "/video/playback")
	if err != nil {
		return 0, err
	}
	return c.getAsset(ctx, u.String(), startOffset, w)
}

func (c *Client) HeadVideoPlayback(ctx context.Context, id string) (int64, error) {
	u, err := c.assetURL(id, "/video/playback")
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, u.String(), nil)
	if err != nil {
		return 0, c.sanitizeError(err)
	}
	resp, err := c.do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("HEAD /video/playback returned HTTP %d", resp.StatusCode)
	}
	return resp.ContentLength, nil
}

func (c *Client) getAsset(ctx context.Context, rawURL string, startOffset int64, w io.Writer) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return 0, c.sanitizeError(err)
	}
	if startOffset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", startOffset))
	}
	resp, err := c.do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
		return 0, fmt.Errorf("range not satisfiable: start_offset=%d", startOffset)
	}
	if startOffset > 0 {
		if resp.StatusCode != http.StatusPartialContent {
			return 0, fmt.Errorf("expected HTTP 206 for range request start_offset=%d, got HTTP %d", startOffset, resp.StatusCode)
		}
		if err := validateContentRangeStart(resp.Header.Get("Content-Range"), startOffset); err != nil {
			return 0, err
		}
	} else if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return 0, responseStatusError(req, resp)
	}
	return io.Copy(w, resp.Body)
}

func validateContentRangeStart(header string, expectedStart int64) error {
	unit, rangeAndTotal, ok := strings.Cut(strings.TrimSpace(header), " ")
	if !ok || !strings.EqualFold(unit, "bytes") {
		return fmt.Errorf("invalid Content-Range for start_offset=%d", expectedStart)
	}
	rangeSpec, totalSpec, ok := strings.Cut(rangeAndTotal, "/")
	if !ok {
		return fmt.Errorf("invalid Content-Range for start_offset=%d", expectedStart)
	}
	startStr, endStr, ok := strings.Cut(rangeSpec, "-")
	if !ok || startStr == "" || endStr == "" {
		return fmt.Errorf("invalid Content-Range for start_offset=%d", expectedStart)
	}
	start, err := strconv.ParseInt(startStr, 10, 64)
	if err != nil || start < 0 {
		return fmt.Errorf("invalid Content-Range for start_offset=%d", expectedStart)
	}
	end, err := strconv.ParseInt(endStr, 10, 64)
	if err != nil || end < start {
		return fmt.Errorf("invalid Content-Range for start_offset=%d", expectedStart)
	}
	if totalSpec != "*" {
		total, err := strconv.ParseInt(totalSpec, 10, 64)
		if err != nil || total <= end {
			return fmt.Errorf("invalid Content-Range for start_offset=%d", expectedStart)
		}
	}
	if start != expectedStart {
		return fmt.Errorf("unexpected Content-Range start %d for start_offset=%d", start, expectedStart)
	}
	return nil
}

func (c *Client) resolvePath(path string, withShareParams bool) *url.URL {
	u := c.baseURL.ResolveReference(&url.URL{Path: path})
	if withShareParams {
		c.addSharedLinkParams(u)
	}
	return u
}

func (c *Client) newRequest(ctx context.Context, method, path string, withShareParams bool, body any) (*http.Request, error) {
	var bodyReader io.Reader
	if body != nil {
		payload, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		bodyReader = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.resolvePath(path, withShareParams).String(), bodyReader)
	if err != nil {
		return nil, c.sanitizeError(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, nil
}

func (c *Client) doJSONRequest(ctx context.Context, method, path string, withShareParams bool, body any, status int, out any) error {
	req, err := c.newRequest(ctx, method, path, withShareParams, body)
	if err != nil {
		return err
	}
	return c.doJSONStatus(req, status, out)
}

func (c *Client) do(req *http.Request, extraSecrets ...string) (*http.Response, error) {
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, c.sanitizeError(err, extraSecrets...)
	}
	return resp, nil
}

func (c *Client) sanitizeError(err error, extraSecrets ...string) error {
	if err == nil {
		return nil
	}
	c.passwordMu.Lock()
	password := c.password
	c.passwordMu.Unlock()

	secrets := make([]string, 0, 3+len(extraSecrets))
	secrets = append(secrets, c.apiKey, c.shareKey, password)
	secrets = append(secrets, extraSecrets...)

	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		safeURL := redactSecrets(redactURLQuery(urlErr.URL), secrets)
		inner := urlErr.Err
		if inner != nil {
			redacted := redactSecrets(inner.Error(), secrets)
			if redacted != inner.Error() {
				switch {
				case errors.Is(inner, context.DeadlineExceeded):
					inner = context.DeadlineExceeded
				case errors.Is(inner, context.Canceled):
					inner = context.Canceled
				default:
					inner = errors.New(redacted)
				}
			}
		}
		return &url.Error{Op: urlErr.Op, URL: safeURL, Err: inner}
	}
	redacted := redactSecrets(err.Error(), secrets)
	if redacted != err.Error() {
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			return context.DeadlineExceeded
		case errors.Is(err, context.Canceled):
			return context.Canceled
		default:
			return errors.New(redacted)
		}
	}
	return err
}

func redactURLQuery(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "[redacted]"
	}
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

func redactSecrets(msg string, secrets []string) string {
	for _, s := range secrets {
		if s == "" {
			continue
		}
		msg = strings.ReplaceAll(msg, s, "REDACTED")
		msg = strings.ReplaceAll(msg, url.QueryEscape(s), "REDACTED")
		msg = strings.ReplaceAll(msg, url.PathEscape(s), "REDACTED")
	}
	return msg
}

func (c *Client) doJSONStatus(req *http.Request, status int, out any) error {
	resp, err := c.do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != status {
		return responseStatusError(req, resp)
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return errors.New("decode response failed")
	}
	return nil
}

func responseStatusError(req *http.Request, resp *http.Response) error {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxHTTPErrorBody))
	return fmt.Errorf("%s %s returned HTTP %d", req.Method, req.URL.Path, resp.StatusCode)
}

func (c *Client) addSharedLinkParams(u *url.URL) {
	q := u.Query()
	q.Set("key", c.shareKey)
	c.passwordMu.Lock()
	password := c.password
	c.passwordMu.Unlock()
	if password != "" {
		q.Set("password", password)
	}
	u.RawQuery = q.Encode()
}

func validateAssetID(id string) error {
	if id == "" || len(id) > 128 {
		return errors.New("invalid asset id")
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !isAlphaNum && c != '-' && c != '_' {
			return errors.New("invalid asset id")
		}
	}
	return nil
}

func (c *Client) assetURL(id, suffix string) (*url.URL, error) {
	if err := validateAssetID(id); err != nil {
		return nil, err
	}
	u := c.baseURL.ResolveReference(&url.URL{
		Path:    "/api/assets/" + id + suffix,
		RawPath: "/api/assets/" + url.PathEscape(id) + suffix,
	})
	c.addSharedLinkParams(u)
	return u, nil
}

func decodeBase64SHA1(input string) string {
	raw, err := base64.StdEncoding.DecodeString(input)
	if err != nil || len(raw) != 20 {
		return ""
	}
	return hex.EncodeToString(raw)
}

func parseDurationSeconds(input string) *float64 {
	parts := strings.Split(input, ":")
	if len(parts) != 3 {
		return nil
	}
	hours, err1 := strconv.Atoi(parts[0])
	minutes, err2 := strconv.Atoi(parts[1])
	seconds, err3 := strconv.ParseFloat(parts[2], 64)
	if err1 != nil || err2 != nil || err3 != nil {
		return nil
	}
	total := float64(hours*3600+minutes*60) + seconds
	return &total
}

func redactKey(key string) string {
	if key == "" {
		return "<empty>"
	}
	if len(key) <= 8 {
		return key
	}
	return key[:8] + "..."
}
