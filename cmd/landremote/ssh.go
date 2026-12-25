package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

type sshConfig struct {
	alias, keyAlias, fingerprint, workspace string
}

var sshToken = regexp.MustCompile("^[A-Za-z0-9_][A-Za-z0-9_.-]*$")
var sshSegment = regexp.MustCompile("^[A-Za-z0-9_.-]+$")

func loadSSHConfig() (sshConfig, error) {
	cfg := sshConfig{alias: os.Getenv("LANDREMOTE_SSH_ALIAS")}
	if !sshToken.MatchString(cfg.alias) {
		return sshConfig{}, errors.New("LANDREMOTE_SSH_ALIAS is required and must be a safe SSH host alias")
	}
	var ok bool
	if cfg.keyAlias, ok = os.LookupEnv("LANDREMOTE_SSH_KEY_ALIAS"); !ok {
		cfg.keyAlias = "landremote-controller-windows"
	}
	if !sshToken.MatchString(cfg.keyAlias) {
		return sshConfig{}, errors.New("LANDREMOTE_SSH_KEY_ALIAS must be a non-empty SSH host key alias")
	}
	encoded, ok := strings.CutPrefix(os.Getenv("LANDREMOTE_SSH_FINGERPRINT"), "SHA256:")
	encoded = strings.TrimSuffix(encoded, "=")
	digest, err := base64.RawStdEncoding.Strict().DecodeString(encoded)
	if !ok || err != nil || len(digest) != sha256.Size || base64.RawStdEncoding.EncodeToString(digest) != encoded {
		return sshConfig{}, errors.New("LANDREMOTE_SSH_FINGERPRINT is required (SHA256:<base64 of 32 bytes>)")
	}
	cfg.fingerprint = "SHA256:" + encoded
	if cfg.workspace, ok = os.LookupEnv("LANDREMOTE_SSH_WORKSPACE_REL"); !ok {
		cfg.workspace = "Documents\\LandRemote-workspace"
	}
	// Only literal Windows path components may enter PowerShell, SFTP and the remote command.
	for part := range strings.SplitSeq(cfg.workspace, "\\") {
		if !sshSegment.MatchString(part) || strings.HasSuffix(part, ".") || !filepath.IsLocal(part) {
			return sshConfig{}, errors.New("LANDREMOTE_SSH_WORKSPACE_REL must be a safe relative Windows path under USERPROFILE")
		}
	}
	return cfg, nil
}

const sshPort uint16 = 22
const sshDialTimeout = 8 * time.Second

type lanDialFunc func(context.Context, endpoint, netip.AddrPort) (net.Conn, error)

// A prepared SSH deployment for one attempt, not an address source or account identity.
type sshPeer struct {
	options []string
	program string
	ip      netip.Addr
	iface   string
	dialErr func() error
}

