package manageipc

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strconv"
	"time"

	"landremote/internal/rendezvous"
)

type CallerClass string

// Host audio commands never carry account, process, path or device selectors.
// The authenticated service derives the target from the active console.
type AudioChoice struct {
	Worker  string  `json:"worker"`
	Mode    string  `json:"mode"`
	Consent *uint32 `json:"consent"`
}

// Revision orders runtime revocations even if a disk commit is still pending.
type AudioSnapshot struct {
	Revision   uint64  `json:"revision,string"`
	Generation *uint64 `json:"generation,string"`
	Mode       string  `json:"mode"`
}

// Signaling uses the B2 operator query and approved admin upload channels.
const (
	SignalGet           = "signal.get"
	SignalExport        = "signal.export"
	SignalProbe         = "signal.probe"
	SignalSet           = "signal.set"
	SignalCredentialSet = "signal.credential.set"
)

const (
	CallerC0     CallerClass = "C0"
	CallerO      CallerClass = "O"
	CallerAdmin  CallerClass = "Admin"
	CallerWorker CallerClass = "Worker"
	CallerViewer CallerClass = "Viewer"
	CallerMaint  CallerClass = "Maint"
)

type State uint8

const (
	Ready State = 1 << iota
	Draining
	Recovering
	allStates = Ready | Draining | Recovering
)

type Scope string

const (
	Machine          Scope = "machine"
	ExactPeer        Scope = "peer"
	ExactSession     Scope = "session"
	ExactOperation   Scope = "operation"
	ExactRoute       Scope = "route"
	ExactWorker      Scope = "worker"
	ExactTransaction Scope = "transaction"
	ExactApproval    Scope = "approval"
)

type Mutation string

const (
	Query         Mutation = "query"
	Intent        Mutation = "intent"
	Restrict      Mutation = "restrict"
	ApprovedWrite Mutation = "approved-write"
	Maintenance   Mutation = "maintenance"
	Report        Mutation = "report"
)

// Rule describes a single direction on one channel. For server pushes Caller
// denotes the authenticated peer, not an identity asserted by the sender.
type Rule struct {
	Operation    string
	Channel      Channel
	Direction    Direction
	Caller       CallerClass
	Scope        Scope
	States       State
	Mutation     Mutation
	WorkerBound  bool
	OwnerOnly    bool
	Approval     bool
	Revision     bool
	Idempotent   bool
	Expands      bool
	Deadline     time.Duration
	Evidence     string
	RequestLimit int
	ReplyLimit   int
	decode       func(jsontext.Value) (any, error)
}

func (r Rule) validateMutation(q Request) error {
	if r.Idempotent && !ValidID(q.OperationID) || !r.Idempotent && q.OperationID != "" {
		return ErrInvalidFrame
	}
	// A restriction may report a stale baseline. Its effect is always
	// recomputed against the latest state and can only narrow access.
	if r.Revision && q.IfRevision == nil || !r.Revision && r.Mutation != Restrict && q.IfRevision != nil {
		return ErrInvalidFrame
	}
	return nil
}

type ruleKey struct {
	channel   Channel
	direction Direction
	operation string
}

// There is no wildcard, cross-channel fallback, or implicit admin role.
var rules = registry()

type route struct {
	channel   Channel
	direction Direction
}

type limits struct{ min, max int }

// The pre-allocation ceilings are derived from the same registry used for
// authorization, including asymmetric server-push operations.
var requestBounds = func() map[route]limits {
	out := make(map[route]limits)
	for _, r := range rules {
		key := route{r.Channel, r.Direction}
		b, ok := out[key]
		if !ok || r.RequestLimit < b.min {
			b.min = r.RequestLimit
		}
		b.max = max(b.max, r.RequestLimit)
		out[key] = b
	}
	return out
}()

func Lookup(ch Channel, dir Direction, op string) (Rule, bool) {
	r, ok := rules[ruleKey{ch, dir, op}]
	return r, ok
}

