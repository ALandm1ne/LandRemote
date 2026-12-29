package viewerwire

import (
	"bytes"
	"testing"
)

func TestMobileLocalRecords(t *testing.T) {
	id := PresentationID{1, 2, 3, 4, 5, 6, 7, 8}
	v := Present3{PresentReceipt: PresentReceipt{Shown: true, Active: true, Tagged: true, Width: 800, Height: 600, Seq: 8, Epoch: 1, ConfigID: 2}, PresentationID: id}
	raw, err := EncodePresent3(v)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodePresentReceipt(raw); err == nil {
		t.Fatal("Present2 widened")
	}
	for _, bad := range []string{`"presentId":"01"`, `"presentId":1`, `"presentId":null`, `"presentId":"\u0031"`, `"presentId":"1","presentId":"2"`, `"unknown":"1"`} {
		if _, err := DecodePresent3(bytes.Replace(raw, []byte(`"presentId":"1"`), []byte(bad), 1)); err == nil {
			t.Fatal(bad)
		}
	}
	v.Seq++
	if _, err := EncodePresent3(v); err == nil {
		t.Fatal("seq")
	}
	if _, err := EncodeMappedPointer(MappedPointer{PresentationID: id, X: 2, Button: 1, Down: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := EncodeInputEvent2(InputEvent2{PresentationID: id, Kind: "key", Code: 4, Down: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := EncodeInputEvent2(InputEvent2{PresentationID: id, Kind: "relative"}); err == nil {
		t.Fatal("relative")
	}
	if ValidateClearInput(EncodeClearInput()) != nil || ValidateClearInput([]byte(`{"key":null}`)) == nil {
		t.Fatal("clear")
	}
}
