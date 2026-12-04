// Package workload is the synthetic live workload of 4015 Filestorage:
// it uploads, downloads and lists small blobs on a loop against a real
// Azure Blob Storage account and emits its own telemetry about those
// operations over OTLP/HTTP (JSON) - spans, metrics and logs created
// directly, as there is no automatic instrumentation for the storage
// REST calls. Standard library only, like the rest of o11yctl.
package workload

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

const storageAPIVersion = "2025-01-05"

// blobClient talks to one storage account with Shared Key auth.
type blobClient struct {
	account string
	key     []byte
	base    string // https://<account>.blob.core.windows.net
	http    *http.Client
	now     func() time.Time
	backoff time.Duration // retry delay unit
}

func newBlobClient(account, key string) (*blobClient, error) {
	k, err := base64.StdEncoding.DecodeString(key)
	if err != nil {
		return nil, fmt.Errorf("STORAGE_ACCOUNT_KEY: %w", err)
	}
	return &blobClient{
		account: account,
		key:     k,
		base:    "https://" + account + ".blob.core.windows.net",
		http:    &http.Client{Timeout: 30 * time.Second},
		now:     time.Now,
		backoff: time.Second,
	}, nil
}

// storageError is a failed storage call (e.g. 404 ContainerNotFound).
type storageError struct {
	Status int
	Code   string
}

func (e *storageError) Error() string {
	return fmt.Sprintf("storage: HTTP %d %s", e.Status, e.Code)
}

// do sends one request, with up to three attempts on transport errors,
// 408, 429 and 5xx (like the Azure SDK's retry policy); any other error,
// e.g. the fault mode's 404, returns at once.
func (c *blobClient) do(ctx context.Context, method, path string, query url.Values, body []byte, headers map[string]string) ([]byte, error) {
	for attempt := 1; ; attempt++ {
		data, retry, err := c.once(ctx, method, path, query, body, headers)
		if err == nil || !retry || attempt == 3 {
			return data, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(attempt) * c.backoff):
		}
	}
}

func (c *blobClient) once(ctx context.Context, method, path string, query url.Values, body []byte, headers map[string]string) ([]byte, bool, error) {
	u := c.base + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, bytes.NewReader(body))
	if err != nil {
		return nil, false, err
	}
	req.ContentLength = int64(len(body))
	req.Header.Set("x-ms-date", c.now().UTC().Format(http.TimeFormat))
	req.Header.Set("x-ms-version", storageAPIVersion)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Authorization", "SharedKey "+c.account+":"+c.sign(req, path, query))
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, ctx.Err() == nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, true, err
	}
	if resp.StatusCode >= 300 {
		return nil, retryableStatus(resp.StatusCode), &storageError{Status: resp.StatusCode, Code: resp.Header.Get("x-ms-error-code")}
	}
	return data, false, nil
}

// sign computes the Shared Key signature of a request
// (learn.microsoft.com/rest/api/storageservices/authorize-with-shared-key).
func (c *blobClient) sign(req *http.Request, path string, query url.Values) string {
	length := ""
	if req.ContentLength > 0 {
		length = strconv.FormatInt(req.ContentLength, 10)
	}
	var ms []string
	for k := range req.Header {
		if lk := strings.ToLower(k); strings.HasPrefix(lk, "x-ms-") {
			ms = append(ms, lk)
		}
	}
	sort.Strings(ms)
	var b strings.Builder
	for _, s := range []string{req.Method, req.Header.Get("Content-Encoding"), req.Header.Get("Content-Language"), length,
		req.Header.Get("Content-MD5"), req.Header.Get("Content-Type"), "", req.Header.Get("If-Modified-Since"),
		req.Header.Get("If-Match"), req.Header.Get("If-None-Match"), req.Header.Get("If-Unmodified-Since"), req.Header.Get("Range")} {
		b.WriteString(s + "\n")
	}
	for _, k := range ms {
		b.WriteString(k + ":" + strings.TrimSpace(req.Header.Get(k)) + "\n")
	}
	b.WriteString("/" + c.account + path)
	keys := make([]string, 0, len(query))
	for k := range query {
		keys = append(keys, strings.ToLower(k))
	}
	sort.Strings(keys)
	for _, k := range keys {
		vals := append([]string{}, query[k]...)
		sort.Strings(vals)
		b.WriteString("\n" + k + ":" + strings.Join(vals, ","))
	}
	return signString(c.key, b.String())
}

func signString(key []byte, s string) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(s))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func blobPath(container, name string) string {
	return "/" + container + "/" + url.PathEscape(name)
}

func (c *blobClient) upload(ctx context.Context, container, name string, data []byte) error {
	_, err := c.do(ctx, http.MethodPut, blobPath(container, name), nil, data,
		map[string]string{"x-ms-blob-type": "BlockBlob", "Content-Type": "application/octet-stream"})
	return err
}

func (c *blobClient) download(ctx context.Context, container, name string) ([]byte, error) {
	return c.do(ctx, http.MethodGet, blobPath(container, name), nil, nil, nil)
}

// list counts the blobs of a container and their total size, page by
// page (the container only grows - no name list is kept).
func (c *blobClient) list(ctx context.Context, container string) (count, total int64, err error) {
	marker := ""
	for {
		q := url.Values{"restype": {"container"}, "comp": {"list"}}
		if marker != "" {
			q.Set("marker", marker)
		}
		data, err := c.do(ctx, http.MethodGet, "/"+container, q, nil, nil)
		if err != nil {
			return 0, 0, err
		}
		var res struct {
			Blobs []struct {
				Name string `xml:"Name"`
				Size int64  `xml:"Properties>Content-Length"`
			} `xml:"Blobs>Blob"`
			NextMarker string `xml:"NextMarker"`
		}
		if err := xml.Unmarshal(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")), &res); err != nil {
			return 0, 0, fmt.Errorf("list %s: %w", container, err)
		}
		for _, b := range res.Blobs {
			count++
			total += b.Size
		}
		if res.NextMarker == "" {
			return count, total, nil
		}
		marker = res.NextMarker
	}
}