func registry() map[ruleKey]Rule {
	m := make(map[ruleKey]Rule)
	add := func(c Channel, d Direction, actor CallerClass, states State, scope Scope, action Mutation,
		body func(jsontext.Value) (any, error), names ...string) {
		for _, op := range names {
			key := ruleKey{c, d, op}
			if _, exists := m[key]; exists {
				panic("duplicate IPC operation")
			}
			r := Rule{Channel: c, Direction: d, Caller: actor, States: states, Scope: scope, Mutation: action, Operation: op, decode: body,
				Deadline: 5 * time.Second, RequestLimit: RequestLimit, ReplyLimit: ReplyLimit}
			switch action {
			case Query:
				r.Evidence = "projection"
				r.ReplyLimit = StatusLimit
			case Intent:
				r.Evidence = "operation-status"
				r.Idempotent = true
			case ApprovedWrite:
				r.Approval, r.Revision, r.Idempotent, r.Expands = true, true, true, true
				r.Deadline = 120 * time.Second
				r.Evidence = "commit-receipt"
			case Restrict:
				r.Idempotent = true
				r.Evidence = "deny-barrier"
			case Maintenance:
				r.Idempotent = true
				r.Evidence = "transaction-journal"
			case Report:
				r.Evidence = "bound-ack"
			}
			r.OwnerOnly = c == Control && (scope == ExactOperation || op == "viewer.close")
			r.WorkerBound = c == Worker || c == View || scope == ExactSession
			switch {
			case c == Emergency:
				r.RequestLimit = EmergencyLimit
			case c == View:
				r.RequestLimit = ViewerLimit
			case c == Worker && op == "state.snapshot":
				r.RequestLimit = SnapshotLimit
			case c == Admin && (op == SignalSet || op == SignalCredentialSet):
				r.RequestLimit = ConfigLimit
			}
			if op == "approval.prepare" {
				r.Deadline = 120 * time.Second
			}
			if op == "worker.sas" {
				r.Deadline = time.Second
			}
			m[key] = r
		}
	}

	add(Control, ToServer, CallerC0, allStates, Machine, Query, decode[Empty], "service.status", "maintenance.status")
	add(Control, ToServer, CallerC0, allStates, Machine, Query, decode[Empty], "audio.status")
	add(Admin, ToServer, CallerAdmin, Ready, ExactApproval, ApprovedWrite, decode[AudioChoice], "audio.apply")
	add(Emergency, ToServer, CallerC0, allStates, Machine, Restrict, decode[Empty], "audio.stop")
	add(Worker, ToClient, CallerWorker, allStates, ExactWorker, Report, decode[AudioSnapshot], "audio.snapshot")
	add(Control, ToServer, CallerC0, Ready, Machine, Query, decode[Empty], "identity.public", "policy.get", "sharing.get", "state.refresh")
	add(Control, ToServer, CallerC0, Ready|Draining, Machine, Query, decode[Page], "state.snapshot", "inbound.list")
	add(Control, ToServer, CallerO, Ready, Machine, Query, decode[Page], "peers.list")
	add(Control, ToServer, CallerO, Ready, Machine, Query, decode[Empty], SignalGet, SignalExport, SignalProbe)
	add(Control, ToServer, CallerO, Ready, Machine, Intent, decode[Empty], "pair.begin", "firewall.repair")
	add(Control, ToServer, CallerO, Ready, ExactPeer, Intent, decode[ViewerTarget], "viewer.open")
	add(Control, ToServer, CallerC0, allStates, ExactOperation, Query, decode[Reference], "pair.status", "operation.status")
	add(Control, ToServer, CallerC0, Ready|Draining, ExactOperation, Intent, decode[Reference], "pair.cancel", "pair.reset")
	add(Control, ToServer, CallerC0, Ready|Draining, ExactRoute, Intent, decode[Reference], "viewer.close")
	add(Control, ToServer, CallerC0, Ready, Machine, Intent, decode[ApprovalRequest], "approval.prepare")

	add(Emergency, ToServer, CallerC0, allStates, Machine, Restrict, decode[Empty], "policy.revoke", "policy.login.revoke")
	add(Emergency, ToServer, CallerC0, allStates, Machine, Restrict, decode[Restriction], "sharing.restrict")
	add(Emergency, ToServer, CallerC0, allStates, ExactSession, Restrict, decode[Reference], "inbound.disconnect")
	add(Emergency, ToServer, CallerO, allStates, Machine, Restrict, decode[Empty], "peers.revoke-all")
	add(Emergency, ToServer, CallerO, allStates, ExactPeer, Restrict, decode[PeerTarget], "peers.revoke")

	add(Admin, ToServer, CallerAdmin, allStates, ExactOperation, Query, decode[Reference], "operation.status")
	add(Admin, ToServer, CallerAdmin, Ready|Draining, ExactOperation, Intent, decode[Reference], "pair.cancel")
	add(Admin, ToServer, CallerAdmin, Ready, ExactApproval, Query, decode[Reference], "approval.inspect")
	add(Admin, ToServer, CallerAdmin, Ready, ExactApproval, ApprovedWrite, decode[Approval],
		"approval.commit", "policy.allow", "policy.login.allow", "policy.change", "operators.set", "sharing.expand")
	add(Admin, ToServer, CallerAdmin, Ready, ExactPeer, ApprovedWrite, decode[Approval], "peers.allow", "peers.remove", "pair.confirm")
	add(Admin, ToServer, CallerAdmin, allStates, ExactPeer, Restrict, decode[PeerTarget], "peers.revoke")
	add(Admin, ToServer, CallerAdmin, Ready, ExactApproval, ApprovedWrite, decode[Upload], SignalSet, SignalCredentialSet)

	add(Worker, ToServer, CallerWorker, Ready|Draining, ExactWorker, Report, decode[Lease], "worker.heartbeat")
	add(Worker, ToServer, CallerWorker, allStates, ExactWorker, Report, decode[Acknowledgment], "worker.ack")
	add(Worker, ToServer, CallerWorker, Ready, ExactSession, Intent, decode[Lease], "worker.sas")
	add(Worker, ToServer, CallerWorker, Ready, ExactRoute, Report, decode[Reference], "worker.hint")
	add(Worker, ToServer, CallerWorker, allStates, ExactSession, Restrict, decode[Lease], "worker.restrict")
	add(Worker, ToClient, CallerWorker, allStates, ExactWorker, Report, decode[Snapshot], "state.snapshot")
	add(Worker, ToClient, CallerWorker, allStates, ExactSession, Restrict, decode[Lease], "worker.restrict")

	// Use only existing rendezvous kinds. No raw envelope, signing request,
	// sender, recipient, session or arbitrary endpoint can be supplied here.
	add(View, ToServer, CallerViewer, Ready, ExactRoute, Report, decode[HelloIntent], rendezvous.KindHello)
	add(View, ToServer, CallerViewer, Ready, ExactRoute, Report, decode[SDPIntent], rendezvous.KindOffer)
	add(View, ToServer, CallerViewer, Ready, ExactRoute, Report, decode[PathIntent], rendezvous.KindVideoPath, rendezvous.KindInputPath)
	add(View, ToClient, CallerViewer, Ready, ExactRoute, Report, decode[ReadyIntent], rendezvous.KindReady)
	add(View, ToClient, CallerViewer, Ready, ExactRoute, Report, decode[SDPIntent], rendezvous.KindAnswer)
	add(View, ToClient, CallerViewer, Ready, ExactRoute, Report, decode[StaleIntent], rendezvous.KindStale)
	for _, d := range []Direction{ToServer, ToClient} {
		add(View, d, CallerViewer, allStates, ExactRoute, Report, decode[ByeIntent], rendezvous.KindBye)
	}
	add(Maint, ToServer, CallerMaint, Ready|Recovering, ExactTransaction, Maintenance, decode[Reference], "maintenance.begin")
	add(Maint, ToServer, CallerMaint, Draining, ExactTransaction, Maintenance, decode[Reference], "maintenance.abort")
	return m
}

