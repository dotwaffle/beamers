package auth

import (
	"errors"
	"testing"
	"time"
)

// degradeAfterWarmUp makes storage degraded for the service, as after a
// failure of durable command evidence.
func degradeAfterWarmUp(service *Service) {
	service.storageState = &testStorageState{degraded: true}
}

// TestDisabledAccountLeavesTheSessionCache proves that a session of a
// disabled Account does not authenticate from the cache while storage is
// degraded.
func TestDisabledAccountLeavesTheSessionCache(t *testing.T) {
	service, administrator := openHostTestService(t)
	member, err := service.Accounts().CreateAccount(
		t.Context(), administrator, "Mel Member", "member correct horse battery", "create-member",
	)
	if err != nil {
		t.Fatalf("create Account: %v", err)
	}
	session, err := service.Sessions().SignIn(t.Context(), member.Handle, "member correct horse battery", CrewSession)
	if err != nil {
		t.Fatalf("sign in: %v", err)
	}
	if _, err = service.Sessions().AuthenticatePreviouslyValidated(t.Context(), session.Token); err != nil {
		t.Fatalf("validate session: %v", err)
	}
	if err = service.Accounts().DisableAccount(
		t.Context(), administrator, member.ID, "disable-member", "access_revoked",
	); err != nil {
		t.Fatalf("disable Account: %v", err)
	}
	degradeAfterWarmUp(service)
	if _, err = service.Sessions().AuthenticatePreviouslyValidated(t.Context(), session.Token); err == nil {
		t.Fatal("the session of a disabled Account authenticated from the cache")
	}
}

// TestStaleLookupDoesNotCacheARevokedSession proves that a lookup which is
// older than a revocation cannot put the session back into the cache.
func TestStaleLookupDoesNotCacheARevokedSession(t *testing.T) {
	service, administrator := openHostTestService(t)
	session, err := service.Sessions().SignIn(t.Context(), administrator.Handle, "administrator password", CrewSession)
	if err != nil {
		t.Fatalf("sign in: %v", err)
	}
	tokenHash := tokenDigest(session.Token)
	expiresAt := service.now().Add(time.Hour)

	// A request reads the session from storage, and then a revocation of the
	// Account completes before the request caches its result.
	before := service.sessionRevocationCount()
	service.forgetAccountSessions(administrator.ID)
	service.rememberValidatedSession(tokenHash, administrator, expiresAt, CrewSession, before)
	if _, cached := service.validatedSession(tokenHash, service.now()); cached {
		t.Fatal("a lookup older than the revocation cached the session")
	}

	// A lookup that starts after the revocation caches as before.
	service.rememberValidatedSession(tokenHash, administrator, expiresAt, CrewSession, service.sessionRevocationCount())
	if _, cached := service.validatedSession(tokenHash, service.now()); !cached {
		t.Fatal("a lookup after the revocation did not cache the session")
	}

	// A removal by this process counts as a revocation. A lookup that finds
	// no session in storage does not: the call that revoked it counted it, and
	// an unknown token must not stop other requests from caching.
	for name, revoke := range map[string]func(){
		"one session": func() { service.forgetSession(tokenHash) },
		"Account":     func() { service.forgetAccountSessions(administrator.ID) },
	} {
		count := service.sessionRevocationCount()
		revoke()
		if service.sessionRevocationCount() == count {
			t.Errorf("removal of %s did not count as a revocation", name)
		}
	}
	count := service.sessionRevocationCount()
	if _, err = service.Sessions().Authenticate(t.Context(), newTestToken(t, service)); !errors.Is(err, ErrInvalidSession) {
		t.Fatalf("unknown token error = %v, want %v", err, ErrInvalidSession)
	}
	if service.sessionRevocationCount() != count {
		t.Error("a lookup of an unknown token counted as a revocation")
	}
	if err = service.Sessions().SignOut(t.Context(), newTestToken(t, service)); err != nil {
		t.Fatalf("sign out an unknown token: %v", err)
	}
	if service.sessionRevocationCount() != count {
		t.Error("a sign-out of an unknown token counted as a revocation")
	}
	if err = service.Sessions().SignOut(t.Context(), session.Token); err != nil {
		t.Fatalf("sign out: %v", err)
	}
	if service.sessionRevocationCount() == count {
		t.Error("a sign-out of a session did not count as a revocation")
	}
}

