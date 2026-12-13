package auth

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/descope/virtualwebauthn"
)

var proofTestRelyingParty = WebAuthnRelyingParty{
	ID: "beamers.test", Origin: "https://beamers.test", DisplayName: "Beamers",
}

// registerProofTestCredential registers a WebAuthn Credential for an Account
// and returns the authenticator that holds it.
func registerProofTestCredential(
	t *testing.T,
	service *Service,
	account Account,
) (virtualwebauthn.Authenticator, virtualwebauthn.Credential) {
	t.Helper()
	rp := proofTestRelyingParty
	authenticator := virtualwebauthn.NewAuthenticator()
	credential := virtualwebauthn.NewCredential(virtualwebauthn.KeyTypeEC2)
	registration, err := service.Credentials().BeginWebAuthnRegistration(t.Context(), account, rp)
	if err != nil {
		t.Fatalf("begin WebAuthn registration: %v", err)
	}
	optionsJSON, err := json.Marshal(registration.Options)
	if err != nil {
		t.Fatalf("encode WebAuthn registration options: %v", err)
	}
	options, err := virtualwebauthn.ParseAttestationOptions(string(optionsJSON))
	if err != nil {
		t.Fatalf("parse WebAuthn registration options: %v", err)
	}
	response := virtualwebauthn.CreateAttestationResponse(
		virtualwebauthn.RelyingParty{ID: rp.ID, Origin: rp.Origin, Name: rp.DisplayName},
		authenticator, credential, *options,
	)
	if _, err = service.Credentials().FinishWebAuthnRegistration(
		t.Context(), account, rp, registration.CeremonyID, "Security key", []byte(response),
	); err != nil {
		t.Fatalf("finish WebAuthn registration: %v", err)
	}
	authenticator.AddCredential(credential)
	return authenticator, credential
}

// proofTestAssertion answers the options of a WebAuthn ceremony.
func proofTestAssertion(
	t *testing.T,
	authenticator virtualwebauthn.Authenticator,
	credential virtualwebauthn.Credential,
	begun WebAuthnSignIn,
) []byte {
	t.Helper()
	rp := proofTestRelyingParty
	optionsJSON, err := json.Marshal(begun.Options)
	if err != nil {
		t.Fatalf("encode WebAuthn options: %v", err)
	}
	options, err := virtualwebauthn.ParseAssertionOptions(string(optionsJSON))
	if err != nil {
		t.Fatalf("parse WebAuthn options: %v", err)
	}
	return []byte(virtualwebauthn.CreateAssertionResponse(
		virtualwebauthn.RelyingParty{ID: rp.ID, Origin: rp.Origin, Name: rp.DisplayName},
		authenticator, credential, *options,
	))
}

