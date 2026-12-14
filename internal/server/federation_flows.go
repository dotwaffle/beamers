package server

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"sync"
	"time"
)

const (
	federationCookiePrefix = "beamers_federation_"
	federationFlowTTL      = 10 * time.Minute
)

// federationPurpose is the immutable purpose of a flow. The callback
// dispatches only from the stored purpose, and only a sign-in may create an
// Account or a session.
type federationPurpose uint8

const (
	purposeSignIn federationPurpose = iota + 1
	purposeLink
	purposeProof
)

func (purpose federationPurpose) String() string {
	switch purpose {
	case purposeSignIn:
		return "sign-in"
	case purposeLink:
		return "link"
	case purposeProof:
		return "proof"
	default:
		return "unknown"
	}
}

// federationPool separates the pending flows that anybody can start from the
// flows that a signed-in Account starts, so that sign-in starts cannot use
// the capacity of a link or a proof.
type federationPool uint8

const (
	federationSignInPool federationPool = iota
	federationAuthenticatedPool
	federationPoolCount
)

func (purpose federationPurpose) pool() federationPool {
	if purpose == purposeSignIn {
		return federationSignInPool
	}
	return federationAuthenticatedPool
}

// federationPoolLimit bounds the pending flows of one pool, in total and for
// each client address. Both limits count the flows of every provider.
type federationPoolLimit struct {
	total     int
	perClient int
}

var defaultFederationPoolLimits = [federationPoolCount]federationPoolLimit{
	federationSignInPool:        {total: 1024, perClient: 16},
	federationAuthenticatedPool: {total: 256, perClient: 8},
}

type federationFlow struct {
	// providerID names the provider that began the flow. Only the callback
	// of that provider can finish it.
	providerID  string
	purpose     federationPurpose
	client      string
	bindingHash [sha256.Size]byte
	expiresAt   time.Time
	accountID   int
	returnTo    string
	// nonce and verifier are the OpenID Connect nonce and the PKCE code
	// verifier of the flow. They never leave the server except to the
	// provider.
	nonce    string
	verifier string
	// proof is set for a flow that proves an Administrator again for one
	// change of Administrator authority. Such a flow signs nobody in and
	// links nothing.
	proof *federationProof
	// taken is set when a callback took the flow. The flow keeps its place
	// in the pool until the callback ends, so the pools also bound the
	// callbacks that run.
	taken bool
}

// federationFlowTable holds the pending flows in process memory. It never
// evicts a live flow: a start is refused when its pool is full.
type federationFlowTable struct {
	mu      sync.Mutex
	limits  [federationPoolCount]federationPoolLimit
	flows   map[string]federationFlow
	totals  [federationPoolCount]int
	clients [federationPoolCount]map[string]int
}

func newFederationFlowTable(limits [federationPoolCount]federationPoolLimit) *federationFlowTable {
	table := &federationFlowTable{limits: limits, flows: make(map[string]federationFlow)}
	for pool := range table.clients {
		table.clients[pool] = make(map[string]int)
	}
	return table
}

// remember stores a new flow. It reports false when the pool of the flow
// or the share of its client is full after expired flows are removed.
func (table *federationFlowTable) remember(now time.Time, state string, flow federationFlow) bool {
	table.mu.Lock()
	defer table.mu.Unlock()
	pool := flow.purpose.pool()
	if !table.fitsLocked(pool, flow.client) {
		table.removeExpiredLocked(now)
		if !table.fitsLocked(pool, flow.client) {
			return false
		}
	}
	table.flows[state] = flow
	table.totals[pool]++
	table.clients[pool][flow.client]++
	return true
}

func (table *federationFlowTable) fitsLocked(pool federationPool, client string) bool {
	limit := table.limits[pool]
	return table.totals[pool] < limit.total && table.clients[pool][client] < limit.perClient
}

// take consumes the flow of a state when the provider, the expiry and the
// binding all match. A mismatch leaves the flow and every other flow usable.
// A taken flow cannot be taken again, and it keeps its place in the pool
// until the callback calls finish.
func (table *federationFlowTable) take(
	now time.Time,
	state string,
	providerID string,
	binding string,
) (federationFlow, bool) {
	bindingHash := sha256.Sum256([]byte(binding))
	table.mu.Lock()
	defer table.mu.Unlock()
	flow, found := table.flows[state]
	if !found || flow.taken {
		return federationFlow{}, false
	}
	if !flow.expiresAt.After(now) {
		table.deleteLocked(state, flow)
		return federationFlow{}, false
	}
	if flow.providerID != providerID ||
		subtle.ConstantTimeCompare(flow.bindingHash[:], bindingHash[:]) != 1 {
		return federationFlow{}, false
	}
	flow.taken = true
	table.flows[state] = flow
	return flow, true
}

// finish removes a taken flow when its callback ends.
func (table *federationFlowTable) finish(state string) {
	table.mu.Lock()
	defer table.mu.Unlock()
	if flow, found := table.flows[state]; found && flow.taken {
		table.deleteLocked(state, flow)
	}
}

// forget removes a flow that never reached the provider.
func (table *federationFlowTable) forget(state string) {
	table.mu.Lock()
	defer table.mu.Unlock()
	if flow, found := table.flows[state]; found {
		table.deleteLocked(state, flow)
	}
}

func (table *federationFlowTable) removeExpiredLocked(now time.Time) {
	for state, flow := range table.flows {
		if !flow.expiresAt.After(now) {
			table.deleteLocked(state, flow)
		}
	}
}

func (table *federationFlowTable) deleteLocked(state string, flow federationFlow) {
	pool := flow.purpose.pool()
	delete(table.flows, state)
	table.totals[pool]--
	if table.clients[pool][flow.client] <= 1 {
		delete(table.clients[pool], flow.client)
	} else {
		table.clients[pool][flow.client]--
	}
}

// federationCookieName names the binding cookie of one flow. Each flow has
// its own cookie, so a second flow in another tab does not replace it. The
// name is a digest of the state, so it is always a valid cookie name.
func federationCookieName(state string) string {
	digest := sha256.Sum256([]byte(state))
	return federationCookiePrefix + base64.RawURLEncoding.EncodeToString(digest[:12])
}
