package download

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func LocalSourceFile(path string) (SourceFile, error) {
	sum, size, err := SHA256File(path)
	if err != nil {
		return SourceFile{}, err
	}
	return SourceFile{Name: filepath.Base(path), URL: "file://" + path, LocalPath: path, SHA256: sum, SizeBytes: size}, nil
}

func DownloadAll(ctx context.Context, cacheDir, group string, urls []string) ([]SourceFile, error) {
	var out []SourceFile
	if len(urls) == 0 {
		return out, nil
	}
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return nil, err
	}
	for _, raw := range urls {
		sf, err := Download(ctx, cacheDir, group, raw)
		if err != nil {
			return nil, err
		}
		out = append(out, sf)
	}
	return out, nil
}

// Download fetches raw into the cache. Network failures (EOF mid-transfer, TLS
// handshake timeouts, 5xx, 429) are retried with backoff: the RIR mirrors drop
// connections often enough that a single attempt turns a nightly build red.
func Download(ctx context.Context, cacheDir, group, raw string) (SourceFile, error) {
	if strings.HasPrefix(raw, "file://") {
		return LocalSourceFile(strings.TrimPrefix(raw, "file://"))
	}
	var lastErr error
	delays := []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second}
	for attempt := 0; attempt <= len(delays); attempt++ {
		sf, err := downloadOnce(ctx, cacheDir, group, raw)
		if err == nil {
			return sf, nil
		}
		lastErr = err
		if !retryable(err) || attempt == len(delays) {
			return SourceFile{}, err
		}
		fmt.Fprintf(os.Stderr, "asnforge: %s: попытка %d из %d не удалась (%v), повтор через %s\n",
			raw, attempt+1, len(delays)+1, err, delays[attempt])
		select {
		case <-ctx.Done():
			return SourceFile{}, ctx.Err()
		case <-time.After(delays[attempt]):
		}
	}
	return SourceFile{}, lastErr
}

// retryable separates transient failures from permanent ones: a 4xx other than 429
// means the URL is wrong, and retrying it only delays the truth.
func retryable(err error) bool {
	var status *statusError
	if errors.As(err, &status) {
		return status.code == http.StatusTooManyRequests || status.code >= 500
	}
	return true
}

type statusError struct {
	url    string
	code   int
	status string
}

func (e *statusError) Error() string {
	return fmt.Sprintf("download %s: HTTP %s", e.url, e.status)
}

func downloadOnce(ctx context.Context, cacheDir, group, raw string) (SourceFile, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return SourceFile{}, err
	}
	name := filepath.Base(u.Path)
	if name == "." || name == "/" || name == "" {
		name = group + ".dat"
	}
	name = urlCacheName(raw, name)
	dir := filepath.Join(cacheDir, group)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return SourceFile{}, err
	}
	local := filepath.Join(dir, name)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return SourceFile{}, err
	}
	req.Header.Set("User-Agent", "ASNForge/0.1 (https://github.com/ipanalytics/ASNforge)")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return SourceFile{}, err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return SourceFile{}, &statusError{url: raw, code: res.StatusCode, status: res.Status}
	}
	tmp := local + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return SourceFile{}, err
	}
	_, copyErr := io.Copy(f, res.Body)
	closeErr := f.Close()
	if copyErr != nil {
		return SourceFile{}, copyErr
	}
	if closeErr != nil {
		return SourceFile{}, closeErr
	}
	if err := os.Rename(tmp, local); err != nil {
		return SourceFile{}, err
	}
	sum, size, err := SHA256File(local)
	if err != nil {
		return SourceFile{}, err
	}
	return SourceFile{Name: name, URL: raw, LocalPath: local, SHA256: sum, SizeBytes: size, DownloadedAt: time.Now().UTC().Format(time.RFC3339)}, nil
}

func urlCacheName(raw, base string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])[:12] + "-" + base
}
