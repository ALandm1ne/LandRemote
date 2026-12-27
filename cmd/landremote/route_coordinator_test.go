package main

import (
	"context"
	"errors"
	"io"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"landremote/internal/rendezvous"
)

func coordinatorConfig(peer string) rendezvous.ProfileConfigV2 {
	_, physical := egressFixture()
	mesh := physical
	mesh.Class = rendezvous.EgressMesh
	profile := func(id, mode string, policy rendezvous.EgressPolicyV2) rendezvous.SignalProfileV2 {
		return rendezvous.SignalProfileV2{ID: id, Name: id, Mode: mode, SignalEgress: policy, MediaEgress: policy}
	}
	lan := profile("lan", rendezvous.ModeDirectEndpoint, physical)
	lan.Endpoints = []rendezvous.EndpointV2{{ID: "onlink", Host: "192.0.2.12", Port: 443, Transport: rendezvous.TransportTCP},
		{ID: "tunnel", Host: "192.0.2.13", Port: 443, Transport: rendezvous.TransportTCPTLS}}
	virtual := profile("mesh", rendezvous.ModeVirtualMesh, mesh)
	virtual.Endpoints = []rendezvous.EndpointV2{{ID: "virtual", Host: "192.0.2.14", Port: 443, Transport: rendezvous.TransportTCP}}
	wss := profile("server", rendezvous.ModeSignalServer, physical)
	wss.URL, wss.TLSPolicy = "wss://192.0.2.15", rendezvous.TLSSystemCA
	return rendezvous.ProfileConfigV2{Version: 2, DefaultProfileID: lan.ID, Profiles: []rendezvous.SignalProfileV2{lan, virtual, wss},
		PeerPolicies: map[string]rendezvous.PeerPolicyV2{peer: {AllowFallback: true, Routes: []rendezvous.RouteSpecV2{
			{Kind: rendezvous.PathDirectLAN, ProfileID: lan.ID, EndpointIDs: []string{"onlink"}},
			{Kind: rendezvous.PathVirtualMesh, ProfileID: virtual.ID},
			{Kind: rendezvous.PathTunnelEndpoint, ProfileID: lan.ID, EndpointIDs: []string{"tunnel"}},
			{Kind: rendezvous.PathSignalServer, ProfileID: wss.ID},
		}}}}
}

func TestRouteCoordinatorWaveOnePlanAndDeadlines(t *testing.T) {
	id, _ := rendezvous.NewEphemeralIdentity()
	cfg := coordinatorConfig(id.DeviceID)
	planner, err := rendezvous.NewRoutePlanner(cfg)
	if err != nil {
		t.Fatal(err)
	}
	c := &RouteCoordinator{runtime: &signalRuntimeSnapshot{}, planner: planner, profiles: make(map[string]rendezvous.SignalProfileV2)}
	for _, p := range cfg.Profiles {
		c.profiles[p.ID] = p
	}
	plan, err := c.peerPlan(id.DeviceID)
	if err != nil || len(plan.Routes) != 4 || plan.TotalBudget != 6*time.Second || !plan.AllowFallback {
		t.Fatal("missing Wave 1 plan", err)
	}
	synctest.Test(t, func(t *testing.T) {
		var endpoints []string
		var budgets []int64
		err := prepareSerial(t.Context(), plan, func(ctx context.Context, r RoutePlan, ep rendezvous.EndpointV2) error {
			end, _ := ctx.Deadline()
			budgets = append(budgets, time.Until(end).Milliseconds())
			endpoints = append(endpoints, ep.ID)
			if r.Kind == rendezvous.PathSignalServer {
				return nil
			}
			<-ctx.Done()
			return &rendezvous.TransportError{Class: rendezvous.FailureNetwork, Err: ctx.Err()}
		})
		if err != nil || !slices.Equal(budgets, []int64{800, 1500, 2000, 1700}) || !slices.Equal(endpoints, []string{"onlink", "virtual", "tunnel", ""}) {
			t.Fatal(err, budgets, endpoints)
		}
	})
}

