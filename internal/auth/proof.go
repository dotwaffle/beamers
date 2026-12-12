package auth

import (
	"context"
	"errors"
	"time"
)

// ErrFreshProofRequired means the Administrator did not authenticate again
// for this action on this Account in this session, or that proof was used or
// has expired.
var ErrFreshProofRequired = errors.New("fresh authentication required")

// proofTTL is how long a fresh proof can wait for its action.
const proofTTL = 5 * time.Minute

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
	service.proofMu.Lock()
	defer service.proofMu.Unlock()
	now := service.now().UTC()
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
	service.proofs[key] = now.Add(proofTTL)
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
func (service *Service) HasFreshProof(sessionToken string, change AuthorityChange, accountID int) bool {
	service.proofMu.Lock()
	defer service.proofMu.Unlock()
	now := service.now().UTC()
	expiresAt, found := service.proofs[newProofKey(sessionToken, change, accountID)]
	return found && expiresAt.After(now)
}

// ProveWithPassword records a fresh proof for one change of Administrator
// authority after it verifies the password of the Administrator.
func (service *Service) ProveWithPassword(
	ctx context.Context,
	actor Account,
	sessionToken string,
	change AuthorityChange,
	accountID int,
	password string,
) error {
	if err := service.Reauthenticate(ctx, actor, password); err != nil {
		return err
	}
	service.recordProof(newProofKey(sessionToken, change, accountID))
	return nil
}

// ProveWithFederatedIdentity records a fresh proof for one change of
// Administrator authority after a provider confirmed a subject. The subject
// must already be an active Federated Identity of the Administrator. It
// creates no session, no Account and no link.
//
// The provider gives no time of authentication, so this proves that the
// browser has a live session at the provider, and not that the person entered
// a credential again. ADR 0066 states this limit.
func (service *Service) ProveWithFederatedIdentity(
	ctx context.Context,
	actor Account,
	sessionToken string,
	change AuthorityChange,
	accountID int,
	provider string,
	subject string,
) error {
	if !actor.Administrator {
		return ErrAdministratorRequired
	}
	provider, subject, err := validateFederatedIdentity(provider, subject)
	if err != nil {
		return ErrAuthenticationFailed
	}
	identities, err := service.ListFederatedIdentities(ctx, actor)
	if err != nil {
		return err
	}
	for _, identity := range identities {
		if !identity.Revoked && identity.Provider == provider && identity.Subject == subject {
			service.recordProof(newProofKey(sessionToken, change, accountID))
			return nil
		}
	}
	return ErrAuthenticationFailed
}
