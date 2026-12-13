package auth

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/dotwaffle/beamers/internal/authz"
	"github.com/dotwaffle/beamers/internal/command"
	"github.com/dotwaffle/beamers/internal/store"
	"github.com/dotwaffle/beamers/internal/systemactor"
)

// hostSetupTokenTTL is the life of a Host Setup Token. ADR 0066 fixes it.
const hostSetupTokenTTL = 15 * time.Minute

var (
	// ErrAdministratorAccountNotFound means no enabled Account matches the
	// target of a change of Administrator authority or of a host recovery.
	ErrAdministratorAccountNotFound = store.ErrAdministratorAccountNotFound
	// ErrAdministratorUnchanged means the Account already has the requested
	// Administrator authority.
	ErrAdministratorUnchanged = store.ErrAdministratorUnchanged
	// ErrInvalidHostSetupToken means a Host Setup Token cannot be redeemed.
	ErrInvalidHostSetupToken = store.ErrInvalidHostSetupToken
	// ErrHostCommandAlreadyApplied means a retry of a host command cannot
	// show its result again, because the result held a secret.
	ErrHostCommandAlreadyApplied = errors.New("host command was already applied")
)

// HostActor describes the holder of host authority that runs a host command.
// The caller must verify host authority before it builds one.
type HostActor struct {
	// User names the operating-system user, for the Audit Entry.
	User string
}

func (host HostActor) note(handle string) string {
	return "host user: " + host.User + ", account: " + handle
}

// HostSetupToken is the result of a host recovery. Token is shown once to the
// terminal that ran the command and is stored only as a digest.
type HostSetupToken struct {
	Token     string
	ExpiresAt time.Time
	Account   Account
	Created   bool
}

type hostOutcome struct {
	AccountID int  `json:"account_id"`
	Created   bool `json:"created,omitempty"`
}

// hostReplayError returns the error for a retry of a command whose result
// cannot be shown again: the recorded rejection, or
// ErrHostCommandAlreadyApplied.
func hostReplayError(outcome string) error {
	var original hostOutcome
	if decodeErr := store.DecodeCommandReceipt(outcome, &original); decodeErr != nil {
		return restoreRejected(decodeErr)
	}
	return ErrHostCommandAlreadyApplied
}

func hostSuccess[T any](value T, outcome hostOutcome, details store.AuditDetails) (command.Execution[T], error) {
	encoded, err := json.Marshal(outcome)
	if err != nil {
		return command.Execution[T]{}, errors.New("encode host command outcome")
	}
	return command.Success(value, string(encoded)).
		WithAudit(details).
		WithTargetID(strconv.Itoa(outcome.AccountID)), nil
}

// GrantAdministratorAsHost gives Administrator authority to the enabled
// Account with this handle, for the holder of host authority. It revokes the
// sessions of that Account.
func (view AdministratorsService) GrantAdministratorAsHost(
	ctx context.Context,
	host HostActor,
	handle string,
	commandID string,
) (Account, error) {
	if view.s.storageDegraded() {
		return Account{}, ErrStorageDegraded
	}
	normalizedName, _, err := normalizeAccountName(handle)
	if err != nil {
		return Account{}, err
	}
	if err = command.ValidateID(commandID); err != nil {
		return Account{}, ErrInvalidAccountDetails
	}
	ctx = systemactor.NewContext(ctx, systemactor.HostMaintenance)
	// The transaction finds the target Account, so TargetID starts as "0".
	identity := store.CommandIdentity{
		Actor:       store.CommandActorHost,
		HostUser:    host.User,
		CommandID:   commandID,
		PayloadHash: command.PayloadHash(normalizedName),
		Action:      "HostGrantAdministrator",
		TargetType:  "Account",
		TargetID:    "0",
		Now:         view.s.now().UTC(),
	}
	details := store.AuditDetails{Note: host.note(normalizedName)}
	granted, err := command.Execute(ctx, command.Plan[Account]{
		Storage:       view.s.storage,
		Identity:      identity,
		Authorization: command.Authorization{Facts: authz.Installation(), Refusals: accountRejections},
		Replay: func(outcome string) (Account, error) {
			return Account{}, hostReplayError(outcome)
		},
		Apply: func(transaction *store.CommandTx) (command.Execution[Account], error) {
			accountID, findErr := transaction.Access().FindEnabledAccountID(ctx, normalizedName)
			if errors.Is(findErr, ErrAdministratorAccountNotFound) {
				return accountRejectionExecution[Account](findErr).WithAudit(details), nil
			}
			if findErr != nil {
				return command.Execution[Account]{}, findErr
			}
			updated, setErr := transaction.Access().SetAdministrator(ctx, accountID, true, identity.Now)
			if errors.Is(setErr, ErrAdministratorUnchanged) {
				return accountRejectionExecution[Account](setErr).
					WithAudit(details).WithTargetID(strconv.Itoa(accountID)), nil
			}
			if setErr != nil {
				return command.Execution[Account]{}, setErr
			}
			return hostSuccess(account(updated), hostOutcome{AccountID: updated.ID}, details)
		},
	})
	if err != nil {
		return Account{}, err
	}
	view.s.forgetAccountSessions(granted.ID)
	return granted, nil
}