func (cfg sshConfig) pinEntry(records []byte) (string, error) {
	sc := bufio.NewScanner(bytes.NewReader(records))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 3 || f[1] != "ssh-ed25519" {
			continue
		}
		key, e := base64.StdEncoding.DecodeString(f[2])
		if e != nil {
			continue
		}
		h := sha256.Sum256(key)
		if "SHA256:"+base64.RawStdEncoding.EncodeToString(h[:]) == cfg.fingerprint {
			return cfg.keyAlias + " ssh-ed25519 " + f[2] + "\n", nil
		}
	}
	return "", errors.New("SSH identity: expected ED25519 fingerprint not found; stop and verify")
}
func (cfg sshConfig) makePin(ctx context.Context) (string, func(), error) {
	home, e := os.UserHomeDir()
	if e != nil {
		return "", nil, e
	}
	out, e := exec.CommandContext(ctx, "ssh-keygen.exe", "-F", cfg.keyAlias, "-f", filepath.Join(home, ".ssh", "known_hosts")).Output()
	if e != nil {
		return "", nil, errors.New("SSH identity: stable known_hosts entry missing")
	}
	line, e := cfg.pinEntry(out)
	if e != nil {
		return "", nil, e
	}
	f, e := os.CreateTemp("", "landremote-known-hosts-*")
	if e != nil {
		return "", nil, e
	}
	cleanup := func() { os.Remove(f.Name()) }
	_, e = f.WriteString(line)
	closeErr := f.Close()
	if e == nil {
		e = closeErr
	}
	if e != nil {
		cleanup()
		return "", nil, e
	}
	return f.Name(), cleanup, nil
}
func (cfg sshConfig) sshOptions(ip netip.Addr, pin string) []string {
	return cfg.sshTargetOptions(netip.AddrPortFrom(ip, 0), pin)
}
func (cfg sshConfig) sshTargetOptions(target netip.AddrPort, pin string) []string {
	opts := []string{"-o", "HostName=" + target.Addr().String()}
	if target.Port() != 0 {
		opts = append(opts, "-o", fmt.Sprintf("Port=%d", target.Port()))
	}
	return append(opts,
		"-o", "HostKeyAlias="+cfg.keyAlias,
		"-o", "HostKeyAlgorithms=ssh-ed25519", "-o", "StrictHostKeyChecking=yes",
		"-o", `UserKnownHostsFile="`+filepath.ToSlash(pin)+`"`, "-o", "GlobalKnownHostsFile=none",
		"-o", "KnownHostsCommand=none",
		"-o", "UpdateHostKeys=no", "-o", "VerifyHostKeyDNS=no", "-o", "BatchMode=yes",
		"-o", "PreferredAuthentications=publickey", "-o", "IdentitiesOnly=yes", "-o", "CheckHostIP=no",
		"-o", "ClearAllForwardings=yes", "-o", "ForwardAgent=no", "-o", "ControlMaster=no",
		"-o", "ControlPath=none", "-o", "ConnectTimeout=8", cfg.alias,
	)
}

type sshRelay struct {
	ln      net.Listener
	ctx     context.Context
	cancel  context.CancelFunc
	ep      endpoint
	dst     netip.AddrPort
	dial    lanDialFunc
	mu      sync.Mutex
	active  map[net.Conn]struct{}
	dialErr error
	wg      sync.WaitGroup
	once    sync.Once
}

func startSSHRelay(ep endpoint, dst netip.AddrPort, dial lanDialFunc) (*sshRelay, error) {
	if dial == nil {
		dial = dialLAN
	}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("SSH LAN relay listen: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &sshRelay{
		ln:     ln,
		ctx:    ctx,
		cancel: cancel,
		ep:     ep,
		dst:    dst,
		dial:   dial,
		active: make(map[net.Conn]struct{}),
	}
	r.wg.Add(1)
	go r.acceptLoop()
	return r, nil
}
func (r *sshRelay) addrPort() netip.AddrPort {
	ta := r.ln.Addr().(*net.TCPAddr)
	ip, _ := netip.AddrFromSlice(ta.IP.To4())
	return netip.AddrPortFrom(ip, uint16(ta.Port))
}
func (r *sshRelay) track(c net.Conn) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ctx.Err() != nil {
		return false
	}
	r.active[c] = struct{}{}
	return true
}
func (r *sshRelay) untrack(c net.Conn) {
	r.mu.Lock()
	delete(r.active, c)
	r.mu.Unlock()
}
func (r *sshRelay) setDialError(err error) {
	r.mu.Lock()
	r.dialErr = redactDialError(err)
	r.mu.Unlock()
}
func (r *sshRelay) lastDialError() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.dialErr
}
func redactDialError(err error) error {
	if err == nil {
		return nil
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Err != nil {
		return opErr.Err
	}
	return err
}
func (r *sshRelay) acceptLoop() {
	defer r.wg.Done()
	for {
		client, err := r.ln.Accept()
		if err != nil {
			return
		}
		if !r.track(client) {
			_ = client.Close()
			return
		}
		r.wg.Add(1)
		go r.serveConn(client)
	}
}
func (r *sshRelay) serveConn(client net.Conn) {
	defer r.wg.Done()
	defer func() {
		r.untrack(client)
		_ = client.Close()
	}()
	if tc, ok := client.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}
	r.setDialError(nil)
	dialCtx, cancel := context.WithTimeout(r.ctx, sshDialTimeout)
	remote, err := r.dial(dialCtx, r.ep, r.dst)
	cancel()
	if err != nil {
		r.setDialError(err)
		return
	}
	if !r.track(remote) {
		_ = remote.Close()
		return
	}
	defer func() {
		r.untrack(remote)
		_ = remote.Close()
	}()
	if tc, ok := remote.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}
	var half sync.WaitGroup
	half.Add(2)
	copyHalf := func(dst, src net.Conn) {
		defer half.Done()
		_, _ = io.Copy(dst, src)
		if cw, ok := dst.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		} else {
			_ = dst.Close()
		}
	}
	go copyHalf(remote, client)
	go copyHalf(client, remote)
	half.Wait()
}
func (r *sshRelay) close() {
	r.once.Do(func() {
		r.cancel()
		_ = r.ln.Close()
		r.mu.Lock()
		conns := make([]net.Conn, 0, len(r.active))
		for c := range r.active {
			conns = append(conns, c)
		}
		r.mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
		r.wg.Wait()
	})
}
func (p sshPeer) wrapSSH(prefix string, err error) error {
	if p.dialErr != nil {
		if dErr := p.dialErr(); dErr != nil {
			if p.iface != "" {
				return fmt.Errorf("%s: %w (LAN TCP dial via %s: %v)", prefix, err, p.iface, dErr)
			}
			return fmt.Errorf("%s: %w (LAN TCP dial: %v)", prefix, err, dErr)
		}
	}
	return fmt.Errorf("%s: %w", prefix, err)
}
func (p sshPeer) command(ctx context.Context, remote string) *exec.Cmd {
	a := append(append([]string{"-T"}, p.options...), remote)
	cmd := exec.CommandContext(ctx, "ssh.exe", a...)
	cmd.WaitDelay = 2 * time.Second
	return cmd
}
func (p sshPeer) ps(ctx context.Context, script string, input io.Reader) (string, error) {
	c := p.command(ctx, "powershell.exe "+strings.Join(psArgs(script), " "))
	c.Stdin = input
	c.Stderr = os.Stderr
	b, e := c.Output()
	return strings.TrimSpace(string(b)), e
}