// Authorization is supplied by the authenticated endpoint after rechecking the
// current principal, guard, transaction and exact target. No fields are wire inputs.
type Authorization struct {
	Caller                                    CallerClass
	State                                     State
	Owner, Approved, TargetVerified, CanAbort bool
}

type Command struct {
	Request Request
	Rule    Rule
	Body    any
}

func (c Command) Authorize(a Authorization) error {
	r, ok := Lookup(c.Rule.Channel, c.Rule.Direction, c.Request.Operation)
	if !ok || (a.State != Ready && a.State != Draining && a.State != Recovering) || r.States&a.State == 0 ||
		(r.Caller != a.Caller && !(r.Caller == CallerC0 && a.Caller == CallerO)) ||
		(r.OwnerOnly && !a.Owner) || (r.Approval && !a.Approved) ||
		(r.Scope != Machine && !a.TargetVerified) || (r.Operation == "maintenance.abort" && !a.CanAbort) {
		return ErrAccessDenied
	}
	return nil
}

func decode[T any](raw jsontext.Value) (any, error) {
	var b T
	if raw.Kind() != '{' || json.Unmarshal(raw, &b, json.RejectUnknownMembers(true)) != nil || !validBody(b) {
		return nil, ErrInvalidFrame
	}
	return b, nil
}