// RecoverAsHost issues a Host Setup Token for the enabled Account with this
// handle, for the holder of host authority. With create, it first creates an
// Administrator Account with this handle. It never sets a password.
func (view RecoveryService) RecoverAsHost(
	ctx context.Context,
	host HostActor,
	handle string,
	create bool,
	commandID string,
) (HostSetupToken, error) {
	if view.s.storageDegraded() {
		return HostSetupToken{}, ErrStorageDegraded
	}
	normalizedName, displayName, err := normalizeAccountName(handle)
	if err != nil {
		return HostSetupToken{}, err
	}
	if err = command.ValidateID(commandID); err != nil {
		return HostSetupToken{}, ErrInvalidAccountDetails
	}
	token, err := view.s.newToken()
	if err != nil {
		return HostSetupToken{}, err
	}
	userHandle, err := view.s.newWebAuthnUserHandle()
	if err != nil {
		return HostSetupToken{}, err
	}
	ctx = systemactor.NewContext(ctx, systemactor.HostMaintenance)
	// The transaction finds or creates the target Account, so TargetID starts
	// as "0".
	identity := store.CommandIdentity{
		Actor:       store.CommandActorHost,
		HostUser:    host.User,
		CommandID:   commandID,
		PayloadHash: command.PayloadHash(normalizedName, strconv.FormatBool(create)),
		Action:      "HostRecoverAccount",
		TargetType:  "Account",
		TargetID:    "0",
		Now:         view.s.now().UTC(),
	}
	expiresAt := identity.Now.Add(hostSetupTokenTTL)
	details := store.AuditDetails{Note: host.note(normalizedName)}
	issued, err := command.Execute(ctx, command.Plan[HostSetupToken]{
		Storage:       view.s.storage,
		Identity:      identity,
		Authorization: command.Authorization{Facts: authz.Installation(), Refusals: accountRejections},
		Replay: func(outcome string) (HostSetupToken, error) {
			return HostSetupToken{}, hostReplayError(outcome)
		},
		Apply: func(transaction *store.CommandTx) (command.Execution[HostSetupToken], error) {
			target, targetErr := hostRecoveryTarget(ctx, transaction, store.HostAdministratorParams{
				Name: displayName, NormalizedName: normalizedName,
				WebAuthnUserHandle: userHandle, Now: identity.Now,
			}, create)
			if errors.Is(targetErr, ErrAdministratorAccountNotFound) ||
				errors.Is(targetErr, ErrAccountExists) {
				return accountRejectionExecution[HostSetupToken](targetErr).WithAudit(details), nil
			}
			if targetErr != nil {
				return command.Execution[HostSetupToken]{}, targetErr
			}
			if issueErr := transaction.Access().IssueHostSetupToken(ctx, store.HostSetupTokenParams{
				AccountID: target.ID, TokenHash: tokenDigest(token),
				Now: identity.Now, ExpiresAt: expiresAt,
			}); issueErr != nil {
				return command.Execution[HostSetupToken]{}, issueErr
			}
			return hostSuccess(
				HostSetupToken{Token: token, ExpiresAt: expiresAt, Account: target, Created: create},
				hostOutcome{AccountID: target.ID, Created: create},
				details,
			)
		},
	})
	if err != nil {
		return HostSetupToken{}, err
	}
	return issued, nil
}

