package viewerwire

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"

	"landremote/internal/media"
)

// DecodeStrictJSON accepts a single bounded object. The v2 decoder checks
// UTF-8, surrogate pairs and duplicate member names (including escapes) at
// every depth, matches names case-sensitively and decodes integers directly.
func DecodeStrictJSON(raw []byte, dst any) error {
	if len(raw) > MaxJSON || jsontext.Value(raw).Kind() != '{' {
		return errors.New("viewerwire: expected a bounded JSON object")
	}
	return json.Unmarshal(raw, dst, json.RejectUnknownMembers(true))
}

// The three v2 records are flat, closed schemas with no optional fields.
// A typed decode alone would accept missing or null fields as zero values.
func decodeRecord(raw []byte, dst any, count int) error {
	if err := DecodeStrictJSON(raw, dst); err != nil {
		return err
	}
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(raw, &fields); err != nil || len(fields) != count {
		return errors.New("viewerwire: incomplete record")
	}
	for name, v := range fields {
		if v.Kind() == 'n' {
			return errors.New("viewerwire: null field")
		}
		switch name {
		case "epoch", "seq", "receivedNs", "captureNs":
			// The typed ,string decode already checked decimal syntax
			// and range. Require canonical spelling on the wire as well.
			if bytes.IndexByte(v, '\\') >= 0 || string(v) == `"-0"` {
				return errors.New("viewerwire: noncanonical decimal")
			}
		}
	}
	return nil
}

// VideoConfig retains the twenty fields of the v2 configuration record.
// The decoder may discover both rectangles from the first keyframe.
type VideoConfig struct {
	ConfigID  uint32 `json:"configId"`
	Epoch     uint64 `json:"epoch,string"`
	Codec     string `json:"codec"`
	Profile   string `json:"profile"`
	Level     int    `json:"level"`
	Tier      string `json:"tier"`
	Framing   string `json:"framing"`
	CodedW    uint32 `json:"codedW"`
	CodedH    uint32 `json:"codedH"`
	VisibleX  uint32 `json:"visibleX"`
	VisibleY  uint32 `json:"visibleY"`
	VisibleW  uint32 `json:"visibleW"`
	VisibleH  uint32 `json:"visibleH"`
	Chroma    string `json:"chroma"`
	BitDepth  int    `json:"bitDepth"`
	Primaries string `json:"primaries"`
	Transfer  string `json:"transfer"`
	Matrix    string `json:"matrix"`
	Range     string `json:"range"`
	MaxAU     uint32 `json:"maxAU"`
}

func DecodeVideoConfig(raw []byte) (VideoConfig, error) {
	var c VideoConfig
	if err := decodeRecord(raw, &c, 20); err != nil {
		return VideoConfig{}, err
	}
	if c.ConfigID == 0 || c.Epoch == 0 || c.MaxAU == 0 || c.MaxAU > media.MaxAU ||
		c.Codec == "" || c.Profile == "" || c.Framing == "" || c.Level < 0 || c.Level > 62 ||
		c.BitDepth != 8 && c.BitDepth != 10 {
		return VideoConfig{}, errors.New("viewerwire: invalid video config")
	}
	if c.CodedW|c.CodedH|c.VisibleX|c.VisibleY|c.VisibleW|c.VisibleH != 0 {
		if c.VisibleW == 0 || c.VisibleH == 0 || c.VisibleW > c.CodedW || c.VisibleH > c.CodedH ||
			c.VisibleX > c.CodedW-c.VisibleW || c.VisibleY > c.CodedH-c.VisibleH {
			return VideoConfig{}, errors.New("viewerwire: invalid visible rectangle")
		}
	}
	return c, nil
}

type ConfigAck struct {
	ConfigID uint32 `json:"configId"`
	Epoch    uint64 `json:"epoch,string"`
	OK       bool   `json:"ok"`
	Reason   string `json:"reason"`
}

func DecodeConfigAck(raw []byte) (ConfigAck, error) {
	var ack ConfigAck
	if err := decodeRecord(raw, &ack, 4); err != nil {
		return ConfigAck{}, err
	}
	if ack.ConfigID == 0 || ack.Epoch == 0 || len(ack.Reason) > 128 {
		return ConfigAck{}, errors.New("viewerwire: invalid config acknowledgement")
	}
	return ack, nil
}
