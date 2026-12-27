package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
)

func TestUpdateApprovalChannelsHighWaterAndConflict(t *testing.T) {
	f := signedTestCache(t)
	ctx := t.Context()
	github := f.release(t, f.github, "v4.0.0", "github", true)
	gh := f.publish(t, github, "github")
	gh.Close()
	if _, err := f.cache.approvedID(ctx, f.mirror); !errors.Is(err, errNoApproval) {
		t.Fatal("GitHub authorized auto", err)
	}
	if cached, err := f.cache.verifyCachedRelease(ctx, f.mirror, github.ReleaseID); err == nil {
		cached.Close()
		t.Fatal("recovered GitHub discovery under mirror authority")
	}
	mirror := f.release(t, f.mirror, "v2.0.0", "mirror", false)
	if err := f.cache.approve(ctx, mirror); err != nil {
		t.Fatal("GitHub raised mirror water mark", err)
	}
	p, err := policyFor(updateConfig{Source: "mirror"})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := f.cache.approvedID(ctx, p); err != nil || got != mirror.ReleaseID {
		t.Fatal("explicit mirror and auto diverged", err)
	}
	rollback := f.release(t, f.mirror, "v1.5.0", "older", false)
	if _, err := f.cache.verifyCachedRelease(ctx, p, rollback.ReleaseID); !errors.Is(err, errUpdateRollback) {
		t.Fatal("superseded approval mistaken for a missing local installer", err)
	}
	if err := f.cache.approve(ctx, rollback); !errors.Is(err, errUpdateRollback) {
		t.Fatal(err)
	}
	conflict := f.release(t, f.mirror, mirror.Tag, "changed", true)
	if err := f.cache.approve(ctx, conflict); !errors.Is(err, errUpdateConflict) {
		t.Fatal(err)
	}
	if id, err := f.cache.approvedID(ctx, f.mirror); err != nil || id != mirror.ReleaseID {
		t.Fatal("changed approval on conflict", err)
	}
	if id, err := f.cache.approvedID(ctx, f.github); err != nil || id != github.ReleaseID {
		t.Fatal("mirror changed GitHub approval", err)
	}
	forged := *mirror
	forged.Signature = []byte("not a signature")
	if err := f.cache.approve(ctx, &forged); err == nil {
		t.Fatal("approved unauthenticated release")
	}
	p.TrustID = "other"
	if _, err := f.cache.approvedID(ctx, p); err == nil {
		t.Fatal("accepted a different trust root")
	}
	ctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := f.cache.approve(ctx, mirror); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestUpdateApprovalCorruptionRequiresOnlineEvidence(t *testing.T) {
	f := signedTestCache(t)
	r := f.release(t, f.mirror, "v2.1.0", "installer", true)
	cache := f.publish(t, r, "installer")
	cache.Close()
	ctx := t.Context()
	path := f.cache.approvalPath(r.Authority)
	sealed, err := os.ReadFile(path)
	if err != nil || len(sealed) > cacheApprovalLimit || bytes.Contains(sealed, []byte(r.ReleaseID)) || json.Valid(sealed) {
		t.Fatal("unprotected approval", err)
	}
	plain, err := protectApproval(sealed, true)
	var a channelApproval
	if err != nil || json.Unmarshal(plain, &a) != nil || a != approvalFor(r, a.ApprovedAt) {
		t.Fatal("approval not bound to release")
	}
	a.PolicyEpoch++
	data, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	wrongEpoch, err := protectApproval(data, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, replacement := range [][]byte{nil, plain, wrongEpoch, []byte("damaged"), make([]byte, cacheApprovalLimit+1)} {
		if replacement == nil {
			err = os.Remove(path)
		} else {
			err = os.WriteFile(path, replacement, 0600)
		}
		if err != nil {
			t.Fatal(err)
		}
		if got, err := f.cache.verifyCachedRelease(ctx, f.mirror, r.ReleaseID); err == nil {
			got.Close()
			t.Fatal("accepted missing or corrupt approval")
		}
		if err := f.cache.approve(ctx, r); err != nil {
			t.Fatal("online reapproval", err)
		}
	}
	restored, err := f.cache.verifyCachedRelease(ctx, f.mirror, r.ReleaseID)
	if err != nil {
		t.Fatal("online confirmation did not restore eligibility", err)
	}
	restored.Close()
	oldVersion := appVersion
	t.Cleanup(func() { appVersion = oldVersion })
	appVersion = r.Version
	if got, err := f.cache.verifyCachedRelease(ctx, f.mirror, r.ReleaseID); err == nil {
		got.Close()
		t.Fatal("installed version eligible for recovery")
	}
}
