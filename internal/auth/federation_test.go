package auth

import (
	"errors"
	"testing"
)

const (
	testSceneIDIssuer    = "https://id.scene.org"
	testConferenceIssuer = "https://login.conference.example"
)

func federatedSignIn(
	provider, issuer, subject, displayName string,
	allowAccountCreation bool,
	purpose SessionPurpose,
) FederatedSignInInput {
	return FederatedSignInInput{
		Provider: provider, Issuer: issuer, Subject: subject, DisplayName: displayName,
		AllowAccountCreation: allowAccountCreation, Purpose: purpose,
	}
}

func TestFederatedIdentityLinksAndCreatesOnlyDistinctAccounts(t *testing.T) {
	service, administrator := openAccountTestService(t)

	if _, err := service.Federation().LinkFederatedIdentity(
		t.Context(),
		Account{},
		"sceneid",
		testSceneIDIssuer,
		"42",
		"link-without-authentication",
	); !errors.Is(err, ErrInvalidSession) {
		t.Fatalf("unauthenticated link error = %v, want %v", err, ErrInvalidSession)
	}
	linked, err := service.Federation().LinkFederatedIdentity(
		t.Context(),
		administrator,
		"sceneid",
		testSceneIDIssuer,
		"42",
		"link-administrator-sceneid",
	)
	if err != nil {
		t.Fatalf("link SceneID: %v", err)
	}
	if linked.Provider != "sceneid" || linked.Issuer != testSceneIDIssuer ||
		linked.Subject != "42" || linked.Revoked {
		t.Fatalf("linked Federated Identity = %+v", linked)
	}

	session, created, err := service.Federation().FederatedSignIn(
		t.Context(),
		federatedSignIn("sceneid", testSceneIDIssuer, "42", "Changed Display Name", true, CrewSession),
	)
	if err != nil || created || session.Account.ID != administrator.ID ||
		session.Account.Name != administrator.Name {
		t.Fatalf("linked federated sign-in = %+v, created %t, %v", session, created, err)
	}

	first, created, err := service.Federation().FederatedSignIn(
		t.Context(),
		federatedSignIn("conference", testConferenceIssuer, "subject-one", "Same Mutable Profile", true, PublicSession),
	)
	if err != nil || !created {
		t.Fatalf("first federated registration = %+v, created %t, %v", first, created, err)
	}
	if _, crewErr := service.Sessions().Authenticate(RequireCrewSession(t.Context()), first.Token); !errors.Is(crewErr, ErrInvalidSession) {
		t.Fatalf("public session on a Crew route error = %v, want %v", crewErr, ErrInvalidSession)
	}
	second, created, err := service.Federation().FederatedSignIn(
		t.Context(),
		federatedSignIn("conference", testConferenceIssuer, "subject-two", "Same Mutable Profile", true, CrewSession),
	)
	if err != nil || !created {
		t.Fatalf("second federated registration = %+v, created %t, %v", second, created, err)
	}
	if first.Account.ID == second.Account.ID ||
		first.Account.Handle == second.Account.Handle {
		t.Fatalf("distinct subjects merged Accounts: %+v and %+v", first.Account, second.Account)
	}

	if _, _, err = service.Federation().FederatedSignIn(
		t.Context(),
		federatedSignIn("conference", testConferenceIssuer, "creation-disabled", "Ignored", false, CrewSession),
	); !errors.Is(err, ErrRegistrationClosed) {
		t.Fatalf("provider-disabled creation error = %v, want %v", err, ErrRegistrationClosed)
	}
	if err = service.Accounts().SetRegistrationOpen(t.Context(), administrator, false); err != nil {
		t.Fatalf("close Registration Policy: %v", err)
	}
	if _, created, err = service.Federation().FederatedSignIn(
		t.Context(),
		federatedSignIn("conference", testConferenceIssuer, "subject-one", "Later Changed Name", false, CrewSession),
	); err != nil || created {
		t.Fatalf("existing identity while closed = created %t, %v", created, err)
	}
	if _, _, err = service.Federation().FederatedSignIn(
		t.Context(),
		federatedSignIn("conference", testConferenceIssuer, "registration-closed", "Ignored", true, CrewSession),
	); !errors.Is(err, ErrRegistrationClosed) {
		t.Fatalf("closed registration error = %v, want %v", err, ErrRegistrationClosed)
	}
	if err = service.Accounts().DisableAccount(
		t.Context(),
		administrator,
		first.Account.ID,
		"disable-federated-account",
		"access_revoked",
	); err != nil {
		t.Fatalf("disable federated Account: %v", err)
	}
	if _, _, err = service.Federation().FederatedSignIn(
		t.Context(),
		federatedSignIn("conference", testConferenceIssuer, "subject-one", "Ignored", true, CrewSession),
	); !errors.Is(err, ErrAuthenticationFailed) {
		t.Fatalf("disabled federated Account error = %v, want %v", err, ErrAuthenticationFailed)
	}
}