func TestRouteCoordinatorCommitAndFallback(t *testing.T) {
	r := RoutePlan{Kind: rendezvous.PathDirectLAN, DialBudget: time.Second, Endpoints: []rendezvous.EndpointV2{{Transport: rendezvous.TransportTCP}}}
	p := PeerPlan{TotalBudget: time.Second, Routes: []RoutePlan{r, r}}
	for _, tc := range []struct {
		class    rendezvous.FailureClass
		stage    rendezvous.CommitStage
		fallback bool
	}{
		{rendezvous.FailureNetwork, rendezvous.CommitNone, true},
		{rendezvous.FailureAvailability, rendezvous.CommitNone, true},
		{rendezvous.FailureCredential, rendezvous.CommitNone, false},
		{rendezvous.FailureSecurity, rendezvous.CommitTCPConnected, false},
		{rendezvous.FailureAuthorization, rendezvous.CommitNone, false},
		{rendezvous.FailureHandshakeAmbiguous, rendezvous.CommitDirectReqWriteStarted, false},
		{rendezvous.FailureCommitUnknown, rendezvous.CommitClientProofWriteStarted, false},
		{rendezvous.FailureNetwork, rendezvous.CommitDirectReqWriteStarted, false},
	} {
		for _, opt := range []bool{false, true} {
			p.AllowFallback = opt
			calls := 0
			observed := &rendezvous.TransportError{Class: tc.class, Stage: tc.stage, Err: io.EOF}
			err := prepareSerial(t.Context(), p, func(context.Context, RoutePlan, rendezvous.EndpointV2) error {
				calls++
				if calls == 1 {
					return observed
				}
				return nil
			})
			if opt && tc.fallback {
				if err != nil || calls != 2 {
					t.Fatal(tc, err, calls)
				}
			} else if err != observed || calls != 1 {
				t.Fatal("failed open", tc, err, calls)
			}
		}
	}
	p.AllowFallback = true
	p.Routes[0].Endpoints = []rendezvous.EndpointV2{{Transport: rendezvous.TransportTCPTLS}}
	calls := 0
	_ = prepareSerial(t.Context(), p, func(context.Context, RoutePlan, rendezvous.EndpointV2) error {
		calls++
		return &rendezvous.TransportError{Class: rendezvous.FailureNetwork, Err: io.EOF}
	})
	if calls != 1 {
		t.Fatal("automatic plaintext downgrade")
	}
	for _, d := range []time.Duration{249 * time.Millisecond, 10001 * time.Millisecond} {
		p.Routes[0].DialBudget = d
		if err := prepareSerial(t.Context(), p, nil); !errors.Is(err, errSignalConfig) {
			t.Fatal(err)
		}
	}
	for _, d := range []time.Duration{999 * time.Millisecond, 30001 * time.Millisecond} {
		p.TotalBudget = d
		if err := prepareSerial(t.Context(), p, nil); !errors.Is(err, errSignalConfig) {
			t.Fatal(err)
		}
	}
}

func TestRouteCoordinatorProtectedSnapshotAndBYE(t *testing.T) {
	dir := signalTestDir(t)
	host, _ := rendezvous.NewEphemeralIdentity()
	controller, _ := rendezvous.NewEphemeralIdentity()
	_, store := pairStores(t, host, controller)
	cfg := coordinatorConfig(host.DeviceID)
	// No network is needed to test a denied peer or to close a missing SID.
	cfg.PeerPolicies[host.DeviceID] = rendezvous.PeerPolicyV2{Routes: []rendezvous.RouteSpecV2{}}
	raw, err := rendezvous.EncodeLocalProfileV2(rendezvous.LocalProfileV2{ProfileConfigV2: cfg})
	if err != nil {
		t.Fatal(err)
	}
	signalTestWrite(t, dir, signalCurrent, raw)
	opts, err := (residentOptions{dir: dir}).resolveRuntime(controller)
	if err != nil || !opts.v2 {
		t.Fatal("V2 preflight", err)
	}
	client, err := opts.start(t.Context(), store, false)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	c := client.(*RouteCoordinator)
	if c.runtime.revision != signalDigest(raw) || len(c.pool.unique) != 0 {
		t.Fatal("wrong revision or dormant WSS opened")
	}
	env, err := rendezvous.SignEnvelope(controller, host.DeviceID, rendezvous.KindBye, "absent", 1, 0, rendezvous.ByePayload{}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err = c.SendRelay(host.DeviceID, env); !errors.Is(err, rendezvous.ErrSessionClosed) || len(c.bindings()) != 0 {
		t.Fatal("BYE created an attempt", err)
	}
	p, err := c.peerPlan(host.DeviceID)
	if err != nil || len(p.Routes) != 0 {
		t.Fatal("default revived a denied peer", err)
	}
	s, err := c.binding(directKey{host.DeviceID, "pair"}, mustAllowedPair(t, store, host.DeviceID), true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetRevoked(host.DeviceID, true, 0); err != nil {
		t.Fatal(err)
	}
	if !s.Terminated || len(c.bindings()) != 0 {
		t.Fatal("revoked pairing retained a live session")
	}
}

func mustAllowedPair(t *testing.T, store *localPeerStore, id string) PairGen {
	t.Helper()
	r, _, err := store.CheckAllowed(id)
	if err != nil {
		t.Fatal(err)
	}
	return generationOf(r)
}
