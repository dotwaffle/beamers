package auth

import (
	"errors"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/store"
	"github.com/dotwaffle/beamers/internal/systemactor"
)

// TestPublicSessionHasNoCrewAuthority proves the rules of ADR 0065 for the
// purpose of a session: a public session of an Administrator carries no
// Administrator authority, a Crew route accepts only a Crew session, and the
// purpose is stored with the session.
func TestPublicSessionHasNoCrewAuthority(t *testing.T) {
	service, administrator := openHostTestService(t)
	public, err := service.Sessions().SignIn(
		t.Context(), administrator.Handle, "administrator password", PublicSession,
	)
	if err != nil {
		t.Fatalf("public sign-in: %v", err)
	}
	crew, err := service.Sessions().SignIn(
		t.Context(), administrator.Handle, "administrator password", CrewSession,
	)
	if err != nil {
		t.Fatalf("Crew sign-in: %v", err)
	}
	if public.Account.Administrator || public.Purpose != PublicSession {
		t.Fatalf("public session = %+v, want no Administrator authority", public)
	}
	if !crew.Account.Administrator || crew.Purpose != CrewSession {
		t.Fatalf("Crew session = %+v, want Administrator authority", crew)
	}

	// The stored purpose decides, on a lookup from storage and from the cache.
	for range 2 {
		found, authErr := service.Sessions().Authenticate(t.Context(), public.Token)
		if authErr != nil || found.ID != administrator.ID || found.Administrator ||
			len(found.EventRoles) != 0 {
			t.Fatalf("public session Account = %+v, %v; want an attendee", found, authErr)
		}
		found, authErr = service.Sessions().Authenticate(t.Context(), crew.Token)
		if authErr != nil || !found.Administrator {
			t.Fatalf("Crew session Account = %+v, %v; want an Administrator", found, authErr)
		}
	}

	// A Crew route refuses a public session, whatever cookie carried it.
	crewRoute := RequireCrewSession(t.Context())
	if _, err = service.Sessions().Authenticate(crewRoute, public.Token); !errors.Is(err, ErrInvalidSession) {
		t.Fatalf("public session on a Crew route error = %v, want %v", err, ErrInvalidSession)
	}
	if _, err = service.Sessions().AuthenticatePreviouslyValidated(crewRoute, public.Token); !errors.Is(err, ErrInvalidSession) {
		t.Fatalf("public session on a degraded-capable Crew route error = %v, want %v", err, ErrInvalidSession)
	}
	if _, err = service.Sessions().Authenticate(crewRoute, crew.Token); err != nil {
		t.Fatalf("Crew session on a Crew route: %v", err)
	}
	// The refusal does not end the public session.
	if _, err = service.Sessions().Authenticate(t.Context(), public.Token); err != nil {
		t.Fatalf("public session after a Crew route refused it: %v", err)
	}
}

// TestPublicSessionCannotChangeCredentialsOfACrewAccount proves that a public
// session of an Account with Crew authority cannot make or remove a
// credential, because a new credential could start a Crew session. An Account
// without Crew authority keeps its self-service over a public session.
func TestPublicSessionCannotChangeCredentialsOfACrewAccount(t *testing.T) {
	service, administrator := openHostTestService(t)
	if _, err := service.Accounts().CreateAccount(
		t.Context(), administrator, "Mel Member", "member correct horse battery", "create-member",
	); err != nil {
		t.Fatalf("create Account: %v", err)
	}
	crewSession, err := service.Sessions().SignIn(
		t.Context(), administrator.Handle, "administrator password", PublicSession,
	)
	if err != nil {
		t.Fatalf("public sign-in of the Administrator: %v", err)
	}
	// The lookup from storage and the session value agree.
	withheld, err := service.Sessions().Authenticate(t.Context(), crewSession.Token)
	if err != nil || !withheld.CrewAuthorityWithheld || !crewSession.Account.CrewAuthorityWithheld {
		t.Fatalf("public session of an Administrator = %+v, %v; want authority withheld", withheld, err)
	}
	rp := WebAuthnRelyingParty{ID: "beamers.test", Origin: "https://beamers.test"}
	for name, change := range map[string]func() error{
		"replace Recovery Codes": func() error {
			_, changeErr := service.Recovery().ReplaceRecoveryCodes(t.Context(), withheld, "replace-codes")
			return changeErr
		},
		"remove password": func() error { return service.Credentials().RemovePassword(t.Context(), withheld, "remove-password") },
		"revoke passkey": func() error {
			return service.Credentials().RevokeWebAuthnCredential(t.Context(), withheld, 1, "revoke-passkey")
		},
		"begin passkey registration": func() error {
			_, changeErr := service.Credentials().BeginWebAuthnRegistration(t.Context(), withheld, rp)
			return changeErr
		},
		"finish passkey registration": func() error {
			_, changeErr := service.Credentials().FinishWebAuthnRegistration(
				t.Context(), withheld, rp, "ceremony", "key", []byte("{}"),
			)
			return changeErr
		},
		"link SceneID": func() error {
			_, changeErr := service.Federation().LinkFederatedIdentity(t.Context(), withheld, "sceneid", "https://id.scene.org", "42", "link-sceneid")
			return changeErr
		},
	} {
		if changeErr := change(); !errors.Is(changeErr, ErrCrewSessionRequired) {
			t.Errorf("%s with a public session error = %v, want %v", name, changeErr, ErrCrewSessionRequired)
		}
	}

	member, err := service.Sessions().SignIn(t.Context(), "Mel Member", "member correct horse battery", PublicSession)
	if err != nil || member.Account.CrewAuthorityWithheld {
		t.Fatalf("public sign-in of an attendee = %+v, %v; want nothing withheld", member, err)
	}
	if _, err = service.Recovery().ReplaceRecoveryCodes(t.Context(), member.Account, "member-replace-codes"); err != nil {
		t.Fatalf("attendee replaces Recovery Codes over a public session: %v", err)
	}
}

