package diag

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"landremote/internal/prefs"
)

const (
	maxLog    = 2 << 20
	maxBundle = 5 << 20
)

type Options struct {
	StateDir, DefaultDir, AppVersion, AppCommit, HostLogPath string
	ExtraLogs                                                []string
	ServiceInstalled, ServiceRunning                         bool
	SummaryExtra                                             map[string]any
	Now                                                      func() time.Time
}
type Artifact struct {
	Name          string `json:"name"`
	OriginalBytes int64  `json:"originalBytes"`
	Truncated     bool   `json:"truncated"`
}
type Result struct {
	Path      string     `json:"path"`
	SizeBytes int64      `json:"sizeBytes"`
	SHA256    string     `json:"sha256"`
	Artifacts []Artifact `json:"artifacts"`
	CreatedAt time.Time  `json:"createdAt"`
}

// Keep peer maps, transfer settings, audio endpoint IDs and unknown fields
// out of the archive, even when a newer client has written them.
func safePrefs(raw []byte) (any, error) {
	disk := struct {
		Global prefs.Prefs `json:"global"`
	}{Global: prefs.Defaults()}
	if err := json.Unmarshal(raw, &disk); err != nil {
		return nil, err
	}
	p := disk.Global
	p.Normalize()
	return map[string]any{"global": map[string]any{
		"media": p.Media, "viewport": p.Viewport, "display": p.Display,
		"audio": map[string]any{"volume": p.Audio.Volume, "muted": p.Audio.Muted, "jitterMode": p.Audio.JitterMode, "opusBitrateKbps": p.Audio.OpusBitrateKbps},
	}}, nil
}

func cleanValue(value any) any {
	switch v := value.(type) {
	case string:
		return RedactText(v)
	case []any:
		for i, x := range v {
			v[i] = cleanValue(x)
		}
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, x := range v {
			name := RedactText(k)
			switch {
			case sensitiveKey.MatchString(k):
				out[name] = "<redacted>"
			case peerKey.MatchString(k):
				out[name] = "<redacted-peer>"
			default:
				out[name] = cleanValue(x)
			}
		}
		return out
	}
	return value
}

func redactedJSON(value any) ([]byte, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var tree any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err = dec.Decode(&tree); err != nil {
		return nil, err
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	// Keep even deeply nested inputs compact.
	err = enc.Encode(cleanValue(tree))
	return b.Bytes(), err
}

func allowedLog(path string) bool {
	name := strings.ToLower(filepath.Base(path))
	if filepath.Ext(name) != ".log" || strings.ContainsAny(name, ":\\/\x00") {
		return false
	}
	for _, blocked := range []string{"identity", "signal-config", "signal-secrets", "update-config", "diag-config", "clipboard", "token", ".pem", ".key"} {
		if strings.Contains(name, blocked) {
			return false
		}
	}
	return true
}

func collect(path, name string) ([]byte, Artifact, error) {
	a := Artifact{Name: name}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, a, nil
	}
	if err != nil {
		return nil, a, err
	}
	if !info.Mode().IsRegular() {
		return nil, a, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, a, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, a, err
	}
	if !os.SameFile(info, st) || !st.Mode().IsRegular() || !singleLink(f) {
		return nil, a, nil
	}
	a.OriginalBytes = st.Size()
	if strings.EqualFold(filepath.Ext(name), ".log") {
		data, truncated, err := RedactTail(f, maxLog)
		a.Truncated = truncated
		return data, a, err
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxLog+1))
	if err != nil {
		return nil, a, err
	}
	if len(raw) > maxLog || !json.Valid(raw) {
		return nil, a, nil
	}
	var value any = json.RawMessage(raw)
	if name == "prefs.json" {
		value, err = safePrefs(raw)
		if err != nil {
			return nil, a, nil
		}
	}
	data, err := redactedJSON(value)
	return data, a, err
}

