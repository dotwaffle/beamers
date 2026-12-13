package auth

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"testing"

	virtualwebauthn "github.com/descope/virtualwebauthn"
)

func TestWebAuthnCeremoniesHaveABoundedMemory(t *testing.T) {
	service, account := openAccountTestService(t)
	service.random = rand.Reader
	rp := WebAuthnRelyingParty{
		ID: "beamers.test", Origin: "https://beamers.test", DisplayName: "Beamers",
	}

	for range maxWebAuthnCeremonies + 1 {
		if _, err := service.Credentials().BeginWebAuthnRegistration(t.Context(), account, rp); err != nil {
			t.Fatalf("fill WebAuthn ceremony limit: %v", err)
		}
	}
	if len(service.webAuthnCeremonies) != maxWebAuthnCeremonies {
		t.Fatalf(
			"WebAuthn ceremonies = %d, want %d",
			len(service.webAuthnCeremonies),
			maxWebAuthnCeremonies,
		)
	}
}

func TestWebAuthnRejectsIPAddressRelyingParty(t *testing.T) {
	service, account := openAccountTestService(t)
	_, err := service.Credentials().BeginWebAuthnRegistration(
		t.Context(),
		account,
		WebAuthnRelyingParty{
			ID: "127.0.0.1", Origin: "http://127.0.0.1", DisplayName: "Beamers",
		},
	)
	if !errors.Is(err, ErrInvalidAccountDetails) {
		t.Fatalf("IP-address Relying Party error = %v, want %v", err, ErrInvalidAccountDetails)
	}
}

// TestRevokeUnknownWebAuthnCredentialAgreesFreshAndReplayed pins the one
// rejection code auth classifies from a storage sentinel but reports to
// callers as its own error. The Crew-facing handler distinguishes a missing
// Credential by auth.ErrInvalidSession, so both the fresh application and a
// replayed receipt must surface that, not the storage sentinel underneath.
func TestRevokeUnknownWebAuthnCredentialAgreesFreshAndReplayed(t *testing.T) {
	service, account := openAccountTestService(t)

	err := service.Credentials().RevokeWebAuthnCredential(t.Context(), account, 4321, "revoke-unknown-webauthn")
	if !errors.Is(err, ErrInvalidSession) {
		t.Fatalf("fresh revoke unknown WebAuthn Credential error = %v, want %v", err, ErrInvalidSession)
	}
	replayErr := service.Credentials().RevokeWebAuthnCredential(
		t.Context(), account, 4321, "revoke-unknown-webauthn",
	)
	if !errors.Is(replayErr, ErrInvalidSession) {
		t.Fatalf("replayed revoke error = %v, want %v", replayErr, ErrInvalidSession)
	}
}