// newTestToken returns a well-formed token that names no session.
func newTestToken(t *testing.T, service *Service) string {
	t.Helper()
	token, err := service.newToken()
	if err != nil {
		t.Fatalf("create token: %v", err)
	}
	return token
}

// TestIssuedSessionRespectsRevocations proves the rules for a session that
// this process just created: a revocation after the count was read keeps it
// out of the cache, a session that storage evicted in the same call is not
// cached, and a recovery removes the other sessions of the Account.
func TestIssuedSessionRespectsRevocations(t *testing.T) {
	service, administrator := openHostTestService(t)
	now := service.now().UTC()
	issue := func(token string) Session {
		return Session{
			Token: token, ExpiresAt: now.Add(time.Hour), Account: administrator, Purpose: CrewSession,
		}
	}
	cached := func(session Session) bool {
		_, found := service.validatedSession(tokenDigest(session.Token), now)
		return found
	}

	// The Account is disabled between the storage call and the cache write.
	raced := issue("raced-session-token")
	before := service.sessionRevocationCount()
	service.forgetAccountSessions(administrator.ID)
	service.cacheIssuedSession(issuedSession{session: raced, now: now, revocations: before})
	if cached(raced) {
		t.Fatal("a session issued before a revocation was cached after it")
	}

	// Storage evicted the new session itself to keep the limit.
	evicted := issue("evicted-session-token")
	service.cacheIssuedSession(issuedSession{
		session: evicted, now: now, evicted: []string{tokenDigest(evicted.Token)},
		revocations: service.sessionRevocationCount(),
	})
	if cached(evicted) {
		t.Fatal("a session that storage evicted was cached")
	}

	// An ordinary sign-in caches its session and removes the evicted one.
	first := issue("first-session-token")
	service.cacheIssuedSession(issuedSession{
		session: first, now: now, revocations: service.sessionRevocationCount(),
	})
	second := issue("second-session-token")
	count := service.sessionRevocationCount()
	service.cacheIssuedSession(issuedSession{
		session: second, now: now, evicted: []string{tokenDigest(first.Token)}, revocations: count,
	})
	if !cached(second) || cached(first) || service.sessionRevocationCount() == count {
		t.Fatal("a sign-in did not cache its session, remove the evicted one and count the revocation")
	}

	// A public session is not cached: the cache answers only for a Crew route.
	public := issue("public-session-token")
	public.Purpose = PublicSession
	service.cacheIssuedSession(issuedSession{
		session: public, now: now, revocations: service.sessionRevocationCount(),
	})
	if cached(public) {
		t.Fatal("a new public session was cached")
	}

	// A recovery replaces every session of the Account.
	recovered := issue("recovered-session-token")
	service.cacheIssuedSession(issuedSession{
		session: recovered, now: now, replacesAccount: true,
		revocations: service.sessionRevocationCount(),
	})
	if !cached(recovered) || cached(second) {
		t.Fatal("a recovery did not replace the cached sessions of the Account")
	}

	// A public recovery is not cached, and it still removes the cached Crew
	// sessions of the Account and counts the revocation.
	publicRecovery := issue("public-recovery-token")
	publicRecovery.Purpose = PublicSession
	count = service.sessionRevocationCount()
	service.cacheIssuedSession(issuedSession{
		session: publicRecovery, now: now, replacesAccount: true, revocations: count,
	})
	if cached(publicRecovery) || cached(recovered) || service.sessionRevocationCount() == count {
		t.Fatal("a public recovery did not remove the cached Crew sessions of the Account")
	}
}
