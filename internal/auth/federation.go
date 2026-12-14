package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"

	"github.com/dotwaffle/beamers/internal/authz"
	"github.com/dotwaffle/beamers/internal/command"
	"github.com/dotwaffle/beamers/internal/store"
	"github.com/dotwaffle/beamers/internal/systemactor"
)

// FederatedIdentity is one Account-owned provider Credential. Issuer and
// Subject are its identity key. Provider is the configured provider ID that
// recorded it, and no decision reads it.
type FederatedIdentity struct {
	ID       int
	Provider string
	Issuer   string
	Subject  string
	Revoked  bool
}

// LinkFederatedIdentity attaches a verified issuer subject to an
// authenticated Account. The provider ID is metadata of a new link.
func (view FederationService) LinkFederatedIdentity(
	ctx context.Context,
	actor Account,
	provider string,
	issuer string,
	subject string,
	commandID string,
) (FederatedIdentity, error) {
	if actor.CrewAuthorityWithheld {
		return FederatedIdentity{}, ErrCrewSessionRequired
	}
	if view.s.storageDegraded() {
		return FederatedIdentity{}, ErrStorageDegraded
	}
	if actor.ID <= 0 {
		return FederatedIdentity{}, ErrInvalidSession
	}
	if validateFederatedIdentity(provider, issuer, subject) != nil ||
		command.ValidateID(commandID) != nil {
		return FederatedIdentity{}, ErrInvalidAccountDetails
	}
	now := view.s.now().UTC()
	type linkOutcome struct {
		ID        int    `json:"id"`
		AccountID int    `json:"account_id"`
		Provider  string `json:"provider"`
	}
	ctx = actor.Context(ctx)
	result, err := command.Execute(ctx, command.Plan[FederatedIdentity]{
		Storage:       view.s.storage,
		Authorization: command.Authorization{Facts: authz.Installation(), Refusals: accountRejections},
		Identity: store.CommandIdentity{
			ActorAccountID: actor.ID,
			CommandID:      commandID,
			PayloadHash:    command.PayloadHash(issuer, subject),
			Action:         "LinkFederatedIdentity",
			TargetType:     "Credential",
			TargetID:       "unidentified",
			Now:            now,
		},
		Replay: func(outcome string) (FederatedIdentity, error) {
			var original linkOutcome
			if decodeErr := store.DecodeCommandReceipt(outcome, &original); decodeErr != nil {
				return FederatedIdentity{}, restoreRejected(decodeErr)
			}
			return FederatedIdentity{
				ID: original.ID, Provider: original.Provider, Issuer: issuer, Subject: subject,
			}, nil
		},
		Apply: func(transaction *store.CommandTx) (
			command.Execution[FederatedIdentity],
			error,
		) {
			linked, linkErr := transaction.Access().LinkFederatedIdentity(
				actor.Context(ctx),
				actor.ID,
				provider,
				issuer,
				subject,
				now,
			)
			if errors.Is(linkErr, store.ErrAccountExists) {
				return accountRejectionExecution[FederatedIdentity](ErrAccountExists), nil
			}
			if linkErr != nil {
				return command.Execution[FederatedIdentity]{}, linkErr
			}
			encoded, encodeErr := json.Marshal(linkOutcome{
				ID: linked.ID, AccountID: linked.AccountID, Provider: linked.Provider,
			})
			if encodeErr != nil {
				return command.Execution[FederatedIdentity]{}, errors.New(
					"encode Federated Identity link outcome",
				)
			}
			return command.Success(
				federatedIdentity(linked),
				string(encoded),
			).WithTargetID(strconv.Itoa(linked.ID)), nil
		},
	})
	return result, err
}

// ListFederatedIdentities returns Account-visible provider Credential metadata.
func (service *Service) ListFederatedIdentities(
	ctx context.Context,
	actor Account,
) ([]FederatedIdentity, error) {
	if actor.ID <= 0 {
		return nil, ErrInvalidSession
	}
	found, err := service.storage.Access().ListFederatedIdentities(actor.Context(ctx), actor.ID)
	if err != nil {
		return nil, err
	}
	result := make([]FederatedIdentity, 0, len(found))
	for _, identity := range found {
		result = append(result, federatedIdentity(identity))
	}
	return result, nil
}