func TestWebAuthnCredentialLifecycleSurvivesRestart(t *testing.T) {
	service, account := openAccountTestService(t)
	service.random = new(incrementingRandomReader)
	rp := WebAuthnRelyingParty{
		ID: "beamers.test", Origin: "https://beamers.test", DisplayName: "Beamers",
	}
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
		virtualwebauthn.RelyingParty{
			ID: rp.ID, Origin: rp.Origin, Name: rp.DisplayName,
		},
		authenticator,
		credential,
		*options,
	)
	registered, err := service.Credentials().FinishWebAuthnRegistration(
		t.Context(),
		account,
		rp,
		registration.CeremonyID,
		"Laptop passkey",
		[]byte(response),
	)
	if err != nil {
		t.Fatalf("finish WebAuthn registration: %v", err)
	}
	if registered.Name != "Laptop passkey" || registered.Revoked {
		t.Fatalf("registered WebAuthn Credential = %+v", registered)
	}
	var formatted bytes.Buffer
	if err = json.Indent(&formatted, []byte(response), "", "  "); err != nil {
		t.Fatalf("reformat WebAuthn registration response: %v", err)
	}
	replayed, err := service.Credentials().FinishWebAuthnRegistration(
		t.Context(),
		account,
		rp,
		registration.CeremonyID,
		"Laptop passkey",
		formatted.Bytes(),
	)
	if err != nil || replayed.ID != registered.ID {
		t.Fatalf("retry WebAuthn registration = %+v, %v", replayed, err)
	}
	authenticator.AddCredential(credential)

	if err = service.Credentials().RemovePassword(t.Context(), account, "remove-password"); err != nil {
		t.Fatalf("remove password after WebAuthn registration: %v", err)
	}
	if err = service.Credentials().RemovePassword(t.Context(), account, "remove-password"); err != nil {
		t.Fatalf("retry password removal: %v", err)
	}
	if _, signInErr := service.Sessions().SignIn(
		t.Context(),
		account.Handle,
		"administrator password", CrewSession); !errors.Is(signInErr, ErrAuthenticationFailed) {
		t.Fatalf("removed password sign-in error = %v", signInErr)
	}

	restarted, err := New(service.storage, Config{
		Now:              service.now,
		Random:           new(incrementingRandomReader),
		BootstrapTTL:     service.bootstrapTTL,
		RecoveryTokenTTL: service.recoveryTokenTTL,
		SessionTTL:       service.sessionTTL,
	})
	if err != nil {
		t.Fatalf("restart authentication service: %v", err)
	}
	signIn, err := restarted.Credentials().BeginWebAuthnSignIn(t.Context(), account.Handle, rp)
	if err != nil {
		t.Fatalf("begin WebAuthn sign-in after restart: %v", err)
	}
	assertionJSON, err := json.Marshal(signIn.Options)
	if err != nil {
		t.Fatalf("encode WebAuthn sign-in options: %v", err)
	}
	assertion, err := virtualwebauthn.ParseAssertionOptions(string(assertionJSON))
	if err != nil {
		t.Fatalf("parse WebAuthn sign-in options: %v", err)
	}
	assertionResponse := virtualwebauthn.CreateAssertionResponse(
		virtualwebauthn.RelyingParty{
			ID: rp.ID, Origin: rp.Origin, Name: rp.DisplayName,
		},
		authenticator,
		credential,
		*assertion,
	)
	session, err := restarted.Credentials().FinishWebAuthnSignIn(
		t.Context(),
		rp,
		signIn.CeremonyID,
		[]byte(assertionResponse), PublicSession)

	if err != nil {
		t.Fatalf("finish WebAuthn sign-in after restart: %v", err)
	}
	if _, crewErr := restarted.Sessions().Authenticate(RequireCrewSession(t.Context()), session.Token); !errors.Is(crewErr, ErrInvalidSession) {
		t.Fatalf("public session on a Crew route error = %v, want %v", crewErr, ErrInvalidSession)
	}
	if session.Account.ID != account.ID || session.Token == "" {
		t.Fatalf("WebAuthn Account session = %+v", session)
	}
	if authenticated, authErr := restarted.Sessions().Authenticate(
		t.Context(),
		session.Token,
	); authErr != nil || authenticated.ID != account.ID {
		t.Fatalf("authenticate WebAuthn session = %+v, %v", authenticated, authErr)
	}

	if err = restarted.Credentials().RevokeWebAuthnCredential(
		t.Context(),
		account,
		registered.ID,
		"revoke-final-webauthn",
	); !errors.Is(err, ErrFinalCredential) {
		t.Fatalf("revoke final WebAuthn Credential error = %v, want %v", err, ErrFinalCredential)
	}
	audits, err := restarted.Accounts().ListAuditEntries(t.Context(), account)
	if err != nil {
		t.Fatalf("list WebAuthn Audit Entries: %v", err)
	}
	found := map[string]AuditEntry{}
	for _, entry := range audits {
		if entry.Action == "RegisterWebAuthnCredential" ||
			entry.Action == "RemovePasswordCredential" ||
			entry.Action == "RevokeWebAuthnCredential" {
			found[entry.Action] = entry
		}
	}
	for _, action := range []string{
		"RegisterWebAuthnCredential",
		"RemovePasswordCredential",
		"RevokeWebAuthnCredential",
	} {
		entry, ok := found[action]
		if !ok || entry.TargetType != "Credential" ||
			entry.TargetID == "" || entry.TargetID == "0" || entry.TargetID == "unidentified" {
			t.Errorf("%s Audit Entry = %+v", action, entry)
		}
	}
}

func TestWebAuthnRegistrationFailsClosedForInvalidCeremonies(t *testing.T) {
	service, account := openAccountTestService(t)
	service.random = new(incrementingRandomReader)
	rp := WebAuthnRelyingParty{
		ID: "beamers.test", Origin: "https://beamers.test", DisplayName: "Beamers",
	}
	authenticator := virtualwebauthn.NewAuthenticator()

	for _, test := range []struct {
		name     string
		response func(virtualwebauthn.AttestationOptions) string
	}{
		{
			name: "origin",
			response: func(options virtualwebauthn.AttestationOptions) string {
				return virtualwebauthn.CreateAttestationResponse(
					virtualwebauthn.RelyingParty{
						ID: rp.ID, Origin: "https://attacker.test", Name: rp.DisplayName,
					},
					authenticator,
					virtualwebauthn.NewCredential(virtualwebauthn.KeyTypeEC2),
					options,
				)
			},
		},
		{
			name: "challenge",
			response: func(options virtualwebauthn.AttestationOptions) string {
				options.Challenge = []byte("wrong challenge")
				return virtualwebauthn.CreateAttestationResponse(
					virtualwebauthn.RelyingParty{
						ID: rp.ID, Origin: rp.Origin, Name: rp.DisplayName,
					},
					authenticator,
					virtualwebauthn.NewCredential(virtualwebauthn.KeyTypeEC2),
					options,
				)
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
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
			_, err = service.Credentials().FinishWebAuthnRegistration(
				t.Context(),
				account,
				rp,
				registration.CeremonyID,
				"Invalid authenticator",
				[]byte(test.response(*options)),
			)
			if !errors.Is(err, ErrAuthenticationFailed) {
				t.Fatalf("invalid %s error = %v, want %v", test.name, err, ErrAuthenticationFailed)
			}
		})
	}
}
