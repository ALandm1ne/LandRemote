//go:build !windows

package winupdate

func MaintenanceDirs(string) ([]string, error) {
	return nil, ErrUnsupported
}

func ResolveResult(ResultRecord, bool) (ResultRecord, error) {
	return ResultRecord{}, ErrUnsupported
}