// hostRecoveryTarget returns the Account that a host recovery names. With
// create it makes the Administrator Account, and refuses a name that exists.
func hostRecoveryTarget(
	ctx context.Context,
	transaction *store.CommandTx,
	params store.HostAdministratorParams,
	create bool,
) (Account, error) {
	if create {
		created, err := transaction.Access().CreateHostAdministrator(ctx, params)
		if err != nil {
			return Account{}, err
		}
		return account(created), nil
	}
	accountID, err := transaction.Access().FindEnabledAccountID(ctx, params.NormalizedName)
	if err != nil {
		return Account{}, err
	}
	return Account{ID: accountID, Handle: params.NormalizedName, Name: params.Name}, nil
}

// RedeemHostSetupToken consumes a Host Setup Token, replaces the credentials
// of its Account with this password, revokes the sessions of the Account, and
// returns a new session.
func (view RecoveryService) RedeemHostSetupToken(
	ctx context.Context,
	token string,
	password string,
	commandID string,
	purpose SessionPurpose,
) (Session, error) {
	if view.s.storageDegraded() {
		return Session{}, ErrStorageDegraded
	}
	if !validToken(token) {
		return Session{}, ErrInvalidHostSetupToken
	}
	if err := command.ValidateID(commandID); err != nil {
		return Session{}, ErrInvalidAccountDetails
	}
	if !view.s.validPassword(password) {
		return Session{}, ErrInvalidAccountDetails
	}
	passwordHash, err := view.s.hashPassword(password)
	if err != nil {
		return Session{}, err
	}
	sessionToken, err := view.s.newToken()
	if err != nil {
		return Session{}, err
	}
	now := view.s.now().UTC()
	// Read the revocation count before storage. See cacheIssuedSession.
	revocations := view.s.sessionRevocationCount()
	// The session expiry is set when the token is consumed.
	var expiresAt time.Time
	tokenHash := tokenDigest(token)
	ctx = systemactor.NewContext(ctx, systemactor.PublicVisitor)
	// A known token names its Account even when it is used or expired, so the
	// command can record the refusal. An unknown token names no Account.
	target, err := view.s.storage.Access().FindHostSetupTarget(ctx, tokenHash)
	if err != nil {
		return Session{}, err
	}
	ctx = account(target).Context(ctx)
	redeemed, err := command.Execute(ctx, command.Plan[store.AccountCredential]{
		Storage:       view.s.storage,
		Authorization: command.Authorization{Facts: authz.Installation(), Refusals: accountRejections},
		Identity: store.CommandIdentity{
			ActorAccountID: target.ID,
			CommandID:      commandID,
			PayloadHash:    command.PayloadHash(tokenHash),
			Action:         "RedeemHostSetupToken",
			TargetType:     "Account",
			TargetID:       strconv.Itoa(target.ID),
			Now:            now,
		},
		Replay: func(outcome string) (store.AccountCredential, error) {
			return store.AccountCredential{}, hostReplayError(outcome)
		},
		Apply: func(transaction *store.CommandTx) (command.Execution[store.AccountCredential], error) {
			// The command can wait for the writer, so read the clock again:
			// the token must be unexpired when it is consumed.
			consumedAt := view.s.now().UTC()
			expiresAt = consumedAt.Add(view.s.sessionTTL)
			updated, redeemErr := transaction.Access().RedeemHostSetupToken(ctx, store.RedeemHostSetupParams{
				AccountID: target.ID, TokenHash: tokenHash, PasswordHash: passwordHash,
				SessionHash: tokenDigest(sessionToken), SessionCrew: purpose == CrewSession,
				Now:           consumedAt,
				SessionExpiry: expiresAt,
			})
			if errors.Is(redeemErr, ErrInvalidHostSetupToken) {
				return accountRejectionExecution[store.AccountCredential](redeemErr), nil
			}
			if redeemErr != nil {
				return command.Execution[store.AccountCredential]{}, redeemErr
			}
			return hostSuccess(updated, hostOutcome{AccountID: updated.ID}, store.AuditDetails{})
		},
	})
	if err != nil {
		return Session{}, err
	}
	session := newSession(sessionToken, expiresAt, redeemed, purpose)
	view.s.cacheIssuedSession(issuedSession{
		session: session, now: now, replacesAccount: true, revocations: revocations,
	})
	return session, nil
}