// TestDegradedStorageKeepsThePurposeOfACachedSession proves that the session
// cache, which answers for storage while storage is degraded, does not give a
// public session to a Crew route.
func TestDegradedStorageKeepsThePurposeOfACachedSession(t *testing.T) {
	service, administrator := openHostTestService(t)
	public, err := service.Sessions().SignIn(
		t.Context(), administrator.Handle, "administrator password", PublicSession,
	)
	if err != nil {
		t.Fatalf("public sign-in: %v", err)
	}
	crew, err := service.Sessions().SignIn(
		t.Context(), administrator.Handle, "administrator password", CrewSession,
	)
	if err != nil {
		t.Fatalf("Crew sign-in: %v", err)
	}
	for _, token := range []string{public.Token, crew.Token} {
		if _, err = service.Sessions().AuthenticatePreviouslyValidated(t.Context(), token); err != nil {
			t.Fatalf("validate session: %v", err)
		}
	}
	degradeAfterWarmUp(service)
	crewRoute := RequireCrewSession(t.Context())
	if found, authErr := service.Sessions().AuthenticatePreviouslyValidated(crewRoute, public.Token); authErr == nil {
		t.Fatalf("cached public session on a Crew route = %+v, want an error", found)
	}
	found, err := service.Sessions().AuthenticatePreviouslyValidated(crewRoute, crew.Token)
	if err != nil || !found.Administrator {
		t.Fatalf("cached Crew session on a Crew route = %+v, %v", found, err)
	}
	found, err = service.Sessions().AuthenticatePreviouslyValidated(t.Context(), public.Token)
	if err != nil || found.Administrator {
		t.Fatalf("cached public session = %+v, %v; want an attendee", found, err)
	}
}

// TestEachSessionCreationStoresItsPurpose proves that the paths that create a
// session store the purpose that the caller gave.
func TestEachSessionCreationStoresItsPurpose(t *testing.T) {
	check := func(t *testing.T, service *Service, session Session, err error, purpose SessionPurpose) {
		t.Helper()
		if err != nil {
			t.Fatalf("create session: %v", err)
		}
		_, authErr := service.Sessions().Authenticate(RequireCrewSession(t.Context()), session.Token)
		if accepted := authErr == nil; accepted != (purpose == CrewSession) || session.Purpose != purpose {
			t.Fatalf("session with purpose %d: Crew route accepted = %t, reported purpose %d",
				purpose, accepted, session.Purpose)
		}
	}
	for _, purpose := range []SessionPurpose{PublicSession, CrewSession} {
		t.Run("bootstrap", func(t *testing.T) {
			service := openUninitializedTestService(t)
			bootstrap, err := service.Accounts().IssueBootstrap(t.Context())
			if err != nil {
				t.Fatalf("issue bootstrap: %v", err)
			}
			session, err := service.Accounts().BootstrapAdministrator(
				t.Context(), bootstrap, "First Admin", "first administrator password", purpose,
			)
			check(t, service, session, err, purpose)
		})
		t.Run("host redemption", func(t *testing.T) {
			service, administrator := openHostTestService(t)
			issued, err := service.Recovery().RecoverAsHost(
				t.Context(), HostActor{User: "uid 1000"}, administrator.Handle, false, "host-recover",
			)
			if err != nil {
				t.Fatalf("host recovery: %v", err)
			}
			session, err := service.Recovery().RedeemHostSetupToken(
				t.Context(), issued.Token, hostTestPassword, "redeem", purpose,
			)
			check(t, service, session, err, purpose)
		})
	}
}

// openUninitializedTestService returns a service for an installation that has
// no Account.
func openUninitializedTestService(t *testing.T) *Service {
	t.Helper()
	dataDir := t.TempDir()
	host := systemactor.NewContext(t.Context(), systemactor.HostMaintenance)
	if err := store.Initialize(host, dataDir); err != nil {
		t.Fatalf("initialize authentication storage: %v", err)
	}
	storage, err := store.Open(host, dataDir)
	if err != nil {
		t.Fatalf("open authentication storage: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := storage.Close(); closeErr != nil {
			t.Errorf("close authentication storage: %v", closeErr)
		}
	})
	service, err := New(storage, Config{
		Now: time.Now, Random: testRandomReader{},
		BootstrapTTL: time.Hour, SessionTTL: time.Hour, RecoveryTokenTTL: 15 * time.Minute,
	})
	if err != nil {
		t.Fatalf("create authentication service: %v", err)
	}
	service.random = new(incrementingRandomReader)
	return service
}
