package diag

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/netip"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
)

type UploadConfig struct {
	URL, Token string
	Timeout    time.Duration
	Client     *http.Client
	AppVersion string
}
type UploadResult struct {
	StatusCode  int    `json:"statusCode"`
	Reference   string `json:"reference"`
	BodyPreview string `json:"bodyPreview"`
	BytesSent   int64  `json:"sizeBytes"`
	SHA256      string `json:"sha256"`
}

var (
	errURL = errors.New("expected an HTTPS diagnostic URL without credentials (HTTP only for localhost or 127.0.0.1)")
	label  = regexp.MustCompile(`^[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)
)

func ValidateUploadURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 4096 || u.User != nil || u.Opaque != "" || u.Hostname() == "" || strings.ContainsAny(raw, "\\# \t\r\n") || strings.HasSuffix(u.Host, ":") {
		return nil, errURL
	}
	host := strings.ToLower(u.Hostname())
	if u.Scheme != "https" && !(u.Scheme == "http" && (host == "127.0.0.1" || host == "localhost")) {
		return nil, errURL
	}
	if port := u.Port(); port != "" {
		n, e := strconv.ParseUint(port, 10, 16)
		if e != nil || n == 0 {
			return nil, errURL
		}
	}
	addr, e := netip.ParseAddr(host)
	if strings.HasPrefix(u.Host, "[") {
		if e != nil || !addr.Is6() || addr.Zone() != "" {
			return nil, errURL
		}
	} else if e != nil {
		if len(host) > 253 || strings.Trim(host, "0123456789.") == "" {
			return nil, errURL
		}
		for _, part := range strings.Split(host, ".") {
			if !label.MatchString(part) {
				return nil, errURL
			}
		}
	} else if !addr.Is4() {
		return nil, errURL
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return nil, errURL
	}
	for key := range query {
		if sensitiveKey.MatchString(key) {
			return nil, errURL
		}
	}
	if apiToken.MatchString(u.Path) || apiToken.MatchString(u.RawQuery) {
		return nil, errURL
	}
	return u, nil
}

func preview(s, token string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			if r == '\n' || r == '\r' || r == '\t' {
				return ' '
			}
			return -1
		}
		return r
	}, s)
	if token != "" {
		s = strings.ReplaceAll(s, token, "<redacted>")
	}
	s = RedactText(s)
	runes := []rune(strings.TrimSpace(s))
	return string(runes[:min(len(runes), 240)])
}

func UploadBundle(ctx context.Context, bundlePath string, cfg UploadConfig) (UploadResult, error) {
	var result UploadResult
	u, err := ValidateUploadURL(cfg.URL)
	if err != nil {
		return result, err
	}
	f, err := os.Open(bundlePath)
	if err != nil {
		return result, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return result, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxBundle {
		return result, errors.New("expected a regular diagnostic ZIP up to 5 MiB")
	}
	hash := sha256.New()
	if _, err = io.CopyN(hash, f, info.Size()); err != nil {
		return result, err
	}
	result.SHA256 = hex.EncodeToString(hash.Sum(nil))

	// Buffer only the multipart framing. The file stays on disk, and the
	// declared length bounds the upload even if the source grows.
	var frame bytes.Buffer
	mw := multipart.NewWriter(&frame)
	if err = mw.WriteField("version", cfg.AppVersion); err != nil {
		return result, err
	}
	disposition := mime.FormatMediaType("form-data", map[string]string{"name": "file", "filename": filepath.Base(bundlePath)})
	if _, err = mw.CreatePart(textproto.MIMEHeader{
		"Content-Disposition": {disposition}, "Content-Type": {"application/zip"},
	}); err != nil {
		return result, err
	}
	split := frame.Len()
	if err = mw.Close(); err != nil {
		return result, err
	}
	body := io.MultiReader(bytes.NewReader(frame.Bytes()[:split]), io.NewSectionReader(f, 0, info.Size()), bytes.NewReader(frame.Bytes()[split:]))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), body)
	if err != nil {
		return result, errURL
	}
	req.ContentLength = info.Size() + int64(frame.Len())
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("X-LandRemote-Version", cfg.AppVersion)
	req.Header.Set("X-LandRemote-SHA256", result.SHA256)
	if cfg.Token != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.Token)
	}
	var client http.Client
	if cfg.Client != nil {
		client = *cfg.Client
	}
	timeout := cfg.Timeout
	if timeout <= 0 || timeout > 30*time.Second {
		timeout = 30 * time.Second
	}
	if client.Timeout <= 0 || client.Timeout > timeout {
		client.Timeout = timeout
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return result, context.DeadlineExceeded
		}
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		return result, errors.New("diagnostic upload failed, check the server address and TLS certificate")
	}
	defer resp.Body.Close()
	result.StatusCode = resp.StatusCode
	result.BytesSent = info.Size()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	if err != nil {
		return result, errors.New("could not read diagnostic upload receipt")
	}
	result.BodyPreview = preview(string(data), cfg.Token)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return result, fmt.Errorf("diagnostic upload returned HTTP %d", resp.StatusCode)
	}
	var receipt map[string]any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if dec.Decode(&receipt) == nil {
		for _, key := range []string{"id", "reference", "url"} {
			switch id := receipt[key].(type) {
			case string:
				result.Reference = preview(id, cfg.Token)
			case json.Number:
				result.Reference = preview(id.String(), cfg.Token)
			}
			if result.Reference != "" {
				break
			}
		}
	}
	return result, nil
}