// GrantAdministrator gives Administrator authority to an enabled Account, for
// an Administrator who holds a fresh proof for this action, this Account and
// this session. It revokes the sessions of that Account.
func (view AdministratorsService) GrantAdministrator(
	ctx context.Context,
	actor Account,
	sessionToken string,
	accountID int,
	commandID string,
) error {
	proof := newProofKey(sessionToken, AuthorityGrant, accountID)
	return view.s.setAdministrator(ctx, actor, proof, store.CommandIdentity{
		ActorAccountID: actor.ID,
		CommandID:      commandID,
		PayloadHash:    command.PayloadHash(strconv.Itoa(accountID)),
		Action:         "GrantAdministrator",
		TargetType:     "Account",
		TargetID:       strconv.Itoa(accountID),
		Now:            view.s.now().UTC(),
	})
}

// RevokeAdministrator removes Administrator authority from an enabled Account,
// for an Administrator. It refuses to revoke the last usable Administrator,
// and it revokes the sessions of that Account.
func (view AdministratorsService) RevokeAdministrator(
	ctx context.Context,
	actor Account,
	sessionToken string,
	accountID int,
	commandID string,
) error {
	proof := newProofKey(sessionToken, AuthorityRevoke, accountID)
	return view.s.setAdministrator(ctx, actor, proof, store.CommandIdentity{
		ActorAccountID: actor.ID,
		CommandID:      commandID,
		PayloadHash:    command.PayloadHash(strconv.Itoa(accountID)),
		Action:         "RevokeAdministrator",
		TargetType:     "Account",
		TargetID:       strconv.Itoa(accountID),
		Now:            view.s.now().UTC(),
	})
}

func (service *Service) setAdministrator(
	ctx context.Context,
	actor Account,
	proof proofKey,
	identity store.CommandIdentity,
) error {
	administrator := proof.change == AuthorityGrant
	if service.storageDegraded() {
		return ErrStorageDegraded
	}
	if err := command.ValidateID(identity.CommandID); err != nil {
		return ErrInvalidAccountDetails
	}
	accountID, err := strconv.Atoi(identity.TargetID)
	if err != nil {
		return ErrInvalidAccountDetails
	}
	ctx = actor.Context(ctx)
	_, err = command.Execute(ctx, command.Plan[struct{}]{
		Storage:       service.storage,
		Identity:      identity,
		Authorization: command.Authorization{Facts: authz.Installation(), Refusals: accountRejections},
		Replay: func(outcome string) (struct{}, error) {
			var original hostOutcome
			if decodeErr := store.DecodeCommandReceipt(outcome, &original); decodeErr != nil {
				return struct{}{}, restoreRejected(decodeErr)
			}
			return struct{}{}, nil
		},
		Apply: func(transaction *store.CommandTx) (command.Execution[struct{}], error) {
			setErr := transaction.Access().RequireAdministrator(ctx, actor.ID)
			// The proof is consumed here, after the receipt lookup: a retry
			// of an applied command needs no new proof, and a command without
			// a proof is recorded as a refusal.
			if setErr == nil && !service.takeProof(proof) {
				setErr = ErrFreshProofRequired
			}
			if setErr == nil {
				_, setErr = transaction.Access().SetAdministrator(ctx, accountID, administrator, identity.Now)
			}
			if errors.Is(setErr, ErrAdministratorRequired) ||
				errors.Is(setErr, ErrFreshProofRequired) ||
				errors.Is(setErr, ErrAdministratorAccountNotFound) ||
				errors.Is(setErr, ErrAdministratorUnchanged) ||
				errors.Is(setErr, ErrLastAdministrator) {
				return accountRejectionExecution[struct{}](setErr), nil
			}
			if setErr != nil {
				return command.Execution[struct{}]{}, setErr
			}
			return hostSuccess(struct{}{}, hostOutcome{AccountID: accountID}, store.AuditDetails{})
		},
	})
	if err != nil {
		return err
	}
	service.forgetAccountSessions(accountID)
	return nil
}
