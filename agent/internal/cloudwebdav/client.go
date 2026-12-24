package cloudwebdav

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"time"
)

const propfindBody = `<?xml version="1.0" encoding="UTF-8"?>
<D:propfind xmlns:D="DAV:" xmlns:oc="http://owncloud.org/ns">
  <D:prop>
    <D:displayname/>
    <D:getcontentlength/>
    <D:getcontenttype/>
    <D:resourcetype/>
    <oc:checksums/>
    <oc:fileid/>
  </D:prop>
</D:propfind>`

type Backend string

const (
	BackendOpenCloud Backend = "opencloud"
	BackendNextcloud Backend = "nextcloud"
)

type FileInfo struct {
	Name        string `json:"name"`
	Size        int64  `json:"size"`
	ContentType string `json:"mimeType"`
	IsDir       bool   `json:"isDir"`
	SHA1        string `json:"-"`
	RequestPath string `json:"-"`
}

// Client provides WebDAV access to public shares exposed by ownCloud-lineage servers.
type Client struct {
	baseURL    string
	selfPath   string
	token      string
	password   string
	backend    Backend
	httpClient *http.Client
}

func (c *Client) BaseURL() string { return c.baseURL }

// New creates a WebDAV client for an OpenCloud or Nextcloud public share URL.
func New(shareType, shareURL string, allowedHosts []string, password string) (*Client, error) {
	u, err := url.Parse(shareURL)
	if err != nil {
		return nil, errors.New("invalid share URL")
	}
	if u.Host == "" || !slices.Contains(allowedHosts, u.Host) {
		return nil, fmt.Errorf("host %q not in allowed list", u.Host)
	}

	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	token := parts[len(parts)-1]
	if token == "" {
		return nil, fmt.Errorf("could not extract token from URL")
	}

	var selfPath string
	switch Backend(shareType) {
	case BackendOpenCloud:
		selfPath = "/remote.php/dav/public-files/" + token
	case BackendNextcloud:
		selfPath = "/public.php/dav/files/" + token
	default:
		return nil, fmt.Errorf("unsupported share type %q", shareType)
	}

	return &Client{
		baseURL:  "https://" + u.Host + selfPath,
		selfPath: selfPath,
		token:    token,
		password: password,
		backend:  Backend(shareType),
		httpClient: &http.Client{
			Transport: &http.Transport{
				DialContext:           (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
				TLSHandshakeTimeout:   10 * time.Second,
				ResponseHeaderTimeout: 30 * time.Second,
			},
		},
	}, nil
}

func (c *Client) do(req *http.Request) (*http.Response, error) {
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, c.sanitizeError(err)
	}
	return resp, nil
}

