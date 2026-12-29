package viewerwire

// MappedPointer uses encoded-canvas pixels. Button zero denotes motion.
type MappedPointer struct {
	PresentationID
	X      int32  `json:"x"`
	Y      int32  `json:"y"`
	Button uint16 `json:"button"`
	Down   bool   `json:"down"`
}

func DecodeMappedPointer(raw []byte) (MappedPointer, error) {
	var p MappedPointer
	if !mobileRecord(raw, &p, 12, 512) || !p.PresentationID.Valid() || p.X < 0 || p.Y < 0 || p.X >= 16384 || p.Y >= 16384 || p.Button > 5 || p.Button == 0 && p.Down {
		return MappedPointer{}, errMobileRecord
	}
	return p, nil
}
func EncodeMappedPointer(p MappedPointer) ([]byte, error) {
	return encodeMobile(p, DecodeMappedPointer)
}

// Non-pointer local events use a closed key/wheel union. Codes are HID usages.
type InputEvent2 struct {
	PresentationID
	Kind string `json:"kind"`
	Code uint16 `json:"code"`
	Down bool   `json:"down"`
	X    int32  `json:"x"`
	Y    int32  `json:"y"`
}

func DecodeInputEvent2(raw []byte) (InputEvent2, error) {
	var e InputEvent2
	if !mobileRecord(raw, &e, 13, 1024) || !e.PresentationID.Valid() {
		return InputEvent2{}, errMobileRecord
	}
	if e.Kind == "key" && e.Code > 0 && e.Code <= 255 && e.X == 0 && e.Y == 0 ||
		e.Kind == "wheel" && e.Code == 0 && !e.Down && (e.X != 0 || e.Y != 0) {
		return e, nil
	}
	return InputEvent2{}, errMobileRecord
}
func EncodeInputEvent2(e InputEvent2) ([]byte, error) { return encodeMobile(e, DecodeInputEvent2) }
func ValidateClearInput(raw []byte) error             { return decodeRecord(raw, &struct{}{}, 0) }
func EncodeClearInput() []byte                        { return []byte("{}") }
