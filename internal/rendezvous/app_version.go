package rendezvous

import (
	"cmp"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
)

const MinCompatibleAppVersion = "0.2.0"

// AppVersion is advisory session metadata. Unknown versions never gate access.
type AppVersion string

func (v *AppVersion) UnmarshalJSON(data []byte) error {
	*v = ""
	if len(data) > 128 || len(data) < 2 || data[0] != '"' {
		return nil
	}
	var value string
	if json.Unmarshal(data, &value) == nil {
		if _, err := parseVersion(value); err == nil {
			*v = AppVersion(strings.TrimPrefix(value, "v"))
		}
	}
	return nil
}

func (v AppVersion) BelowMinCompatible(min string) bool {
	order, err := CompareAppVersion(string(v), min)
	return err == nil && order < 0
}

var versionPattern = regexp.MustCompile(`^v?(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-([0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$`)
var numericID = regexp.MustCompile(`^[0-9]+$`)

func parseVersion(s string) ([]string, error) {
	m := versionPattern.FindStringSubmatch(s)
	if m == nil {
		return nil, errors.New("版本号格式无效")
	}
	parts := m[1:4]
	if m[4] != "" {
		for _, id := range strings.Split(m[4], ".") {
			if numericID.MatchString(id) && len(id) > 1 && id[0] == '0' {
				return nil, errors.New("预发布版本号格式无效")
			}
			parts = append(parts, id)
		}
	}
	return parts, nil
}

// Compare numeric identifiers by length first, without integer overflow.
func CompareAppVersion(a, b string) (int, error) {
	x, err := parseVersion(a)
	if err != nil {
		return 0, err
	}
	y, err := parseVersion(b)
	if err != nil {
		return 0, err
	}
	for i := 0; i < min(len(x), len(y)); i++ {
		l, r := x[i], y[i]
		if l == r {
			continue
		}
		ln, rn := numericID.MatchString(l), numericID.MatchString(r)
		switch {
		case ln && !rn:
			return -1, nil
		case !ln && rn:
			return 1, nil
		case ln && len(l) != len(r):
			return cmp.Compare(len(l), len(r)), nil
		default:
			return strings.Compare(l, r), nil
		}
	}
	if len(x) == 3 || len(y) == 3 {
		return cmp.Compare(len(y), len(x)), nil
	}
	return cmp.Compare(len(x), len(y)), nil
}
