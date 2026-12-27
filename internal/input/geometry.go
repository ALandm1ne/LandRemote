package input

// MapPixelIndex maps pixel centers between inclusive endpoints, rounding ties up.
func MapPixelIndex(value, src, dst int32) (int32, bool) {
	if src <= 0 || dst <= 0 || value < 0 || value >= src {
		return 0, false
	}
	if src == 1 || dst == 1 {
		return 0, true
	}
	a, b := int64(src-1), int64(dst-1)
	return int32((int64(value)*b + a/2) / a), true
}
