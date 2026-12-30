package assist

import (
	"strings"
	"unicode/utf8"
)

const (
	invitePrefix = "【LandRemote】"
	inviteHeader = invitePrefix + "完整复制本消息，打开 LandRemote「远程协助」即可对我发起远程协助"
	idLabel      = "设备ID"
	codeLabel    = "设备验证码"
)

func FormatInvite(id, code string) (string, error) {
	grouped := FormatID(id)
	if grouped == "" {
		return "", errID
	}
	code, err := NormalizeCode(code)
	if err != nil {
		return "", err
	}
	return inviteHeader + "\n" + idLabel + "：" + grouped + "\n" + codeLabel + "：" + code, nil
}

func safeInvite(text string) bool {
	if len(text) > 8192 || !utf8.ValidString(text) || utf8.RuneCountInString(text) > 4096 {
		return false
	}
	for _, r := range text {
		switch {
		case r == 0, r == '\ufeff', r == '\u2060',
			r >= '\u200b' && r <= '\u200f',
			r >= '\u202a' && r <= '\u202e',
			r >= '\u2066' && r <= '\u2069':
			return false
		}
	}
	// Count labels anywhere, including in a header or a pasted footer.
	return strings.Count(text, invitePrefix) == 1 &&
		strings.Count(text, idLabel) == 1 && strings.Count(text, codeLabel) == 1
}

func inviteValue(line, label string) (string, bool) {
	rest, ok := strings.CutPrefix(line, label)
	if !ok {
		return "", false
	}
	if value, ok := strings.CutPrefix(rest, "："); ok {
		return value, true
	}
	return strings.CutPrefix(rest, ":")
}

// ParseInvite accepts the two fields in either order and up to three trailing
// lines. Failure never returns partial credentials.
func ParseInvite(text string) (id, code string, ok bool) {
	if !safeInvite(text) {
		return "", "", false
	}
	text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	n := 0
	for line := range strings.SplitSeq(text, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		line = strings.Trim(line, " ")
		n++
		switch {
		case n == 1:
			if !strings.HasPrefix(line, invitePrefix) {
				return "", "", false
			}
		case n > 6:
			return "", "", false
		case n <= 3:
			var err error
			if value, found := inviteValue(line, idLabel); found {
				id, err = NormalizeID(value)
			} else if value, found := inviteValue(line, codeLabel); found {
				code, err = NormalizeCode(value)
			} else {
				return "", "", false
			}
			if err != nil {
				return "", "", false
			}
		}
	}
	if id == "" || code == "" {
		return "", "", false
	}
	return id, code, true
}
