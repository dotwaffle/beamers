package auth

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	virtualwebauthn "github.com/descope/virtualwebauthn"
)

// fourByteText returns count copies of a letter that UTF-8 encodes in four
// bytes. A limit that counts bytes refuses it at a quarter of the count.
func fourByteText(count int) string {
	return strings.Repeat("\U00020000", count)
}

// TestAccountTextCountsCharacters proves that an Account handle and display
// name, a Public Profile display name, and a WebAuthn Credential name of 200
// characters reach storage, and that one character more is refused as
// invalid Account details, not as an internal error.
func TestAccountTextCountsCharacters(t *testing.T) {
	service, administrator := openAccountTestService(t)
	const password = "character limit correct horse battery staple"

	registrationRefusals := []struct {
		name                string
		handle, displayName string
	}{
		{name: "handle", handle: fourByteText(201), displayName: "Display Name"},
		{name: "display name", handle: "long-display-name", displayName: fourByteText(201)},
	}
	for _, refusal := range registrationRefusals {
		t.Run("refuse registration "+refusal.name, func(t *testing.T) {
			if _, registerErr := service.Accounts().Register(
				t.Context(), refusal.handle, refusal.displayName, password,
			); !errors.Is(registerErr, ErrInvalidAccountDetails) {
				t.Fatalf("registration with a %s of 201 characters: error = %v, want %v",
					refusal.name, registerErr, ErrInvalidAccountDetails)
			}
		})
	}
	registered, err := service.Accounts().Register(t.Context(), fourByteText(200), fourByteText(200), password)
	if err != nil {
		t.Fatalf("register an Account at every character limit: %v", err)
	}
	if utf8.RuneCountInString(registered.Handle) != 200 || utf8.RuneCountInString(registered.Name) != 200 {
		t.Errorf("registered Account handle and name have %d and %d characters, want 200 each",
			utf8.RuneCountInString(registered.Handle), utf8.RuneCountInString(registered.Name))
	}

	session, err := service.Sessions().SignIn(t.Context(), fourByteText(200), password, CrewSession)
	if err != nil {
		t.Fatalf("sign in the registered Account: %v", err)
	}
	authenticated, err := service.Sessions().Authenticate(t.Context(), session.Token)
	if err != nil {
		t.Fatalf("authenticate the registered Account: %v", err)
	}
	if err = service.Profiles().UpdateProfile(
		t.Context(), authenticated, fourByteText(201), true, nil, "refuse-long-profile-name",
	); !errors.Is(err, ErrInvalidAccountDetails) {
		t.Fatalf("Public Profile display name of 201 characters: error = %v, want %v", err, ErrInvalidAccountDetails)
	}
	if err = service.Profiles().UpdateProfile(
		t.Context(), authenticated, fourByteText(200), true, nil, "publish-profile-at-character-limit",
	); err != nil {
		t.Fatalf("publish a Public Profile at the character limit: %v", err)
	}

	rp := WebAuthnRelyingParty{ID: "beamers.test", Origin: "https://beamers.test", DisplayName: "Beamers"}
	registration, err := service.Credentials().BeginWebAuthnRegistration(t.Context(), administrator, rp)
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
		virtualwebauthn.NewAuthenticator(),
		virtualwebauthn.NewCredential(virtualwebauthn.KeyTypeEC2),
		*options,
	)
	if _, err = service.Credentials().FinishWebAuthnRegistration(
		t.Context(), administrator, rp, registration.CeremonyID, fourByteText(201), []byte(response),
	); !errors.Is(err, ErrInvalidAccountDetails) {
		t.Fatalf("WebAuthn Credential name of 201 characters: error = %v, want %v", err, ErrInvalidAccountDetails)
	}
	credential, err := service.Credentials().FinishWebAuthnRegistration(
		t.Context(), administrator, rp, registration.CeremonyID, fourByteText(200), []byte(response),
	)
	if err != nil {
		t.Fatalf("register a WebAuthn Credential at the character limit: %v", err)
	}
	if utf8.RuneCountInString(credential.Name) != 200 {
		t.Errorf("registered WebAuthn Credential name has %d characters, want 200",
			utf8.RuneCountInString(credential.Name))
	}
}

// TestRecoveryReasonCountsCharacters proves that an Administrator Recovery
// Token accepts an offline verification reason of 1000 four-byte
// characters, and refuses one character more as a missing reason, not as
// an internal error.
func TestRecoveryReasonCountsCharacters(t *testing.T) {
	service, administrator := openAccountTestService(t)
	participant, err := service.Accounts().Register(
		t.Context(), "recovery-participant", "Recovery Participant", "recovery correct horse battery staple",
	)
	if err != nil {
		t.Fatalf("register the recovery participant: %v", err)
	}
	if _, err = service.Recovery().IssueRecoveryToken(
		t.Context(), administrator, participant.ID, fourByteText(1001), "refuse-long-recovery-reason",
	); !errors.Is(err, ErrRecoveryReasonRequired) {
		t.Fatalf("recovery reason of 1001 characters: error = %v, want %v", err, ErrRecoveryReasonRequired)
	}
	token, err := service.Recovery().IssueRecoveryToken(
		t.Context(), administrator, participant.ID, fourByteText(1000), "issue-recovery-at-reason-limit",
	)
	if err != nil {
		t.Fatalf("recovery reason of 1000 characters: %v", err)
	}
	if token.Token == "" {
		t.Error("Recovery Token at the reason limit is empty")
	}
}
