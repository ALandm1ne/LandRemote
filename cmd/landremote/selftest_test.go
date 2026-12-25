package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func TestPhysicalSelection(t *testing.T) {
	a := endpoint{Interface: "a", IP: netip.MustParseAddr("192.168.22.2"), Index: 2, PrefixLen: 24}
	b := endpoint{Interface: "b", IP: netip.MustParseAddr("172.20.99.2"), Index: 3, PrefixLen: 24}
	const ambiguous = "candidate: select one physical LAN IPv4 for this run; available: "
	if _, e := choose([]endpoint{a, b}, netip.Addr{}); e == nil || !strings.HasPrefix(e.Error(), ambiguous) {
		t.Fatalf("two isolated adapters: %v", e)
	}
	if got, e := choose([]endpoint{a, b}, b.IP); got != b || e != nil {
		t.Fatal(got, e)
	}
	if got, e := choose([]endpoint{a}, netip.Addr{}); got != a || e != nil {
		t.Fatalf("single isolated adapter: %v, %v", got, e)
	}
	b.HasGateway = true
	if got, e := choose([]endpoint{a, b}, netip.Addr{}); got != b || e != nil {
		t.Fatalf("only gateway: %v, %v", got, e)
	}
	if got, e := choose([]endpoint{a, b}, a.IP); got != a || e != nil {
		t.Fatalf("explicit isolated adapter: %v, %v", got, e)
	}
	a.HasGateway = true
	if _, e := choose([]endpoint{a, b}, netip.Addr{}); e == nil || !strings.HasPrefix(e.Error(), ambiguous) {
		t.Fatalf("two gateways: %v", e)
	}
	if _, e := parseLAN("127.0.0.1"); e == nil {
		t.Fatal("loopback in production")
	}
}

func TestEndpointDiagnostics(t *testing.T) {
	var out bytes.Buffer
	diag := endpointDiagnostics{out: &out, redact: true}
	a := endpoint{Interface: "LAN 192.0.2.9", IP: netip.MustParseAddr("10.10.1.2"), Index: 2, PrefixLen: 24}
	b := endpoint{Interface: "USB", IP: netip.MustParseAddr("10.10.2.2"), Index: 3, PrefixLen: 24}
	_, ambiguous := choose([]endpoint{a, b}, netip.Addr{})
	if ambiguous == nil {
		t.Fatal("expected an ambiguous sample")
	}
	start := time.Unix(100, 0)
	check := func(seconds int, ep endpoint, err error, want string) {
		t.Helper()
		out.Reset()
		diag.record(start.Add(time.Duration(seconds)*time.Second), ep, err)
		line := out.String()
		if strings.Contains(line, a.IP.String()) || strings.Contains(line, b.IP.String()) || strings.Contains(line, "192.0.2.9") {
			t.Fatal("diagnostics leaked an IPv4 address")
		}
		if want == "" && line != "" || want != "" && (!strings.Contains(line, want) || strings.Count(line, "\n") != 1) {
			t.Fatalf("at %ds got %q, want %q", seconds, line, want)
		}
	}
	check(0, endpoint{}, ambiguous, "lan endpoint unavailable")
	check(29, endpoint{}, ambiguous, "")
	check(30, endpoint{}, ambiguous, "USB (<redacted>)")
	a.HasGateway = true
	check(31, a, nil, "lan endpoint ready")
	check(32, a, nil, "")
	check(33, b, nil, `interface="USB"`)
	check(34, endpoint{}, ambiguous, "lan endpoint unavailable")
	check(35, endpoint{}, errors.New("adapter query failed"), "adapter query failed")
	check(36, a, nil, "gateway=true")
	check(67, a, nil, "")
}

func TestCandidatePolicy(t *testing.T) {
	ip := netip.MustParseAddr("192.168.22.2")
	s := "a=candidate:1 1 udp 123 " + ip.String() + " 44556 typ host"
	if e := checkCandidates(s, ip); e != nil {
		t.Fatal(e)
	}
	for _, v := range []string{"", strings.Replace(s, "udp", "tcp", 1), strings.Replace(s, "host", "relay", 1), strings.Replace(s, ip.String(), "192.168.22.3", 1), s + "\r\n" + strings.Replace(s, "host", "srflx", 1)} {
		if checkCandidates(v, ip) == nil {
			t.Fatal("accepted invalid candidate")
		}
	}
}

type logSignal struct {
	Signaling
	sent     []string
	dropPort int
}

