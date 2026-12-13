package auth

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/dotwaffle/beamers/internal/store"
	"github.com/dotwaffle/beamers/internal/systemactor"
)

// SessionCounts returns token-free active durable and in-memory session counts.
func (view SessionsService) SessionCounts(ctx context.Context) (SessionCounts, error) {
	ctx = systemactor.NewContext(ctx, systemactor.HostMaintenance)
	now := view.s.now().UTC()
	durable, err := view.s.storage.Access().CountAccountSessions(ctx, now)
	if err != nil {
		return SessionCounts{}, err
	}
	view.s.pruneSessionCache(now)
	view.s.sessionMu.RLock()
	cached := len(view.s.sessions)
	view.s.sessionMu.RUnlock()
	return SessionCounts{
		Active:          durable.Active,
		Cached:          cached,
		Stored:          durable.Stored,
		PerAccountLimit: store.MaxActiveSessionsPerAccount,
	}, nil
}

// Authenticate returns the Account for an active durable session.
func (view SessionsService) Authenticate(ctx context.Context, token string) (Account, error) {
	return view.s.authenticate(ctx, token)
}

// AuthenticatePreviouslyValidated authenticates normally while storage is
// available. During degraded storage, it returns an unexpired Account snapshot
// that this method previously validated. Use it only for Emergency Alerts.
func (view SessionsService) AuthenticatePreviouslyValidated(
	ctx context.Context,
	token string,
) (Account, error) {
	if !validToken(token) {
		return Account{}, ErrInvalidSession
	}
	ctx = systemactor.NewContext(ctx, systemactor.PublicVisitor)
	now := view.s.now().UTC()
	tokenHash := tokenDigest(token)
	cached, previouslyValidated := view.s.validatedSession(tokenHash, now)
	if previouslyValidated && crewSessionRequired(ctx) &&
		view.s.cachedPurpose(tokenHash) != CrewSession {
		// A public session is no session on a Crew route, also from the cache.
		previouslyValidated = false
	}
	if view.s.storageDegraded() {
		if previouslyValidated {
			return cached, nil
		}
		return Account{}, ErrStorageDegraded
	}
	// Read the revocation count before storage. A revocation that completes
	// after this point must win over the result of this lookup.
	revocations := view.s.sessionRevocationCount()
	found, err := view.s.storage.Access().FindAccountSession(ctx, tokenHash, now)
	if errors.Is(err, store.ErrInvalidSession) {
		view.s.dropSession(tokenHash)
		return Account{}, ErrInvalidSession
	}
	if err != nil {
		if previouslyValidated {
			if view.s.storageState != nil {
				_ = view.s.storageState.PrepareEmergencyStorage(ctx)
				if !view.s.storageDegraded() {
					return Account{}, err
				}
			}
			return cached, nil
		}
		return Account{}, err
	}
	purpose := storedPurpose(found)
	if purpose != CrewSession && crewSessionRequired(ctx) {
		return Account{}, ErrInvalidSession
	}
	authenticated := sessionAccount(found, purpose)
	if view.s.storageState != nil {
		probeErr := view.s.storageState.PrepareEmergencyStorage(ctx)
		if probeErr != nil || view.s.storageDegraded() {
			if errors.Is(probeErr, context.Canceled) ||
				errors.Is(probeErr, context.DeadlineExceeded) {
				return Account{}, probeErr
			}
			if previouslyValidated {
				return cached, nil
			}
			return Account{}, ErrStorageDegraded
		}
	}
	view.s.rememberValidatedSession(
		tokenHash,
		authenticated,
		found.SessionExpiresAt,
		purpose,
		revocations,
	)
	return cloneAccount(authenticated), nil
}

func (service *Service) authenticate(ctx context.Context, token string) (Account, error) {
	ctx = systemactor.NewContext(ctx, systemactor.PublicVisitor)
	if !validToken(token) {
		return Account{}, ErrInvalidSession
	}
	now := service.now().UTC()
	tokenHash := tokenDigest(token)
	if service.storageDegraded() {
		return Account{}, ErrStorageDegraded
	}
	// Read the revocation count before storage. A revocation that completes
	// after this point must win over the result of this lookup.
	revocations := service.sessionRevocationCount()
	found, err := service.storage.Access().FindAccountSession(ctx, tokenHash, now)
	if errors.Is(err, store.ErrInvalidSession) {
		service.dropSession(tokenHash)
		return Account{}, ErrInvalidSession
	}
	if err != nil {
		return Account{}, err
	}
	purpose := storedPurpose(found)
	if purpose != CrewSession && crewSessionRequired(ctx) {
		return Account{}, ErrInvalidSession
	}
	authenticated := sessionAccount(found, purpose)
	service.rememberValidatedSession(
		tokenHash,
		authenticated,
		found.SessionExpiresAt,
		purpose,
		revocations,
	)
	return cloneAccount(authenticated), nil
}

// SignOut durably revokes a session. Invalid tokens have the same successful result.
func (view SessionsService) SignOut(ctx context.Context, token string) error {
	ctx = systemactor.NewContext(ctx, systemactor.PublicVisitor)
	if !validToken(token) {
		return nil
	}
	if view.s.storageDegraded() {
		return ErrStorageDegraded
	}
	tokenHash := tokenDigest(token)
	revoked, err := view.s.storage.Access().RevokeAccountSession(ctx, tokenHash, view.s.now().UTC())
	if err != nil {
		return err
	}
	if !revoked {
		// An unknown token revokes nothing, so it must not stop other
		// requests from caching.
		view.s.dropSession(tokenHash)
		return nil
	}
	view.s.forgetSession(tokenHash)
	return nil
}