func (cfg sshConfig) matchesWorkspace(path string) bool {
	return regexp.MustCompile(`(?i)^C:\\Users\\[A-Za-z0-9_.-]+\\` + regexp.QuoteMeta(cfg.workspace) + "$").MatchString(path)
}

func (cfg sshConfig) sshPreparation(ep endpoint, start func(context.Context, *sshPeer) error) prepareController {
	return func(ctx context.Context, ip netip.Addr) (preparedAttempt, error) {
		pin, releasePin, err := cfg.makePin(ctx)
		if err != nil {
			return preparedAttempt{}, err
		}
		relay, err := startSSHRelay(ep, netip.AddrPortFrom(ip, sshPort), dialLAN)
		if err != nil {
			releasePin()
			return preparedAttempt{}, err
		}
		release := func() {
			relay.close()
			releasePin()
		}
		peer, err := cfg.deployController(ctx, sshPeer{
			ip:      ip,
			iface:   ep.Interface,
			dialErr: relay.lastDialError,
			options: cfg.sshTargetOptions(relay.addrPort(), pin),
		})
		if err != nil {
			release()
			return preparedAttempt{}, err
		}
		return preparedAttempt{
			start:   func(session context.Context) error { return start(session, peer) },
			release: release,
		}, nil
	}
}
func (cfg sshConfig) deployController(ctx context.Context, p sshPeer) (*sshPeer, error) {
	// Inspect the existing directory and every ancestor before deploying any files.
	guard := `$w=Join-Path $env:USERPROFILE '` + cfg.workspace + `'; $dir=Get-Item -LiteralPath $w -Force; if (!$dir.PSIsContainer){throw 'workspace is not a directory'}; for ($d=$dir; $null -ne $d; $d=$d.Parent){if ($d.Attributes -band [IO.FileAttributes]::ReparsePoint){throw 'reparse point in workspace path'}}; `
	w, e := p.ps(ctx, guard+`$dir.FullName`, nil)
	if e != nil {
		return nil, p.wrapSSH("SSH/workspace verification (no deployment)", e)
	}
	if !cfg.matchesWorkspace(w) {
		return nil, errors.New("SSH: unexpected workspace; stop")
	}
	path, e := os.Executable()
	if e != nil {
		return nil, e
	}
	f, e := os.Open(path)
	if e != nil {
		return nil, e
	}
	defer f.Close()
	h := sha256.New()
	if _, e = io.Copy(h, f); e != nil {
		return nil, e
	}
	digest := hex.EncodeToString(h.Sum(nil))
	name := "landremote-" + digest + ".exe"
	p.program = w + `\` + name
	target := guard + `$p=Join-Path $w '` + name + `'; `
	verify := `if ((Get-Item -Force -LiteralPath $p).Attributes -band [IO.FileAttributes]::ReparsePoint){throw 'unsafe target'}; if ((Get-FileHash -LiteralPath $p -Algorithm SHA256).Hash -ne '` + digest + `'){throw 'binary hash mismatch'}; `
	status, e := p.ps(ctx, target+`if (Test-Path -LiteralPath $p){`+verify+`'ready'}else{'missing'}`, nil)
	if e != nil {
		return nil, p.wrapSSH("deployment inspection", e)
	}
	if status == "ready" {
		return &p, nil
	}
	if status != "missing" {
		return nil, errors.New("deployment: unexpected remote status")
	}
	// Use OpenSSH's binary transfer client for deployment only. In particular,
	// Windows ssh.exe cannot reliably stream a regular file redirected to stdin.
	var nonce [16]byte
	if _, e = rand.Read(nonce[:]); e != nil {
		return nil, e
	}
	part := "landremote-" + hex.EncodeToString(nonce[:]) + ".part"
	stage := target + `$tmp=Join-Path $w '` + part + `'; `
	if _, e = p.ps(ctx, stage+`[IO.File]::Open($tmp,'CreateNew','Write','None').Dispose()`, nil); e != nil {
		return nil, p.wrapSSH("deployment staging", e)
	}
	moved := false
	defer func() {
		if !moved {
			cleanup, stop := context.WithTimeout(context.Background(), 8*time.Second)
			defer stop()
			if _, err := p.ps(cleanup, stage+`if ([IO.File]::Exists($tmp)){[IO.File]::Delete($tmp)}`, nil); err != nil {
				fmt.Fprintln(os.Stderr, "Deployment cleanup incomplete; inspect workspace .part file:", part)
			}
		}
	}()
	args := []string{"-q", "-b", "-"}
	args = append(args, p.options...)
	copyCmd := exec.CommandContext(ctx, "sftp.exe", args...)
	copyCmd.Stderr = os.Stderr
	copyCmd.WaitDelay = 2 * time.Second
	copyCmd.Stdin = strings.NewReader(fmt.Sprintf("put \"%s\" \"%s/%s\"\n", filepath.ToSlash(path), filepath.ToSlash(w), part))
	if e = copyCmd.Run(); e != nil {
		return nil, p.wrapSSH("deployment SFTP", e)
	}
	status, e = p.ps(ctx, stage+`if ((Get-Item -LiteralPath $tmp).Attributes -band [IO.FileAttributes]::ReparsePoint){throw 'unsafe staging file'}; if ((Get-FileHash -LiteralPath $tmp -Algorithm SHA256).Hash -ne '`+digest+`'){throw 'upload hash mismatch'}; [IO.File]::Move($tmp,$p); 'ready'`, nil)
	if e != nil || status != "ready" {
		return nil, fmt.Errorf("deployment: verified upload did not finish (status %v)", e)
	}
	moved = true
	return &p, nil
}
func (p sshPeer) startCommand(ctx context.Context, host netip.Addr, command string) (*signalingSession, error) {
	c := p.command(ctx, p.program+" "+command+" --local-ip "+p.ip.String()+" --peer-ip "+host.String())
	in, e := c.StdinPipe()
	if e != nil {
		return nil, e
	}
	out, e := c.StdoutPipe()
	if e != nil {
		in.Close()
		return nil, e
	}
	c.Stderr = os.Stderr
	if e = c.Start(); e != nil {
		in.Close()
		out.Close()
		return nil, e
	}
	return &signalingSession{newWire(ctx, out, in), func() error { in.Close(); return c.Wait() }}, nil
}