func validBody(b any) bool {
	switch x := b.(type) {
	case AudioChoice:
		return ValidID(x.Worker) && x.Consent != nil && (x.Mode == "endpoint" && *x.Consent == 0 || x.Mode == "process" && *x.Consent == 1)
	case AudioSnapshot:
		// No released worker is authorized to start Process Loopback.
		return x.Revision != 0 && x.Generation != nil && (x.Mode == "off" || x.Mode == "endpoint" && *x.Generation != 0)
	case Empty:
		return true
	case Page:
		return x.Cursor == "" || ValidID(x.Cursor)
	case Reference:
		return ValidID(x.ID)
	case ViewerTarget:
		return validHex(x.Host, 32) && (x.Kind == "video" || x.Kind == "nonvideo") && validHex(x.CapabilityHash, 32)
	case Restriction:
		return x.Audio || x.Files || x.Clipboard || x.Input
	case PeerTarget:
		at, err := strconv.ParseInt(x.PairedAt, 10, 64)
		_, pkErr := (rendezvous.PeerRecord{DeviceID: x.DeviceID, PubKey: x.PublicKey}).PublicKey()
		return err == nil && at > 0 && strconv.FormatInt(at, 10) == x.PairedAt && pkErr == nil &&
			(x.Role == rendezvous.RoleHost || x.Role == rendezvous.RoleController) && x.RevokedEpoch != nil
	case ApprovalRequest:
		return x.Target != "" && len(x.Target) <= 256
	case Approval:
		return ValidID(x.ApprovalID) && validHex(x.Digest, 32)
	case Upload:
		return validBody(x.Approval) && ValidID(x.UploadID) && x.Index != nil && *x.Index < x.Total &&
			x.Total <= MaxUpload && len(x.Data) > 0 && len(x.Data) <= int(x.Total) && validHex(x.SHA256, 32)
	case Lease:
		return x.DenyRevision != nil && x.GrantRevision != nil
	case Acknowledgment:
		return validBody(x.Lease) && ValidID(x.SnapshotID) && x.Clean != nil
	case Snapshot:
		return validBody(x.Lease) && ValidID(x.SnapshotID) && x.Index != nil && *x.Index < x.Count && len(x.Data) > 0
	case HelloIntent:
		return ValidID(x.RouteID) && x.Hello.Video
	case SDPIntent:
		return ValidID(x.RouteID) && len(x.SDP) > 0 && len(x.SDP) <= 48<<10
	case ReadyIntent:
		return ValidID(x.RouteID) && (x.Ready.ControlMode == "" || x.Ready.ControlMode == "desktop" || x.Ready.ControlMode == "sim")
	case PathIntent:
		return ValidID(x.RouteID) && x.Path.Local != "" && x.Path.Remote != ""
	case ByeIntent:
		switch x.Reason {
		case rendezvous.ByeLocalClose, rendezvous.ByeReconnectTimeout, rendezvous.ByeRevoked, rendezvous.ByeFailedAuth, rendezvous.ByeModeMismatch:
			return ValidID(x.RouteID)
		}
	case StaleIntent:
		return ValidID(x.RouteID) && x.Epoch != 0
	}
	return false
}
