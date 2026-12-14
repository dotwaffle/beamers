package server

import (
	"crypto/sha256"
	"testing"
	"time"
)

// testFlow returns a flow of the provider "one".
func testFlow(client, binding string, purpose federationPurpose, expiresAt time.Time) federationFlow {
	flow := federationFlow{
		providerID: "one", purpose: purpose, client: client, expiresAt: expiresAt,
	}
	flow.bindingHash = sha256.Sum256([]byte(binding))
	return flow
}

func TestFederationFlowTableBoundsPoolsWithoutEviction(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	expiry := now.Add(federationFlowTTL)
	table := newFederationFlowTable([federationPoolCount]federationPoolLimit{
		federationSignInPool:        {total: 3, perClient: 2},
		federationAuthenticatedPool: {total: 2, perClient: 1},
	})
	remember := func(state, client string, purpose federationPurpose) bool {
		return table.remember(now, state, testFlow(client, "binding-"+state, purpose, expiry))
	}
	if !remember("a1", "client-a", purposeSignIn) || !remember("a2", "client-a", purposeSignIn) {
		t.Fatal("the first two sign-in flows of a client were refused")
	}
	if remember("a3", "client-a", purposeSignIn) {
		t.Fatal("a third sign-in flow of one client was accepted")
	}
	if !remember("b1", "client-b", purposeSignIn) {
		t.Fatal("another client was refused before the pool was full")
	}
	if remember("c1", "client-c", purposeSignIn) {
		t.Fatal("a sign-in flow was accepted in a full pool")
	}
	// The sign-in pool is full, and the reserved pool still accepts a link
	// and a proof.
	if !remember("l1", "client-c", purposeLink) || !remember("p1", "client-d", purposeProof) {
		t.Fatal("a full sign-in pool refused an authenticated flow")
	}
	if remember("l2", "client-c", purposeLink) {
		t.Fatal("a second authenticated flow of one client was accepted")
	}
	// A refusal evicts nothing.
	for _, state := range []string{"a1", "a2", "b1", "l1", "p1"} {
		if _, ok := table.take(now, state, "one", "binding-"+state); !ok {
			t.Fatalf("flow %s was evicted", state)
		}
	}
}

func TestFederationFlowTableExpiryFreesCapacity(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	table := newFederationFlowTable([federationPoolCount]federationPoolLimit{
		federationSignInPool:        {total: 1, perClient: 1},
		federationAuthenticatedPool: {total: 1, perClient: 1},
	})
	if !table.remember(now, "old", testFlow("client", "old", purposeSignIn, now.Add(federationFlowTTL))) {
		t.Fatal("first flow refused")
	}
	later := now.Add(federationFlowTTL - time.Second)
	if table.remember(later, "new", testFlow("client", "new", purposeSignIn, later.Add(federationFlowTTL))) {
		t.Fatal("a live flow did not hold its place")
	}
	// The expiry is exclusive: at the expiry instant the flow is gone.
	expired := now.Add(federationFlowTTL)
	if !table.remember(expired, "new", testFlow("client", "new", purposeSignIn, expired.Add(federationFlowTTL))) {
		t.Fatal("an expired flow kept its place")
	}
	if _, ok := table.take(expired, "old", "one", "old"); ok {
		t.Fatal("an expired flow was taken")
	}
}

func TestFederationFlowTableMismatchLeavesFlowUsable(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	table := newFederationFlowTable(defaultFederationPoolLimits)
	if !table.remember(now, "state", testFlow("client", "binding", purposeSignIn, now.Add(federationFlowTTL))) {
		t.Fatal("flow refused")
	}
	if _, ok := table.take(now, "state", "two", "binding"); ok {
		t.Fatal("another provider took the flow")
	}
	if _, ok := table.take(now, "state", "one", "wrong-binding"); ok {
		t.Fatal("a wrong binding took the flow")
	}
	if _, ok := table.take(now, "state", "one", "binding"); !ok {
		t.Fatal("a mismatch consumed the flow")
	}
	if _, ok := table.take(now, "state", "one", "binding"); ok {
		t.Fatal("a flow was taken twice")
	}
	// The expiry is exclusive: at the expiry instant the flow is not taken.
	if !table.remember(now, "late", testFlow("client", "late", purposeSignIn, now.Add(federationFlowTTL))) {
		t.Fatal("flow refused")
	}
	if _, ok := table.take(now.Add(federationFlowTTL), "late", "one", "late"); ok {
		t.Fatal("an expired flow was taken")
	}
}