// TestFederatedIdentityKeyIsIssuerAndExactSubject proves that the issuer and
// the exact subject are the identity key: a renamed provider ID keeps its
// identities, a provider that points at another issuer starts a new
// namespace, and a subject is never trimmed.
func TestFederatedIdentityKeyIsIssuerAndExactSubject(t *testing.T) {
	service, _ := openAccountTestService(t)
	// The first value of the test reader repeats the WebAuthn user handle of
	// the bootstrap Administrator. Use it up.
	if _, err := service.random.Read(make([]byte, 1)); err != nil {
		t.Fatalf("advance test random reader: %v", err)
	}
	sign := func(provider, issuer, subject string) Session {
		t.Helper()
		session, _, err := service.Federation().FederatedSignIn(
			t.Context(),
			federatedSignIn(provider, issuer, subject, "Person", true, PublicSession),
		)
		if err != nil {
			t.Fatalf("sign in %s %s %q: %v", provider, issuer, subject, err)
		}
		return session
	}
	original := sign("conference", testConferenceIssuer, "subject")
	renamed := sign("renamed-conference", testConferenceIssuer, "subject")
	if renamed.Account.ID != original.Account.ID {
		t.Fatalf("a renamed provider ID made Account %d, want %d", renamed.Account.ID, original.Account.ID)
	}
	repointed := sign("conference", "https://other.conference.example", "subject")
	if repointed.Account.ID == original.Account.ID {
		t.Fatal("a provider that points at another issuer matched the old identity")
	}
	padded := sign("conference", testConferenceIssuer, " subject")
	if padded.Account.ID == original.Account.ID {
		t.Fatal("a subject with a leading space matched the trimmed subject")
	}
	if original.Account.Handle == repointed.Account.Handle {
		t.Fatal("two issuers gave the same Account Handle")
	}
}

// TestFederatedLinkCommandHashesIssuer proves that a retry of a link command
// with the same ID and another issuer is a conflict, not a replay.
func TestFederatedLinkCommandHashesIssuer(t *testing.T) {
	service, administrator := openAccountTestService(t)
	if _, err := service.Federation().LinkFederatedIdentity(
		t.Context(), administrator, "conference", testConferenceIssuer, "subject", "link-once",
	); err != nil {
		t.Fatalf("link: %v", err)
	}
	_, err := service.Federation().LinkFederatedIdentity(
		t.Context(), administrator, "conference", "https://other.conference.example", "subject", "link-once",
	)
	if !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("link with another issuer and the same command ID error = %v, want %v", err, ErrCommandConflict)
	}
}

func TestFederatedIdentityCanReplacePassword(t *testing.T) {
	service, administrator := openAccountTestService(t)
	linked, err := service.Federation().LinkFederatedIdentity(
		t.Context(),
		administrator,
		"sceneid",
		testSceneIDIssuer,
		"84",
		"link-final-sceneid",
	)
	if err != nil {
		t.Fatalf("link SceneID: %v", err)
	}
	identities, err := service.ListFederatedIdentities(t.Context(), administrator)
	if err != nil || len(identities) != 1 || identities[0] != linked {
		t.Fatalf("Federated Identities = %+v, %v", identities, err)
	}
	if err = service.Credentials().RemovePassword(
		t.Context(),
		administrator,
		"remove-password-after-sceneid",
	); err != nil {
		t.Fatalf("remove password after SceneID link: %v", err)
	}
	session, created, err := service.Federation().FederatedSignIn(
		t.Context(),
		federatedSignIn("sceneid", testSceneIDIssuer, "84", "Ignored", false, CrewSession),
	)
	if err != nil || created || session.Account.ID != administrator.ID {
		t.Fatalf("SceneID after password removal = %+v, created %t, %v", session, created, err)
	}
}

// TestFederatedLinkRefusesAnIdentityOfAnotherAccount proves that a link of
// an issuer subject that belongs to another Account is refused and changes
// nothing.
func TestFederatedLinkRefusesAnIdentityOfAnotherAccount(t *testing.T) {
	service, administrator := openAccountTestService(t)
	// The first value of the test reader repeats the WebAuthn user handle of
	// the bootstrap Administrator. Use it up.
	if _, err := service.random.Read(make([]byte, 1)); err != nil {
		t.Fatalf("advance test random reader: %v", err)
	}
	other, created, err := service.Federation().FederatedSignIn(
		t.Context(),
		federatedSignIn("conference", testConferenceIssuer, "taken", "Other Person", true, PublicSession),
	)
	if err != nil || !created {
		t.Fatalf("create the other Account = created %t, %v", created, err)
	}
	if _, err = service.Federation().LinkFederatedIdentity(
		t.Context(), administrator, "conference", testConferenceIssuer, "taken", "link-taken",
	); !errors.Is(err, ErrAccountExists) {
		t.Fatalf("link of an identity of another Account error = %v, want %v", err, ErrAccountExists)
	}
	session, _, err := service.Federation().FederatedSignIn(
		t.Context(),
		federatedSignIn("conference", testConferenceIssuer, "taken", "Other Person", true, PublicSession),
	)
	if err != nil || session.Account.ID != other.Account.ID {
		t.Fatalf("identity after the refused link signs in Account %d, %v; want %d",
			session.Account.ID, err, other.Account.ID)
	}
}
