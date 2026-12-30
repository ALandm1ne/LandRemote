//go:build darwin || linux

// The macOS controller is outbound-only. Each helper invocation handles one
// operation. A pending pairing exists only in that process, never on disk.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"

	"landremote/internal/assist"
	"landremote/internal/peerstate"
	rv "landremote/internal/rendezvous"
)

type request struct {
	Op      string
	Mode    string
	Address string
	Code    string
	Label   string
	Pin     string
	Token   string
	ID      string
	SAS     string
}
type device struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Since int64  `json:"since"`
}
type reply struct {
	Network           string   `json:"network,omitempty"`
	Status            string   `json:"status"`
	Local             string   `json:"local,omitempty"`
	LocalID           string   `json:"localID,omitempty"`
	Peers             []device `json:"peers,omitempty"`
	Peer              *device  `json:"peer,omitempty"`
	SAS               string   `json:"sas,omitempty"`
	Message           string   `json:"message,omitempty"`
	BuiltinSignal     bool     `json:"builtinSignal,omitempty"`
	BuiltinSignalHost string   `json:"builtinSignalHost,omitempty"`
	BuiltinAssist     bool     `json:"builtinAssist"`
}

func display(p rv.PeerRecord) device {
	name := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, p.Label)
	name = strings.TrimSpace(name)
	if name == "" {
		name = "Windows"
	}
	return device{p.DeviceID, name, p.PairedAt}
}

func pair(ctx context.Context, id *rv.Identity, q request) (rv.PairResult, error) {
	var none rv.PairResult
	code, err := rv.NormalizePairCode(q.Code)
	if err != nil {
		return none, errors.New("请输入 Windows 生成的 16 位配对码，分隔符可省略。")
	}
	label := strings.TrimSpace(q.Label)
	if label == "" {
		label = "Mac"
	}
	if len([]rune(label)) > 64 || strings.IndexFunc(label, unicode.IsControl) >= 0 {
		return none, errors.New("本机名称最多 64 个字符，不能包含控制字符。")
	}
	links, err := inventory(ctx)
	if err != nil && !testing.Testing() {
		return none, connectionError(err, q.Mode)
	}
	policy := macPolicy{links: links}
	switch q.Mode {
	case "direct":
		addr := strings.TrimSpace(q.Address)
		if !strings.Contains(addr, ":") {
			found, err := discover(ctx, links, addr, code)
			if err != nil {
				return none, err
			}
			addr = found.String()
			policy.discovered = found.Addr()
		}
		if !rv.ValidDirectPairAddr(addr) {
			return none, errors.New("请输入 Windows 显示的直连地址，包含端口号。")
		}
		result, err := rv.RunDirectPairController(ctx, rv.DirectPairControllerConfig{DialPolicy: policy, Identity: id, Label: label, Addr: addr, Code: code})
		if err != nil {
			return none, connectionError(err, q.Mode)
		}
		return result, nil
	case "wss":
		cfg, err := pairingSignalConfig(q)
		if err != nil {
			return none, err
		}
		cfg.DialPolicy, cfg.Identity = policy, id
		result, err := rv.RunPairController(ctx, cfg, code, label)
		if err != nil {
			return none, connectionError(err, q.Mode)
		}
		return result, nil
	default:
		return none, errors.New("未知配对方式。")
	}
}

// Never silently replace the local identity when an existing store is present.
func identity(dir string) (*rv.Identity, error) {
	if _, err := os.Stat(filepath.Join(dir, "paired-peers.json")); !errors.Is(err, os.ErrNotExist) {
		return rv.LoadExistingIdentity(dir)
	}
	return rv.LoadOrCreateIdentity(dir)
}

func serve(ctx context.Context, dir string, in io.Reader, out io.Writer) {
	encoder := json.NewEncoder(out)
	fail := func(msg string) { _ = encoder.Encode(reply{Status: "error", Message: msg}) }
	scan := bufio.NewScanner(in)
	var q request
	if !scan.Scan() || json.Unmarshal(scan.Bytes(), &q) != nil {
		fail("请求格式无效。")
		return
	}
	unlock, err := peerstate.LockControllerDir(dir)
	if err != nil {
		fail("设备目录不可用或另一个配对窗口正在使用，请稍后重试。")
		return
	}
	unlock = sync.OnceFunc(unlock)
	defer unlock()
	store := rv.NewPeerStore(dir)
	if _, err := store.List(); err != nil {
		fail("设备记录损坏，已停止写入。")
		return
	}
	id, err := identity(dir)
	if err != nil {
		fail("无法读取本机身份，已保留原有数据。")
		return
	}
	switch q.Op {
	case "list":
	case "remove":
		if len(q.ID) != 64 {
			fail("请选择完整的设备记录。")
			return
		}
		if _, err := store.Remove(q.ID); err != nil {
			fail("未能移除此设备，请刷新后再试。")
			return
		}
	case "pair":
		deadline, cancel := context.WithTimeout(ctx, 2*time.Minute)
		result, err := pair(deadline, id, q)
		cancel()
		if err != nil {
			fail(err.Error())
			return
		}
		peer := result.Peer
		if peer.DeviceID == id.DeviceID || peer.Role != rv.RoleHost || peer.IsRevoked() {
			fail("无法信任此设备。")
			return
		}
		d := display(peer)
		if encoder.Encode(reply{Status: "verify", Peer: &d, SAS: result.SAS}) != nil {
			return
		}
		// An EOF, timeout or any other response discards this transaction.
		answers := make(chan request, 1)
		go func() {
			var a request
			if scan.Scan() && json.Unmarshal(scan.Bytes(), &a) == nil {
				answers <- a
			}
			close(answers)
		}()
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Minute):
			fail("核对超时，本机未保存。请在 Windows 端取消待审批请求或核对已有记录。")
			return
		case a := <-answers:
			if a.Op != "confirm" || a.SAS != result.SAS || a.ID != peer.DeviceID {
				fail("本机未保存。请在 Windows 端取消待审批请求或核对已有记录。")
				return
			}
		}
		current, err := rv.LoadExistingIdentity(dir)
		if err != nil || current.DeviceID != id.DeviceID || ctx.Err() != nil || peerstate.UpsertLocked(store, peer) != nil {
			fail("本机保存失败。请在 Windows 端核对设备状态。")
			return
		}
	default:
		fail("不支持此操作。")
		return
	}
	records, err := store.List()
	if err != nil {
		fail("无法读取设备记录。")
		return
	}
	unlock()
	r := reply{Network: networkSummary(ctx), Status: "ready", Local: rv.ShortID(id.DeviceID), LocalID: id.DeviceID}
	if cfg, ok := builtinSignalConfig(); ok {
		r.BuiltinSignal = true
		// A custom pairing path may not identify an assistance endpoint.
		_, _, err := assist.CanonicalOrigin(cfg.URL)
		r.BuiltinAssist = err == nil
		if u, err := url.Parse(cfg.URL); err == nil {
			r.BuiltinSignalHost = u.Host
		}
	}
	for _, p := range records {
		if p.Role == rv.RoleHost && !p.IsRevoked() {
			r.Peers = append(r.Peers, display(p))
		}
	}
	_ = encoder.Encode(r)
}

func main() {
	root, err := os.UserConfigDir()
	if err != nil {
		os.Exit(1)
	}
	serve(context.Background(), filepath.Join(root, "LandRemote", "Controller"), os.Stdin, os.Stdout)
}