func (s *logSignal) Send(m signal) error {
	s.sent = append(s.sent, m.Kind)
	if s.dropPort != 0 && m.SDP != "" {
		lines := strings.Split(m.SDP, "\r\n")
		for i, l := range lines {
			if strings.HasPrefix(l, "a=candidate:") {
				f := strings.Fields(l)
				f[5] = fmt.Sprint(s.dropPort)
				lines[i] = strings.Join(f, " ")
			}
		}
		m.SDP = strings.Join(lines, "\r\n")
	}
	return s.Signaling.Send(m)
}
func loopEndpoint(t *testing.T) endpoint {
	t.Helper()
	ifs, e := net.Interfaces()
	if e != nil {
		t.Fatal(e)
	}
	for _, n := range ifs {
		if n.Flags&net.FlagLoopback != 0 {
			return endpoint{Interface: n.Name, IP: netip.MustParseAddr("127.0.0.1"), Index: n.Index, PrefixLen: 8}
		}
	}
	t.Fatal("no loopback interface")
	return endpoint{}
}
func secondLoopEndpoint(base endpoint) endpoint {
	alt := endpoint{Interface: base.Interface, IP: netip.MustParseAddr("127.0.0.2"), Index: base.Index, PrefixLen: base.PrefixLen}
	if probe, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IP(alt.IP.AsSlice())}); err == nil {
		probe.Close()
		return alt
	}
	return endpoint{Interface: base.Interface, IP: base.IP, Index: base.Index + 1, PrefixLen: base.PrefixLen}
}

func TestTwoPeers(t *testing.T) {
	for _, blocked := range []bool{false, true} {
		t.Run(fmt.Sprint("blocked=", blocked), func(t *testing.T) {
			ep := loopEndpoint(t)
			limit := 8 * time.Second
			port := 0
			if blocked {
				sink, e := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
				if e != nil {
					t.Fatal(e)
				}
				defer sink.Close()
				port = sink.LocalAddr().(*net.UDPAddr).Port
				limit = 2 * time.Second
			}
			ctx, cancel := context.WithTimeout(context.Background(), limit)
			defer cancel()
			a, b := net.Pipe()
			defer a.Close()
			defer b.Close()
			h, c := &logSignal{newWire(ctx, a, a), nil, port}, &logSignal{newWire(ctx, b, b), nil, port}
			cerr := make(chan error, 1)
			go func() { _, e := runPeer(ctx, c, true, ep, ep.IP); cerr <- e }()
			r, e := runPeer(ctx, h, false, ep, ep.IP)
			ce := <-cerr
			if blocked {
				if e == nil || ce == nil || !strings.Contains(e.Error(), "direct connection") || !reflect.DeepEqual(h.sent, []string{"answer"}) || !reflect.DeepEqual(c.sent, []string{"connect", "offer"}) {
					t.Fatal(e, ce, h.sent, c.sent)
				}
				return
			}
			if e != nil || ce != nil || !matches(r.Host, r.Controller) {
				t.Fatal(e, ce, r)
			}
			if !reflect.DeepEqual(h.sent, []string{"answer", "close"}) || !reflect.DeepEqual(c.sent, []string{"connect", "offer", "closed"}) {
				t.Fatal("unexpected signaling", h.sent, c.sent)
			}
			if strings.Contains(r.redacted(), ep.IP.String()) {
				t.Fatal("redaction leaked address")
			}
		})
	}
}
func signer(t *testing.T) ssh.Signer {
	t.Helper()
	_, k, e := ed25519.GenerateKey(rand.Reader)
	if e != nil {
		t.Fatal(e)
	}
	s, e := ssh.NewSignerFromKey(k)
	if e != nil {
		t.Fatal(e)
	}
	return s
}