// TestWebAuthnProofIsItsOwnCeremony proves that a WebAuthn proof records a
// proof for its session, action and Account and creates no session, and that
// a proof ceremony and a sign-in ceremony cannot finish as each other.
func TestWebAuthnProofIsItsOwnCeremony(t *testing.T) {
	service, administrator := openHostTestService(t)
	rp := proofTestRelyingParty
	authenticator, credential := registerProofTestCredential(t, service, administrator)
	member, err := service.Accounts().CreateAccount(
		t.Context(), administrator, "Mel Member", "member correct horse battery", "create-member",
	)
	if err != nil {
		t.Fatalf("create Account: %v", err)
	}
	begin := func() WebAuthnSignIn {
		t.Helper()
		begun, beginErr := service.Credentials().BeginWebAuthnProof(
			t.Context(), administrator, proofTestSession, AuthorityGrant, member.ID, rp,
		)
		if beginErr != nil {
			t.Fatalf("begin WebAuthn proof: %v", beginErr)
		}
		return begun
	}

	// A proof ceremony does not finish as a sign-in.
	begun := begin()
	if _, err = service.Credentials().FinishWebAuthnSignIn(
		t.Context(), rp, begun.CeremonyID, proofTestAssertion(t, authenticator, credential, begun), CrewSession); !errors.Is(err, ErrAuthenticationFailed) {
		t.Fatalf("proof ceremony finished as a sign-in: %v", err)
	}
	// A sign-in ceremony does not finish as a proof.
	signIn, err := service.Credentials().BeginWebAuthnSignIn(t.Context(), administrator.Handle, rp)
	if err != nil {
		t.Fatalf("begin WebAuthn sign-in: %v", err)
	}
	if err = service.Credentials().FinishWebAuthnProof(
		t.Context(), administrator, proofTestSession, rp, signIn.CeremonyID,
		proofTestAssertion(t, authenticator, credential, signIn),
	); !errors.Is(err, ErrAuthenticationFailed) {
		t.Fatalf("sign-in ceremony finished as a proof: %v", err)
	}
	// Another session cannot finish the ceremony.
	begun = begin()
	if err = service.Credentials().FinishWebAuthnProof(
		t.Context(), administrator, "another-session-token", rp, begun.CeremonyID,
		proofTestAssertion(t, authenticator, credential, begun),
	); !errors.Is(err, ErrAuthenticationFailed) {
		t.Fatalf("proof finished from another session: %v", err)
	}
	// Another Administrator cannot finish the ceremony.
	other := administrator
	other.ID = member.ID
	begun = begin()
	if err = service.Credentials().FinishWebAuthnProof(
		t.Context(), other, proofTestSession, rp, begun.CeremonyID,
		proofTestAssertion(t, authenticator, credential, begun),
	); !errors.Is(err, ErrAuthenticationFailed) {
		t.Fatalf("proof finished by another Account: %v", err)
	}
	// A wrong assertion records no proof.
	begun = begin()
	stranger := virtualwebauthn.NewCredential(virtualwebauthn.KeyTypeEC2)
	stranger.ID = credential.ID
	if err = service.Credentials().FinishWebAuthnProof(
		t.Context(), administrator, proofTestSession, rp, begun.CeremonyID,
		proofTestAssertion(t, authenticator, stranger, begun),
	); !errors.Is(err, ErrAuthenticationFailed) {
		t.Fatalf("proof with a key that is not registered: %v", err)
	}
	if service.Proofs().HasFreshProof(proofTestSession, AuthorityGrant, member.ID) {
		t.Fatal("a failed ceremony recorded a proof")
	}

	begun = begin()
	if err = service.Credentials().FinishWebAuthnProof(
		t.Context(), administrator, proofTestSession, rp, begun.CeremonyID,
		proofTestAssertion(t, authenticator, credential, begun),
	); err != nil {
		t.Fatalf("finish WebAuthn proof: %v", err)
	}
	if !service.Proofs().HasFreshProof(proofTestSession, AuthorityGrant, member.ID) ||
		service.Proofs().HasFreshProof(proofTestSession, AuthorityRevoke, member.ID) {
		t.Fatal("the ceremony did not record exactly the proof that it was started for")
	}
	if err = service.Administrators().GrantAdministrator(
		t.Context(), administrator, proofTestSession, member.ID, "grant-with-key",
	); err != nil {
		t.Fatalf("grant with a WebAuthn proof: %v", err)
	}

	// A member cannot start a proof.
	if _, err = service.Credentials().BeginWebAuthnProof(
		t.Context(), Account{ID: member.ID, Handle: member.Handle}, proofTestSession, AuthorityGrant, member.ID, rp,
	); !errors.Is(err, ErrAdministratorRequired) {
		t.Fatalf("proof by a non-Administrator error = %v, want %v", err, ErrAdministratorRequired)
	}
}

// TestFreshProofsHaveABoundedMemory proves that the service keeps at most
// maxProofs proofs, and that a new proof replaces the one that expires first.
func TestFreshProofsHaveABoundedMemory(t *testing.T) {
	service, _ := openHostTestService(t)
	start := service.now()
	for accountID := range maxProofs + 1 {
		// Each proof is recorded one millisecond after the one before it.
		service.now = func() time.Time { return start.Add(time.Duration(accountID) * time.Millisecond) }
		service.recordProof(newProofKey(proofTestSession, AuthorityGrant, accountID+1))
	}
	service.proofMu.Lock()
	held := len(service.proofs)
	service.proofMu.Unlock()
	if held != maxProofs {
		t.Fatalf("proofs held = %d, want %d", held, maxProofs)
	}
	if service.Proofs().HasFreshProof(proofTestSession, AuthorityGrant, 1) ||
		!service.Proofs().HasFreshProof(proofTestSession, AuthorityGrant, maxProofs+1) {
		t.Fatal("the proof that expires first was not the one replaced")
	}
}
