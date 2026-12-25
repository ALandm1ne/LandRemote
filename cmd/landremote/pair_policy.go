package main

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

const defaultPolicy = pairPolicy(".local/pairing-policy.json")

var errRevoked = errors.New("control revoked for paired controller; run 'landremote peer-policy --allow' on host to restore")
var errPolicy = errors.New("paired controller policy unavailable; control refused")

// The host-wide control policy is independent of the optional SSH transport.
const controllerPolicyKey = "paired-controller"

type pairPolicy string

func policyForStateDir(dir string) pairPolicy {
	if dir == "" {
		return defaultPolicy
	}
	return pairPolicy(filepath.Join(dir, "pairing-policy.json"))
}

// Require an explicit boolean in an existing store. Truncation, null, an
// unknown schema, or another device's record is NOT the missing-file default.
type policyRow struct {
	Revoked         *bool  `json:"revoked"`
	UnattendedLogin *bool  `json:"unattended_login,omitempty"`
	LastRevocation  string `json:"last_revocation,omitempty"`
}

func (r policyRow) revoked() bool { return r.Revoked != nil && *r.Revoked }

// Older rows and the missing-file default inherit full control. An explicit
// false retains the owner's Winlogon/SAS opt-out while control is enabled.
func (r policyRow) loginAllowed() bool {
	return !r.revoked() && (r.UnattendedLogin == nil || *r.UnattendedLogin)
}

func (p pairPolicy) read() (map[string]policyRow, error) {
	b, e := os.ReadFile(string(p))
	if errors.Is(e, os.ErrNotExist) {
		return make(map[string]policyRow), nil
	}
	if e != nil {
		return nil, errPolicy
	}
	var rows map[string]policyRow
	if json.Unmarshal(b, &rows) != nil || rows[controllerPolicyKey].Revoked == nil {
		return nil, errPolicy
	}
	return rows, nil
}

// One reader per paired grant, serialized by pairedHostInput.mu. Only the
// verified row is reused. Writers always read a private, fresh map.
func (p pairPolicy) accessReader() func() (policyRow, error) {
	path, pathErr := canonicalStorePath(string(p))
	var version accessFileVersion
	var row policyRow
	return func() (policyRow, error) {
		if pathErr != nil {
			return policyRow{}, errPolicy
		}
		if version.current(path) {
			return row, nil
		}
		version = accessFileVersion{}
		release, err := lockStore(path)
		if err != nil {
			return policyRow{}, errPolicy
		}
		defer release()
		before, statErr := accessVersion(path)
		rows, err := pairPolicy(path).read()
		if err != nil {
			return policyRow{}, err
		}
		// A never-configured policy inherits the legacy default. Removing
		// an observed policy must not grant that default to a live session.
		if errors.Is(statErr, os.ErrNotExist) && row.Revoked == nil && rows[controllerPolicyKey].Revoked == nil {
			return policyRow{}, nil
		}
		if statErr != nil || rows[controllerPolicyKey].Revoked == nil || !before.unchanged(path) {
			return policyRow{}, errPolicy
		}
		version, row = before, rows[controllerPolicyKey]
		return row, nil
	}
}

// snapshot lets an active grant detect a revoke and re-allow between observations.
// Stores created before revisions, and an absent policy, have an empty history.
func (p pairPolicy) snapshot() (string, error) {
	rows, e := p.read()
	if e != nil {
		return "", e
	}
	r := rows[controllerPolicyKey]
	if r.revoked() {
		return r.LastRevocation, errRevoked
	}
	return r.LastRevocation, nil
}

func (p pairPolicy) check() error {
	_, err := p.snapshot()
	return err
}

func (p pairPolicy) loginAllowed() bool {
	rows, err := p.read()
	return err == nil && rows[controllerPolicyKey].loginAllowed()
}

// Serialize independent read/modify/write operations in the GUI and CLI.
func policyWriter(path string) (func(), error) {
	pinned, err := canonicalStorePath(path)
	if err != nil {
		return nil, err
	}
	return lockStore(pinned)
}

func (p pairPolicy) set(revoked bool) error { return p.update(&revoked, nil) }

func (p pairPolicy) update(revoked, login *bool) error {
	release, e := policyWriter(string(p))
	if e != nil {
		return e
	}
	defer release()
	rows, e := p.read()
	if e != nil {
		return e
	}
	r := rows[controllerPolicyKey]
	old := r
	if revoked != nil {
		r.Revoked = revoked
		r.UnattendedLogin = nil
	} else if r.Revoked == nil {
		r.Revoked = new(bool)
	}
	if login != nil {
		r.UnattendedLogin = login
	}
	if r.revoked() != old.revoked() || r.loginAllowed() != old.loginAllowed() {
		r.LastRevocation = rand.Text()
	}
	rows[controllerPolicyKey] = r
	dir := filepath.Dir(string(p))
	if os.MkdirAll(dir, 0700) != nil {
		return errPolicy
	}
	f, e := os.CreateTemp(dir, ".pair-policy-*")
	if e != nil {
		return errPolicy
	}
	defer os.Remove(f.Name())
	e = json.NewEncoder(f).Encode(rows)
	if e == nil {
		e = f.Sync()
	}
	if closeErr := f.Close(); e != nil || closeErr != nil {
		return errPolicy
	}
	accessWrites.Add(1)
	if publishPolicy(f.Name(), string(p)) != nil {
		return errPolicy
	}
	return nil
}
func peerPolicyCommand(p pairPolicy, args []string, out io.Writer) error {
	f := flag.NewFlagSet("peer-policy", flag.ContinueOnError)
	dir := f.String("state-dir", ".local", "local state directory")
	revoke := f.Bool("revoke", false, "revoke control")
	allow := f.Bool("allow", false, "allow control")
	allowLogin := f.Bool("allow-login", false, "allow Winlogon control and SAS when remote control is enabled")
	revokeLogin := f.Bool("revoke-login", false, "disable Winlogon control and SAS")
	status := f.Bool("status", false, "show policy (default)")
	if err := f.Parse(args); err != nil {
		return err
	}
	changeOrdinary, changeLogin := *allow || *revoke, *allowLogin || *revokeLogin
	if f.NArg() != 0 || *allow && *revoke || *allowLogin && *revokeLogin || *status && (changeOrdinary || changeLogin) {
		return errors.New("usage: landremote peer-policy [--status | [--allow | --revoke] [--allow-login | --revoke-login]]")
	}
	if p == "" {
		p = policyForStateDir(*dir)
	}
	if changeOrdinary || changeLogin {
		var ordinary, login *bool
		if changeOrdinary {
			ordinary = revoke
		}
		if changeLogin {
			login = allowLogin
		}
		if err := p.update(ordinary, login); err != nil {
			return err
		}
	}
	rows, err := p.read()
	if err != nil {
		return err
	}
	row := rows[controllerPolicyKey]
	state, login := "allowed", "revoked"
	if row.revoked() {
		state = "revoked"
	}
	if row.loginAllowed() {
		login = "allowed"
	}
	_, err = fmt.Fprintf(out, "paired controller policy: %s\nunattended login policy: %s\n", state, login)
	return err
}