// cachedPurpose returns the purpose of a cached session. A session that is
// not in the cache has the purpose PublicSession.
func (service *Service) cachedPurpose(tokenHash string) SessionPurpose {
	service.sessionMu.RLock()
	defer service.sessionMu.RUnlock()
	return service.sessions[tokenHash].purpose
}

// sessionRevocationCount returns how many times the cache removed sessions.
func (service *Service) sessionRevocationCount() uint64 {
	service.sessionMu.RLock()
	defer service.sessionMu.RUnlock()
	return service.sessionRevocations
}

// rememberValidatedSession caches a session that storage confirmed, unless
// the cache removed any session after the caller read revocations. The lookup
// can be older than a revocation of this session, and the cache answers for
// storage while storage is degraded, so a stale result must not return.
func (service *Service) rememberValidatedSession(
	tokenHash string,
	account Account,
	expiresAt time.Time,
	purpose SessionPurpose,
	revocations uint64,
) {
	service.sessionMu.Lock()
	defer service.sessionMu.Unlock()
	if service.sessionRevocations != revocations {
		return
	}
	service.sessions[tokenHash] = validatedSession{
		account: cloneAccount(account), expiresAt: expiresAt, purpose: purpose,
	}
}

func (service *Service) validatedSession(
	tokenHash string,
	now time.Time,
) (Account, bool) {
	service.sessionMu.RLock()
	cached, ok := service.sessions[tokenHash]
	service.sessionMu.RUnlock()
	if !ok || !cached.expiresAt.After(now) {
		if ok {
			service.dropSession(tokenHash)
		}
		return Account{}, false
	}
	return cloneAccount(cached.account), true
}

// issuedSession is a session that this process just created in storage.
type issuedSession struct {
	session Session
	now     time.Time
	// evicted lists the sessions that storage revoked to keep the limit of
	// sessions for each Account.
	evicted []string
	// replacesAccount is true when storage revoked every other session of the
	// Account in the same transaction.
	replacesAccount bool
	// revocations is the revocation count from before the storage call.
	revocations uint64
}

// cacheIssuedSession applies the revocations that came with a new session,
// and caches the new session. It does not cache the session when the cache
// removed any session after the caller read the count, because a revocation
// that committed after the session was created can include it. It also does
// not cache a session that storage evicted in the same call.
func (service *Service) cacheIssuedSession(issued issuedSession) {
	tokenHash := tokenDigest(issued.session.Token)
	service.sessionMu.Lock()
	defer service.sessionMu.Unlock()
	current := service.sessionRevocations == issued.revocations
	for cachedHash, cached := range service.sessions {
		if !cached.expiresAt.After(issued.now) ||
			issued.replacesAccount && cached.account.ID == issued.session.Account.ID {
			delete(service.sessions, cachedHash)
		}
	}
	for _, evictedHash := range issued.evicted {
		delete(service.sessions, evictedHash)
	}
	if len(issued.evicted) > 0 || issued.replacesAccount {
		service.sessionRevocations++
	}
	if !current || slices.Contains(issued.evicted, tokenHash) {
		return
	}
	// The cache answers only for a Crew route while storage is degraded, and
	// a public session is no session there. The Account of a new session
	// also has no Event Grants yet, so it cannot say whether Crew authority
	// is withheld. A lookup from storage does.
	if issued.session.Purpose != CrewSession {
		return
	}
	service.sessions[tokenHash] = validatedSession{
		account: cloneAccount(issued.session.Account), expiresAt: issued.session.ExpiresAt,
		purpose: issued.session.Purpose,
	}
}

// dropSession removes a cache entry that is expired or that storage no longer
// has. It is not a revocation: the call that revoked the session counted it.
func (service *Service) dropSession(tokenHash string) {
	service.sessionMu.Lock()
	defer service.sessionMu.Unlock()
	delete(service.sessions, tokenHash)
}

// forgetSession removes one session that this process revoked in storage.
func (service *Service) forgetSession(tokenHash string) {
	service.sessionMu.Lock()
	defer service.sessionMu.Unlock()
	service.sessionRevocations++
	delete(service.sessions, tokenHash)
}

func (service *Service) forgetAccountSessions(accountID int) {
	service.sessionMu.Lock()
	defer service.sessionMu.Unlock()
	service.sessionRevocations++
	for tokenHash, session := range service.sessions {
		if session.account.ID == accountID {
			delete(service.sessions, tokenHash)
		}
	}
}

func (service *Service) pruneSessionCache(now time.Time) {
	service.sessionMu.Lock()
	defer service.sessionMu.Unlock()
	for tokenHash, cached := range service.sessions {
		if !cached.expiresAt.After(now) {
			delete(service.sessions, tokenHash)
		}
	}
}

func newSession(
	token string,
	expiresAt time.Time,
	found store.AccountCredential,
	purpose SessionPurpose,
) Session {
	if purpose != CrewSession {
		purpose = PublicSession
	}
	return Session{
		Token: token, ExpiresAt: expiresAt,
		Account: sessionAccount(found, purpose), Purpose: purpose,
	}
}
