package auth

import (
	"context"
	"errors"
	"time"

	"github.com/dotwaffle/beamers/internal/federation"
)

// ErrFreshProofRequired means the Administrator did not authenticate again
// for this action on this Account in this session, or that proof was used or
// has expired.
var ErrFreshProofRequired = errors.New("fresh authentication required")

// proofTTL is how long a fresh proof can wait for its action.
const proofTTL = 5 * time.Minute

// maxAuthTimeSkew is how far in the future a provider's time of
// authentication can be, for the difference between two clocks.
const maxAuthTimeSkew = 60 * time.Second

// maxProofs is the most fresh proofs that the service keeps. A new proof
// replaces the proof that expires first when the service holds this many.
const maxProofs = 1024

// AuthorityChange names a change of Administrator authority that needs a
// fresh proof.
type AuthorityChange string

// The changes of Administrator authority. Each value is the action of the
// command that makes the change.
const (
	AuthorityGrant  AuthorityChange = "GrantAdministrator"
	AuthorityRevoke AuthorityChange = "RevokeAdministrator"
)

// proofKey binds a fresh proof to one session, one action and one target
// Account.
type proofKey struct {
	sessionHash string
	change      AuthorityChange
	accountID   int
}

func newProofKey(sessionToken string, change AuthorityChange, accountID int) proofKey {
	return proofKey{sessionHash: tokenDigest(sessionToken), change: change, accountID: accountID}
}

// recordProof stores a fresh proof. The proofs live in process memory, so a
// restart, a Restore or an upgrade discards them.
func (service *Service) recordProof(key proofKey) {
	service.recordProofUntil(key, func(now time.Time) (time.Time, bool) { return now.Add(proofTTL), true })
}

// recordProofUntil stores a fresh proof that expires at the time that
// expiry returns for the current time. It stores nothing and reports false
// when expiry refuses the proof.
func (service *Service) recordProofUntil(
	key proofKey,
	expiry func(now time.Time) (time.Time, bool),
) bool {
	service.proofMu.Lock()
	defer service.proofMu.Unlock()
	now := service.now().UTC()
	expiresAt, valid := expiry(now)
	if !valid {
		return false
	}
	var oldest proofKey
	var oldestExpiry time.Time
	for found, expiresAt := range service.proofs {
		if !expiresAt.After(now) {
			delete(service.proofs, found)
			continue
		}
		if oldestExpiry.IsZero() || expiresAt.Before(oldestExpiry) {
			oldest, oldestExpiry = found, expiresAt
		}
	}
	if _, replaces := service.proofs[key]; !replaces && len(service.proofs) >= maxProofs {
		delete(service.proofs, oldest)
	}
	service.proofs[key] = expiresAt
	return true
}

// takeProof consumes a fresh proof. A proof works one time.
func (service *Service) takeProof(key proofKey) bool {
	service.proofMu.Lock()
	defer service.proofMu.Unlock()
	// Read the clock under the lock, so a wait for the lock cannot make an
	// expired proof valid.
	now := service.now().UTC()
	expiresAt, found := service.proofs[key]
	delete(service.proofs, key)
	return found && expiresAt.After(now)
}

// HasFreshProof reports whether an unexpired proof waits for this action. It
// does not consume the proof.
func (view ProofsService) HasFreshProof(sessionToken string, change AuthorityChange, accountID int) bool {
	_, found := view.FreshProofExpiry(sessionToken, change, accountID)
	return found
}

// FreshProofExpiry returns the expiry of the unexpired proof that waits for
// this action. A federated proof can expire before the full proof lifetime.
// It does not consume the proof.
func (view ProofsService) FreshProofExpiry(
	sessionToken string,
	change AuthorityChange,
	accountID int,
) (time.Time, bool) {
	view.s.proofMu.Lock()
	defer view.s.proofMu.Unlock()
	now := view.s.now().UTC()
	expiresAt, found := view.s.proofs[newProofKey(sessionToken, change, accountID)]
	if !found || !expiresAt.After(now) {
		return time.Time{}, false
	}
	return expiresAt, true
}

// ProveWithPassword records a fresh proof for one change of Administrator
// authority after it verifies the password of the Administrator.
func (view ProofsService) ProveWithPassword(
	ctx context.Context,
	actor Account,
	sessionToken string,
	change AuthorityChange,
	accountID int,
	password string,
) error {
	if err := view.s.Reauthenticate(ctx, actor, password); err != nil {
		return err
	}
	view.s.recordProof(newProofKey(sessionToken, change, accountID))
	return nil
}

// ProveWithFederatedIdentity records a fresh proof for one change of
// Administrator authority after a provider confirmed an issuer subject. The
// issuer and the subject must already be an active Federated Identity of the
// Administrator. It creates no session, no Account and no link.
//
// authTime is the time at which the person entered a credential at the
// provider. The proof then expires at the earlier of now plus the proof
// lifetime and authTime plus the proof lifetime. A time more than one minute
// in the future, or a proof that has already expired, is refused with
// ErrFreshProofRequired.
//
// A zero authTime is accepted only for the SceneID issuer, which gives no
// time of authentication. That proves that the browser has a live session
// at the provider, and not that the person entered a credential again. ADR
// 0066 states this limit. For another issuer, a zero authTime is refused
// with ErrFreshProofRequired.
func (view ProofsService) ProveWithFederatedIdentity(
	ctx context.Context,
	actor Account,
	sessionToken string,
	change AuthorityChange,
	accountID int,
	issuer string,
	subject string,
	authTime time.Time,
) error {
	if !actor.Administrator {
		return ErrAdministratorRequired
	}
	if issuer == "" || subject == "" {
		return ErrAuthenticationFailed
	}
	identities, err := view.s.ListFederatedIdentities(ctx, actor)
	if err != nil {
		return err
	}
	for _, identity := range identities {
		if identity.Revoked || identity.Issuer != issuer || identity.Subject != subject {
			continue
		}
		if authTime.IsZero() {
			if issuer != federation.SceneIDIssuer {
				return ErrFreshProofRequired
			}
			view.s.recordProof(newProofKey(sessionToken, change, accountID))
			return nil
		}
		return view.recordAuthTimeProof(newProofKey(sessionToken, change, accountID), authTime.UTC())
	}
	return ErrAuthenticationFailed
}

// recordAuthTimeProof records a proof whose freshness follows the time of
// authentication at the provider. The clock is read under the lock of the
// proofs, as it is when a proof is consumed.
func (view ProofsService) recordAuthTimeProof(key proofKey, authTime time.Time) error {
	recorded := view.s.recordProofUntil(key, func(now time.Time) (time.Time, bool) {
		expiresAt := now.Add(proofTTL)
		if fromAuthTime := authTime.Add(proofTTL); fromAuthTime.Before(expiresAt) {
			expiresAt = fromAuthTime
		}
		if authTime.After(now.Add(maxAuthTimeSkew)) || !expiresAt.After(now) {
			return time.Time{}, false
		}
		return expiresAt, true
	})
	if !recorded {
		return ErrFreshProofRequired
	}
	return nil
}
