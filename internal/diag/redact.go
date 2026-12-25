package diag

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"regexp"
	"strings"
)

var (
	ipv4           = regexp.MustCompile(`[0-9]{1,3}(\.[0-9]{1,3}){3}`)
	ipCandidate    = regexp.MustCompile(`(?i)[0-9a-f:.]*:[0-9a-f:.]*:[0-9a-f:.]*(%[a-z0-9_.-]+)?`)
	urlCredentials = regexp.MustCompile(`(?i)([a-z][a-z0-9+.-]*://)[^/\s@]+@`)
	profile        = regexp.MustCompile(`(?i)([a-z]:[\\/]+users[\\/]+)[^\\/"\r\n]+`)
	authorization  = regexp.MustCompile(`(?im)(\bauthorization["']?\s*[:=]\s*)[^\r\n]+`)
	bearer         = regexp.MustCompile(`(?i)\bbearer[ \t]+["']?[^ \t\r\n"',;]+`)
	apiToken       = regexp.MustCompile(`(?i)(gh[pousr]_|github_pat_|sk-)[a-z0-9_-]+`)
	sensitiveKey   = regexp.MustCompile(`(?i)(token|secret|password|passwd|key|authorization|clipboard|cookie|credential)`)
	peerKey        = regexp.MustCompile(`(?i)(device|peer)(?:[_-]?id)?s?$`)
	assigned       = regexp.MustCompile(`(?i)(\b[\w.-]*(?:token|secret|password|passwd|key|cookie|credential|peer(?:[_-]?id)?|device(?:[_-]?id)?)["']?[ \t]*(?:[:=][ \t]*|[ \t]+))("(?:\\.|[^"\\])*"|'[^']*'|[^\s&,;}\]]+)`)
	clipboard      = regexp.MustCompile(`(?im)^.*clipboard.*$`)
	privateBlock   = regexp.MustCompile(`(?s)-----BEGIN [^-]*PRIVATE KEY-----.*?(?:-----END [^-]*PRIVATE KEY-----|\z)`)
	hexID          = regexp.MustCompile(`(?i)\b[0-9a-f]{64}\b`)
)

// RedactText is for unstructured text. Structured inputs are also filtered
// before serialization, so escaped strings and nested values cannot bypass it.
func RedactText(s string) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	s = strings.ReplaceAll(s, "\x00", "")
	s = privateBlock.ReplaceAllString(s, "[redacted-key]")
	s = clipboard.ReplaceAllString(s, "[redacted-clipboard]")
	s = urlCredentials.ReplaceAllString(s, "$1<redacted>@")
	s = authorization.ReplaceAllString(s, "$1<redacted>")
	s = bearer.ReplaceAllString(s, "Bearer <redacted>")
	s = assigned.ReplaceAllStringFunc(s, func(match string) string {
		prefix := assigned.FindStringSubmatch(match)[1]
		if sensitiveKey.MatchString(prefix) {
			return prefix + "<redacted>"
		}
		return prefix + "<redacted-peer>"
	})
	s = apiToken.ReplaceAllString(s, "<redacted>")
	s = hexID.ReplaceAllString(s, "<redacted-peer>")
	s = profile.ReplaceAllString(s, "$1<user>")
	s = ipCandidate.ReplaceAllStringFunc(s, func(match string) string {
		raw := strings.Trim(match, ".")
		// A field delimiter can be part of the candidate ("ip:2001:db8::1").
		for _, candidate := range []string{raw, strings.TrimPrefix(raw, ":"), strings.TrimSuffix(raw, ":")} {
			if a, err := netip.ParseAddr(candidate); err == nil && a.Is6() {
				return "<redacted-ipv6>"
			}
		}
		return match
	})
	return ipv4.ReplaceAllString(s, "<redacted-ip>")
}

// RedactTail seeks directly to the tail for files. For streams retain one
// extra byte to distinguish a split line from a complete first line.
func RedactTail(r io.Reader, maxBytes int64) ([]byte, bool, error) {
	if maxBytes <= 0 {
		return nil, false, errors.New("invalid tail size")
	}
	maxBytes = min(maxBytes, maxLog)
	var total int64
	if f, ok := r.(io.ReadSeeker); ok {
		size, err := f.Seek(0, io.SeekEnd)
		if err != nil {
			return nil, false, err
		}
		total = max(0, size-maxBytes-1)
		if _, err = f.Seek(total, io.SeekStart); err != nil {
			return nil, false, err
		}
		r = io.LimitReader(f, size-total)
	}
	buf := make([]byte, 32<<10)
	var data []byte
	for {
		n, err := r.Read(buf)
		total += int64(n)
		data = append(data, buf[:n]...)
		if int64(len(data)) > maxBytes+1 {
			data = data[int64(len(data))-maxBytes-1:]
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, false, err
		}
		if n == 0 {
			return nil, false, io.ErrNoProgress
		}
	}
	truncated := total > maxBytes
	if truncated {
		data = afterLine(data)
		// A PEM block may have begun before the selected tail.
		if i := bytes.Index(data, []byte("PRIVATE KEY-----")); i >= 0 && !bytes.Contains(data[:i], []byte("-----BEGIN ")) {
			data = afterLine(data[i:])
		}
	}
	out := []byte(RedactText(string(data)))
	if !truncated && int64(len(out)) <= maxBytes {
		return out, false, nil
	}
	marker := []byte(fmt.Sprintf("[truncated from %d bytes]\n", total))
	if maxBytes < 64 {
		marker = []byte("[truncated]\n")
	}
	if int64(len(marker)) > maxBytes {
		return marker[:maxBytes], true, nil
	}
	if available := int(maxBytes) - len(marker); len(out) > available {
		out = afterLine(out[len(out)-available-1:])
	}
	return append(marker, out...), true, nil
}

func afterLine(data []byte) []byte {
	if i := bytes.IndexByte(data, '\n'); i >= 0 {
		return data[i+1:]
	}
	return nil
}