// FederatedSignInInput is one verified identity that signs in.
type FederatedSignInInput struct {
	// Provider is the configured provider ID. It is metadata of a new
	// identity and the prefix of a new Account Handle.
	Provider string
	// Issuer and Subject are the identity key.
	Issuer  string
	Subject string
	// DisplayName is used only when the sign-in creates an Account.
	DisplayName          string
	AllowAccountCreation bool
	Purpose              SessionPurpose
}

// FederatedSignIn signs in an issuer subject or creates its distinct Account.
func (view FederationService) FederatedSignIn(
	ctx context.Context,
	input FederatedSignInInput,
) (Session, bool, error) {
	if view.s.storageDegraded() {
		return Session{}, false, ErrStorageDegraded
	}
	if validateFederatedIdentity(input.Provider, input.Issuer, input.Subject) != nil {
		return Session{}, false, ErrAuthenticationFailed
	}
	displayName, err := normalizeDisplayName(input.DisplayName)
	if err != nil {
		displayName = "Federated Account"
	}
	handle := federatedHandle(input.Provider, input.Issuer, input.Subject)
	userHandle, err := view.s.newWebAuthnUserHandle()
	if err != nil {
		return Session{}, false, err
	}
	token, err := view.s.newToken()
	if err != nil {
		return Session{}, false, err
	}
	now := view.s.now().UTC()
	expiresAt := now.Add(view.s.sessionTTL)
	// Read the revocation count before storage. See cacheIssuedSession.
	revocations := view.s.sessionRevocationCount()
	found, revoked, created, err := view.s.storage.Access().CreateFederatedSession(
		systemactor.NewContext(ctx, systemactor.PublicVisitor),
		store.FederatedSessionParams{
			Provider: input.Provider, Issuer: input.Issuer, Subject: input.Subject,
			Name: displayName, NormalizedName: handle, WebAuthnUserHandle: userHandle,
			AllowAccountCreation: input.AllowAccountCreation,
			SessionHash:          tokenDigest(token), SessionCrew: input.Purpose == CrewSession,
			Now: now, SessionExpiry: expiresAt,
		},
	)
	if errors.Is(err, store.ErrInvalidSession) {
		return Session{}, false, ErrAuthenticationFailed
	}
	if err != nil {
		return Session{}, false, err
	}
	session := newSession(token, expiresAt, found, input.Purpose)
	view.s.cacheIssuedSession(issuedSession{
		session: session, now: now, evicted: revoked, revocations: revocations,
	})
	return session, created, nil
}

// maxFederatedIssuerBytes and maxFederatedSubjectBytes are the storage
// limits of an identity key.
const (
	maxFederatedIssuerBytes  = 2048
	maxFederatedSubjectBytes = 1024
)

// validateFederatedIdentity checks the limits of an identity. It changes no
// value: a subject is kept exactly as the adapter gives it.
func validateFederatedIdentity(provider, issuer, subject string) error {
	if provider == "" || len(provider) > 64 ||
		issuer == "" || len(issuer) > maxFederatedIssuerBytes ||
		subject == "" || len(subject) > maxFederatedSubjectBytes {
		return ErrInvalidAccountDetails
	}
	for index, char := range provider {
		if char >= 'a' && char <= 'z' || char >= '0' && char <= '9' ||
			char == '-' && index > 0 && index < len(provider)-1 {
			continue
		}
		return ErrInvalidAccountDetails
	}
	return nil
}

// federatedHandle derives the Account Handle of a new federated Account. The
// digest covers the identity key; the provider ID is a readable prefix.
func federatedHandle(provider, issuer, subject string) string {
	sum := sha256.Sum256([]byte(issuer + "\x00" + subject))
	return provider + "-" + hex.EncodeToString(sum[:])
}

func federatedIdentity(found store.FederatedIdentity) FederatedIdentity {
	return FederatedIdentity{
		ID: found.ID, Provider: found.Provider, Issuer: found.Issuer, Subject: found.Subject,
		Revoked: found.RevokedAt != nil,
	}
}
