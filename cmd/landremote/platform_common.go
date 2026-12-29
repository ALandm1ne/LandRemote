//go:build !darwin

package main
import(
 "encoding/base64"
 "encoding/binary"
 "fmt"
 "net/netip"
 "strings"
 "testing"
 "unicode/utf16"
 "landremote/internal/rendezvous"
)
func encodedPS(script string) string {
	u := utf16.Encode([]rune(script))
	b := make([]byte, len(u)*2)
	for i, v := range u {
		binary.LittleEndian.PutUint16(b[i*2:], v)
	}
	return base64.StdEncoding.EncodeToString(b)
}
func psArgs(script string) []string {
	return []string{"-NoLogo", "-NoProfile", "-NonInteractive", "-EncodedCommand", encodedPS("$ErrorActionPreference='Stop'; $ProgressPreference='SilentlyContinue'; [Console]::OutputEncoding=[Text.UTF8Encoding]::new($false); " + script)}
}

func choose(rows []endpoint, want netip.Addr) (endpoint, error) {
	var ok []endpoint
	var names []string
	for _, r := range rows {
		if !r.IP.Is4() || !r.IP.IsPrivate() || r.Index <= 0 || r.PrefixLen < 0 || r.PrefixLen > 32 {
			continue
		}
		name := fmt.Sprintf("%s (%s)", r.Interface, r.IP)
		if r.HasGateway {
			name += " [gw]"
		}
		names = append(names, name)
		if !want.IsValid() || r.IP == want {
			ok = append(ok, r)
		}
	}
	if len(ok) == 1 {
		return ok[0], nil
	}
	if len(ok) > 1 && !want.IsValid() {
		var withGW []endpoint
		for _, r := range ok {
			if r.HasGateway {
				withGW = append(withGW, r)
			}
		}
		if len(withGW) == 1 {
			return withGW[0], nil
		}
	}
	return endpoint{}, fmt.Errorf("candidate: select one physical LAN IPv4 for this run; available: %s", strings.Join(names, ", "))
}

func testLoopback(ip netip.Addr) bool {
	return testing.Testing() && ip.IsLoopback() && ip.Zone() == ""
}

func adapterCandidates() ([]adapterCandidate, error) {
	inventory, err := networkInventory()
	if err != nil {
		return nil, err
	}
	var out []adapterCandidate
	for _, a := range inventory.Sources {
		if rendezvous.ValidExternalAddress(a.IP) {
			candidate := rendezvous.Candidate{IP: a.IP, Interface: a.Interface, Description: a.Description, Physical: a.Physical}
			out = append(out, adapterCandidate{candidate, int(a.IfIndex), a.PrefixLen})
		}
	}
	return out, nil
}
