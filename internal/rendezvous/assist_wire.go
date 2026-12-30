package rendezvous

import (
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"strings"
)

// Routes, attempts and opaque stream chunks all use unpadded base64url.
// The directory never receives the ID or the verification code.
type assistMessage struct {
	V       int    `json:"v"`
	Type    string `json:"type"`
	Route   string `json:"route,omitzero"`
	TTL     int    `json:"ttl,omitzero"`
	Attempt string `json:"attempt,omitzero"`
	Data    string `json:"data,omitzero"`
	Code    string `json:"code,omitzero"`
}

var errAssistMessage = errors.New("assist: invalid directory message")

func marshalAssist(m assistMessage) ([]byte, error) {
	m.V = 1
	return json.Marshal(m)
}

// Decode only the members allowed by this message type. The exact member
// count also rejects extraneous zero or null values. JSON v2 rejects duplicate
// names, malformed Unicode, invalid UTF-8 and trailing JSON values.
func parseAssist(raw []byte) (assistMessage, error) {
	var fields map[string]jsontext.Value
	var m assistMessage
	if json.Unmarshal(raw, &fields) != nil ||
		json.Unmarshal(fields["v"], &m.V) != nil || m.V != 1 ||
		json.Unmarshal(fields["type"], &m.Type) != nil {
		return assistMessage{}, errAssistMessage
	}
	ttl := func() bool {
		return json.Unmarshal(fields["ttl"], &m.TTL) == nil && m.TTL >= 60 && m.TTL <= 86400
	}
	binary := func(name string, dst *string, low, high int) bool {
		if json.Unmarshal(fields[name], dst) != nil || len(*dst) < base64.RawURLEncoding.EncodedLen(low) ||
			len(*dst) > base64.RawURLEncoding.EncodedLen(high) || strings.ContainsAny(*dst, "\r\n") {
			return false
		}
		_, err := base64.RawURLEncoding.Strict().DecodeString(*dst)
		return err == nil
	}
	route := func() bool { return binary("route", &m.Route, 32, 32) }
	attempt := func() bool { return binary("attempt", &m.Attempt, 16, 16) }

	var ok bool
	switch m.Type {
	case "create", "refresh":
		ok = len(fields) == 4 && route() && ttl()
	case "created", "refreshed":
		ok = len(fields) == 3 && ttl()
	case "join":
		ok = len(fields) == 4 && route() && attempt()
	case "reserved", "consume", "consumed", "release", "released":
		ok = len(fields) == 3 && attempt()
	case "data":
		ok = len(fields) == 4 && attempt() && binary("data", &m.Data, 1, 32768)
	case "cancel", "close":
		ok = len(fields) == 2
	case "error":
		if len(fields) == 3 && json.Unmarshal(fields["code"], &m.Code) == nil {
			switch m.Code {
			case "assist_unavailable", "assist_rate_limited", "assist_unsupported", "assist_slot_locked":
				ok = true
			}
		}
	}
	if !ok {
		return assistMessage{}, errAssistMessage
	}
	return m, nil
}