func testSSHConfig(t *testing.T) sshConfig {
	t.Helper()
	t.Setenv("LANDREMOTE_SSH_ALIAS", "landremote-test-controller")
	t.Setenv("LANDREMOTE_SSH_KEY_ALIAS", "landremote-test-key")
	t.Setenv("LANDREMOTE_SSH_FINGERPRINT", ssh.FingerprintSHA256(signer(t).PublicKey()))
	t.Setenv("LANDREMOTE_SSH_WORKSPACE_REL", "Documents\\test.workspace")
	cfg, err := loadSSHConfig()
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestSSHConfig(t *testing.T) {
	cfg := testSSHConfig(t)
	if !cfg.matchesWorkspace("C:\\Users\\fixture\\Documents\\test.workspace") ||
		cfg.matchesWorkspace("C:\\Users\\fixture\\Documents\\testXworkspace") ||
		cfg.matchesWorkspace("C:\\Users\\fixture\\Documents\\test.workspace\\extra") {
		t.Fatal("workspace must match the literal relative path")
	}
	for _, name := range []string{"LANDREMOTE_SSH_KEY_ALIAS", "LANDREMOTE_SSH_WORKSPACE_REL"} {
		if err := os.Unsetenv(name); err != nil {
			t.Fatal(err)
		}
	}
	key := signer(t).PublicKey()
	t.Setenv("LANDREMOTE_SSH_FINGERPRINT", ssh.FingerprintSHA256(key))
	cfg, err := loadSSHConfig()
	if err != nil || cfg.keyAlias != "landremote-controller-windows" || cfg.workspace != "Documents\\LandRemote-workspace" {
		t.Fatal("incorrect defaults", err)
	}
	line := cfg.keyAlias + " " + string(ssh.MarshalAuthorizedKey(key))
	if got, err := cfg.pinEntry([]byte(line)); err != nil || got != line {
		t.Fatal("valid Ed25519 pin rejected", err)
	}
}

func TestSSHConfigRejectsUnsafeValues(t *testing.T) {
	cfg := testSSHConfig(t)
	tokens := []string{"", "-option", "a b", "a\n", "a\tb", "a@b", "a,b", "*", "$(command)"}
	for name, invalid := range map[string][]string{
		"LANDREMOTE_SSH_ALIAS":         tokens,
		"LANDREMOTE_SSH_KEY_ALIAS":     tokens,
		"LANDREMOTE_SSH_FINGERPRINT":   {"", "SHA256:abc", "MD5:abcd", cfg.fingerprint + "\n", cfg.fingerprint + "==", "SHA256:" + strings.Repeat("!", 43)},
		"LANDREMOTE_SSH_WORKSPACE_REL": {"", ".", "..", "a\\..\\b", ".\\b", "\\root", "C:\\dir", "a/b", "a\\\\b", "a\\", "a'b", "a\"b", "a;b", "a$b", "a\n", "a.", "NUL"},
	} {
		t.Run(name, func(t *testing.T) {
			for _, v := range invalid {
				t.Setenv(name, v)
				if _, err := loadSSHConfig(); err == nil || !strings.Contains(err.Error(), name) {
					t.Errorf("accepted %q or missing diagnostic: %v", v, err)
				}
			}
		})
	}
}

func TestLegacySSHCommandsRequireConfiguration(t *testing.T) {
	testSSHConfig(t)
	for _, name := range []string{"LANDREMOTE_SSH_FINGERPRINT", "LANDREMOTE_SSH_ALIAS"} {
		if err := os.Unsetenv(name); err != nil {
			t.Fatal(err)
		}
		for _, command := range []string{"selftest", "stream", "view"} {
			if err := cliWithPolicy(t.Context(), []string{command}, tempPolicy(t)); err == nil || !strings.Contains(err.Error(), name) {
				t.Errorf("%s without %s: %v", command, name, err)
			}
		}
	}
}

func TestSSHOptionsExcludeAdditionalHostKeySource(t *testing.T) {
	settings := testSSHConfig(t)
	// -G resolves configuration only: it neither connects nor executes the helper.
	dir := t.TempDir()
	config := filepath.Join(dir, "config")
	if err := os.WriteFile(config, []byte("Host "+settings.alias+"\n  User fixture-user\n  KnownHostsCommand unused-test-key-source\n"), 0600); err != nil {
		t.Fatal(err)
	}
	effective := func(options ...string) string {
		t.Helper()
		args := append([]string{"-G", "-F", config}, options...)
		b, err := exec.Command("ssh.exe", args...).Output()
		if err != nil {
			t.Fatal(err)
		}
		return "\n" + strings.ReplaceAll(string(b), "\r\n", "\n") + "\n"
	}
	if !strings.Contains(effective(settings.alias), "\nknownhostscommand unused-test-key-source\n") {
		t.Fatal("fixture key source not loaded")
	}
	opts := settings.sshOptions(netip.MustParseAddr("127.0.0.1"), filepath.Join(dir, "pin"))
	got := effective(opts...)
	for _, line := range strings.Split(got, "\n") {
		if strings.HasPrefix(line, "knownhostscommand ") && line != "knownhostscommand none" {
			t.Fatalf("additional key source: %s", line)
		}
	}
	if !strings.Contains(got, "\nuser fixture-user\n") || !strings.Contains(got, "\nhostname 127.0.0.1\n") {
		t.Fatal("lost alias settings or per-connection address override")
	}
}
func TestWrongHostKeyStopsBeforeDeployment(t *testing.T) {
	settings := testSSHConfig(t)
	// Real OpenSSH client against a disposable loopback SSH server. Do not open
	// the real user config, laptop, key, or known_hosts in this test.
	ctx, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	ln, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	defer ln.Close()
	cfg := &ssh.ServerConfig{NoClientAuth: true}
	cfg.AddHostKey(signer(t))
	server := make(chan error, 2)
	go func() {
		// First check the client diagnostic, then exercise the real deployment preflight.
		for range 2 {
			conn, e := ln.Accept()
			if e == nil {
				_, _, _, e = ssh.NewServerConn(conn, cfg)
				conn.Close()
			}
			server <- e
		}
	}()
	pin := filepath.Join(t.TempDir(), "known_hosts")
	line := append([]byte(settings.keyAlias+" "), ssh.MarshalAuthorizedKey(signer(t).PublicKey())...)
	if e = os.WriteFile(pin, line, 0600); e != nil {
		t.Fatal(e)
	}
	if _, e = settings.pinEntry(line); e == nil {
		t.Fatal("accepted unverified pin")
	}
	args := []string{"-F", "none", "-p", fmt.Sprint(ln.Addr().(*net.TCPAddr).Port)}
	args = append(args, settings.sshOptions(netip.MustParseAddr("127.0.0.1"), pin)...)
	peer := sshPeer{options: args}
	out, e := peer.command(ctx, "echo MUST_NOT_RUN").CombinedOutput()
	if e == nil || !bytes.Contains(out, []byte("Host key verification failed")) {
		t.Fatalf("expected host verification rejection: %v %s", e, out)
	}
	if ready, err := settings.deployController(ctx, peer); ready != nil || err == nil || !strings.Contains(err.Error(), "workspace verification (no deployment)") {
		t.Fatalf("unexpected deployment result on wrong host key: ready=%v err=%v", ready != nil, err)
	}
	for range 2 {
		select {
		case e = <-server:
			if e == nil {
				t.Fatal("reached authenticated session")
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	after, e := os.ReadFile(pin)
	if e != nil || !bytes.Equal(line, after) {
		t.Fatal("known_hosts changed")
	}
}

func TestSSHTargetOptionsOverrideHostAndPort(t *testing.T) {
	settings := testSSHConfig(t)
	dir := t.TempDir()
	config := filepath.Join(dir, "config")
	if err := os.WriteFile(config, []byte("Host "+settings.alias+"\n  User fixture-user\n  HostName 198.51.100.1\n  Port 2222\n"), 0600); err != nil {
		t.Fatal(err)
	}
	opts := settings.sshTargetOptions(netip.MustParseAddrPort("127.0.0.1:41234"), filepath.Join(dir, "pin"))
	args := append([]string{"-G", "-F", config}, opts...)
	b, err := exec.Command("ssh.exe", args...).Output()
	if err != nil {
		t.Fatal(err)
	}
	got := "\n" + strings.ReplaceAll(string(b), "\r\n", "\n") + "\n"
	for _, want := range []string{
		"\nuser fixture-user\n",
		"\nhostname 127.0.0.1\n",
		"\nport 41234\n",
		"\nhostkeyalias " + settings.keyAlias + "\n",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in effective ssh config:\n%s", strings.TrimSpace(want), got)
		}
	}
	for _, line := range strings.Split(got, "\n") {
		if strings.HasPrefix(line, "knownhostscommand ") && line != "knownhostscommand none" {
			t.Fatalf("additional key source: %s", line)
		}
	}
}

func TestDialLANAndSSHRelay(t *testing.T) {
	ep := loopEndpoint(t)
	if _, err := dialLAN(context.Background(), endpoint{IP: ep.IP, Index: 0}, netip.MustParseAddrPort("127.0.0.1:22")); err == nil {
		t.Fatal("expected missing adapter index rejection")
	}
	if _, err := dialLAN(context.Background(), ep, netip.MustParseAddrPort("127.0.0.1:0")); err == nil {
		t.Fatal("expected port 0 rejection")
	}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()
	dst := netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(ln.Addr().(*net.TCPAddr).Port))
	var gotEp endpoint
	var gotDst netip.AddrPort
	failNext := true
	relay, err := startSSHRelay(ep, dst, func(ctx context.Context, dialEp endpoint, dialDst netip.AddrPort) (net.Conn, error) {
		gotEp = dialEp
		gotDst = dialDst
		if failNext {
			failNext = false
			return nil, &net.OpError{
				Op:   "dial",
				Net:  "tcp4",
				Addr: &net.TCPAddr{IP: net.ParseIP("192.0.2.10"), Port: 22},
				Err:  errors.New("fixture dial failure"),
			}
		}
		return dialLAN(ctx, dialEp, dialDst)
	})
	if err != nil {
		t.Fatal(err)
	}
	defer relay.close()

	// First connection hits the synthetic dial error: relay must record redacted cause.
	c1, err := net.DialTimeout("tcp4", relay.addrPort().String(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(c1)
	c1.Close()
	if got := relay.lastDialError(); got == nil || !strings.Contains(got.Error(), "fixture dial failure") || strings.Contains(got.Error(), "192.0.2.10") {
		t.Fatalf("unexpected redacted dial error: %v", got)
	}

	// Second connection dials through real dialLAN and echoes cleanly across half-close.
	c2, err := net.DialTimeout("tcp4", relay.addrPort().String(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	const payload = "landremote-ssh-relay-ok"
	if _, err := io.WriteString(c2, payload); err != nil {
		t.Fatal(err)
	}
	if err := c2.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	echo, err := io.ReadAll(c2)
	c2.Close()
	if err != nil || string(echo) != payload {
		t.Fatalf("relay echo=%q err=%v", echo, err)
	}
	if gotEp != ep || gotDst != dst {
		t.Fatalf("dialed ep=%+v dst=%v; want ep=%+v dst=%v", gotEp, gotDst, ep, dst)
	}
	if relay.lastDialError() != nil {
		t.Fatalf("expected dial error cleared after success, got %v", relay.lastDialError())
	}

	relay.close()
	if c3, err := net.DialTimeout("tcp4", relay.addrPort().String(), 300*time.Millisecond); err == nil {
		c3.Close()
		t.Fatal("relay listener remained open after close")
	}
}

func TestWrongHostKeyStopsBeforeDeploymentThroughRelay(t *testing.T) {
	settings := testSSHConfig(t)
	ctx, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	cfg := &ssh.ServerConfig{NoClientAuth: true}
	cfg.AddHostKey(signer(t))
	server := make(chan error, 3)
	go func() {
		for range 3 {
			conn, e := ln.Accept()
			if e == nil {
				_, _, _, e = ssh.NewServerConn(conn, cfg)
				conn.Close()
			}
			server <- e
		}
	}()
	dst := netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(ln.Addr().(*net.TCPAddr).Port))
	relay, err := startSSHRelay(loopEndpoint(t), dst, dialLAN)
	if err != nil {
		t.Fatal(err)
	}
	defer relay.close()

	pin := filepath.Join(t.TempDir(), "known_hosts")
	line := append([]byte(settings.keyAlias+" "), ssh.MarshalAuthorizedKey(signer(t).PublicKey())...)
	if err := os.WriteFile(pin, line, 0600); err != nil {
		t.Fatal(err)
	}
	args := append([]string{"-F", "none"}, settings.sshTargetOptions(relay.addrPort(), pin)...)
	peer := sshPeer{options: args, iface: "loopback", dialErr: relay.lastDialError}
	out, err := peer.command(ctx, "echo MUST_NOT_RUN").CombinedOutput()
	if err == nil || !bytes.Contains(out, []byte("Host key verification failed")) {
		t.Fatalf("expected host verification rejection through relay: %v %s", err, out)
	}
	if ready, err := settings.deployController(ctx, peer); ready != nil || err == nil || !strings.Contains(err.Error(), "workspace verification (no deployment)") {
		t.Fatalf("unexpected deployment result through relay: ready=%v err=%v", ready != nil, err)
	}
	sftpArgs := append([]string{"-b", "-"}, args...)
	sftpCmd := exec.CommandContext(ctx, "sftp.exe", sftpArgs...)
	sftpCmd.Stdin = strings.NewReader("pwd\n")
	sftpOut, err := sftpCmd.CombinedOutput()
	if err == nil || !bytes.Contains(sftpOut, []byte("Host key verification failed")) {
		t.Fatalf("expected sftp host verification rejection through relay: %v %s", err, sftpOut)
	}
	for range 3 {
		select {
		case e := <-server:
			if e == nil {
				t.Fatal("reached authenticated session through relay")
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}