func (c *Client) sanitizeError(err error) error {
	if err == nil {
		return nil
	}
	secrets := []string{c.token, c.password}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		safeURL := redactURL(urlErr.URL, secrets)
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

func redactURL(raw string, secrets []string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "[redacted]"
	}
	u.RawQuery = ""
	u.Fragment = ""
	return redactSecrets(u.String(), secrets)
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

func (c *Client) propfind(subpath, depth string) (*multistatus, error) {
	requestURL := c.baseURL
	if subpath != "" {
		requestURL += "/" + subpath
	}
	req, err := http.NewRequest("PROPFIND", requestURL, strings.NewReader(propfindBody))
	if err != nil {
		return nil, c.sanitizeError(err)
	}
	req.SetBasicAuth(c.token, c.password)
	req.Header.Set("Depth", depth)
	req.Header.Set("Content-Type", "application/xml")

	resp, err := c.do(req)
	if err != nil {
		return nil, fmt.Errorf("PROPFIND request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusMultiStatus {
		return nil, fmt.Errorf("PROPFIND returned HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}
	var ms multistatus
	if err := xml.Unmarshal(body, &ms); err != nil {
		return nil, errors.New("parse XML failed")
	}
	return &ms, nil
}

// ListFiles returns file and directory info for the share at the given subpath.
func (c *Client) ListFiles(subpath string) ([]FileInfo, error) {
	ms, err := c.propfind(subpath, "1")
	if err != nil {
		return nil, err
	}
	selfPath := c.selfPath
	if subpath != "" {
		selfPath += "/" + subpath
	}
	return entriesFromMultistatus(ms, selfPath), nil
}

// GetFile streams the named file to w and returns bytes written.
func (c *Client) GetFile(name string, w io.Writer) (int64, error) {
	requestURL := c.baseURL
	if name != "" {
		requestURL += "/" + name
	}
	req, err := http.NewRequest("GET", requestURL, nil)
	if err != nil {
		return 0, c.sanitizeError(err)
	}
	req.SetBasicAuth(c.token, c.password)

	resp, err := c.do(req)
	if err != nil {
		return 0, fmt.Errorf("GET request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("GET returned HTTP %d", resp.StatusCode)
	}
	return io.Copy(w, resp.Body)
}

// GetRootFileID returns the oc:fileid of the shared resource, trying Depth:0 (folders) then Depth:1 (single files).
func (c *Client) GetRootFileID() (string, error) {
	if fileID, err := c.propfindFileID("0"); err != nil || fileID != "" {
		return fileID, err
	}
	return c.propfindFileID("1")
}

func (c *Client) propfindFileID(depth string) (string, error) {
	ms, err := c.propfind("", depth)
	if err != nil {
		return "", err
	}
	for _, r := range ms.Response {
		href, _ := url.PathUnescape(r.Href)
		if depth == "1" && strings.HasSuffix(href, "/") {
			continue
		}
		if r.Propstat.Prop.FileID != "" {
			return r.Propstat.Prop.FileID, nil
		}
	}
	return "", nil
}

// GetSHA1 fetches the SHA1 checksum for a Nextcloud public share file from the NC extension endpoint.
func (c *Client) GetSHA1(subpath string) string {
	if c.backend != BackendNextcloud {
		return ""
	}
	u, err := url.Parse(c.baseURL)
	if err != nil {
		return ""
	}
	params := url.Values{"token": {c.token}}
	if subpath != "" {
		params.Set("path", subpath)
	}
	endpoint := fmt.Sprintf("https://%s/apps/sharebridge/api/public/share-checksum?%s", u.Host, params.Encode())
	req, err := http.NewRequest("GET", endpoint, nil)
	if err != nil {
		return ""
	}
	resp, err := c.do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	var result struct {
		SHA1 string `json:"sha1"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return ""
	}
	return result.SHA1
}

type multistatus struct {
	XMLName  xml.Name   `xml:"multistatus"`
	Response []response `xml:"response"`
}

type response struct {
	Href     string `xml:"href"`
	Propstat struct {
		Prop struct {
			DisplayName   string `xml:"displayname"`
			ContentLength string `xml:"getcontentlength"`
			ContentType   string `xml:"getcontenttype"`
			ResourceType  struct {
				Collection *struct{} `xml:"collection"`
			} `xml:"resourcetype"`
			Checksums struct {
				Value    string `xml:",chardata"`
				Checksum string `xml:"checksum"`
			} `xml:"checksums"`
			FileID string `xml:"fileid"`
		} `xml:"prop"`
	} `xml:"propstat"`
}

func parsePROPFIND(data []byte, selfPath string) ([]FileInfo, error) {
	var ms multistatus
	if err := xml.Unmarshal(data, &ms); err != nil {
		return nil, fmt.Errorf("parse XML: %w", err)
	}
	return entriesFromMultistatus(&ms, selfPath), nil
}

func entriesFromMultistatus(ms *multistatus, selfPath string) []FileInfo {
	cleanSelf := path.Clean(selfPath)
	var files []FileInfo
	for _, r := range ms.Response {
		href, _ := url.PathUnescape(r.Href)
		cleanHref := path.Clean(href)
		prop := r.Propstat.Prop

		if prop.ResourceType.Collection != nil {
			if cleanHref != cleanSelf {
				files = append(files, FileInfo{Name: path.Base(href), IsDir: true})
			}
			continue
		}

		name := path.Base(href)
		requestPath := strings.TrimPrefix(strings.TrimPrefix(cleanHref, cleanSelf), "/")
		if cleanHref == cleanSelf {
			requestPath = ""
			if prop.DisplayName != "" {
				name = prop.DisplayName
			}
		}
		if name == "" || name == "." {
			continue
		}

		var size int64
		if prop.ContentLength != "" {
			fmt.Sscanf(prop.ContentLength, "%d", &size)
		}
		cs := prop.Checksums.Checksum
		if cs == "" {
			cs = strings.TrimSpace(prop.Checksums.Value)
		}
		files = append(files, FileInfo{
			Name:        name,
			Size:        size,
			ContentType: prop.ContentType,
			SHA1:        extractSHA1(cs),
			RequestPath: requestPath,
		})
	}
	return files
}

func extractSHA1(checksumStr string) string {
	for _, token := range strings.Fields(checksumStr) {
		if hex, ok := strings.CutPrefix(token, "SHA1:"); ok {
			return strings.ToLower(hex)
		}
	}
	return ""
}