type limitedWriter struct {
	w         io.Writer
	remaining int64
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > l.remaining {
		return 0, errors.New("diagnostic ZIP exceeds 5 MiB")
	}
	n, err := l.w.Write(p)
	l.remaining -= int64(n)
	return n, err
}

func ExportBundle(opts Options, destPath string) (Result, error) {
	now := time.Now
	if opts.Now != nil {
		now = opts.Now
	}
	res := Result{CreatedAt: now()}
	if destPath == "" {
		dir := opts.DefaultDir
		if dir == "" {
			dir = os.TempDir()
		}
		destPath = filepath.Join(dir, "landremote-diag-"+res.CreatedAt.Format("20060102-150405")+".zip")
	}
	if !strings.EqualFold(filepath.Ext(destPath), ".zip") {
		return Result{}, errors.New("expected a .zip destination")
	}
	var err error
	res.Path, err = filepath.Abs(destPath)
	if err != nil {
		return Result{}, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(res.Path), ".landremote-diag-*")
	if err != nil {
		return Result{}, err
	}
	defer func() { tmp.Close(); os.Remove(tmp.Name()) }()
	hash := sha256.New()
	limit := limitedWriter{io.MultiWriter(tmp, hash), maxBundle}
	zw := zip.NewWriter(&limit)
	write := func(name string, data []byte) error {
		w, err := zw.Create(name)
		if err != nil {
			return err
		}
		_, err = w.Write(data)
		return err
	}
	seen := map[string]bool{}
	add := func(path, name string) error {
		if seen[strings.ToLower(name)] {
			return nil
		}
		data, a, err := collect(path, name)
		if err != nil || data == nil {
			return err
		}
		if err = write(name, data); err != nil {
			return err
		}
		seen[strings.ToLower(name)] = true
		res.Artifacts = append(res.Artifacts, a)
		return nil
	}
	host := opts.HostLogPath
	if host == "" && opts.StateDir != "" {
		host = filepath.Join(opts.StateDir, "host-service.log")
	}
	if allowedLog(host) {
		if err = add(host, "host-service.log"); err != nil {
			return Result{}, err
		}
	}
	if opts.StateDir != "" {
		for _, name := range []string{"prefs.json", "super-screen-journal.json"} {
			if err = add(filepath.Join(opts.StateDir, name), name); err != nil {
				return Result{}, err
			}
		}
	}
	for i, path := range opts.ExtraLogs {
		if !allowedLog(path) {
			continue
		}
		name := filepath.Base(path)
		if RedactText(name) != name || strings.ContainsAny(name, "\r\n") || seen[strings.ToLower(name)] {
			name = fmt.Sprintf("extra-%d.log", i+1)
		}
		if err = add(path, name); err != nil {
			return Result{}, err
		}
	}
	// The summary describes the collected inputs. Its own length is only
	// available after encoding and belongs in the returned manifest.
	summary, err := redactedJSON(map[string]any{
		"version": opts.AppVersion, "commit": opts.AppCommit, "goos": runtime.GOOS, "goarch": runtime.GOARCH,
		"createdAt": res.CreatedAt, "serviceInstalled": opts.ServiceInstalled, "serviceRunning": opts.ServiceRunning,
		"artifacts": res.Artifacts, "extra": opts.SummaryExtra,
	})
	if err != nil {
		return Result{}, err
	}
	if err = write("summary.json", summary); err != nil {
		return Result{}, err
	}
	res.Artifacts = append(res.Artifacts, Artifact{Name: "summary.json", OriginalBytes: int64(len(summary))})
	if err = zw.Close(); err != nil {
		return Result{}, err
	}
	if err = tmp.Close(); err != nil {
		return Result{}, err
	}
	res.SizeBytes = maxBundle - limit.remaining
	res.SHA256 = hex.EncodeToString(hash.Sum(nil))
	if err = os.Rename(tmp.Name(), res.Path); err != nil {
		return Result{}, err
	}
	return res, nil
}
