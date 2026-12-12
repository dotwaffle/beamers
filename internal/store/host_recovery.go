package store

import (
	"context"
	"errors"
	"time"

	"github.com/dotwaffle/beamers/ent"
	"github.com/dotwaffle/beamers/ent/account"
	"github.com/dotwaffle/beamers/ent/accountsession"
	"github.com/dotwaffle/beamers/ent/federatedidentity"
	"github.com/dotwaffle/beamers/ent/hostsetuptoken"
	"github.com/dotwaffle/beamers/ent/passwordcredential"
	"github.com/dotwaffle/beamers/ent/recoverycode"
	"github.com/dotwaffle/beamers/ent/recoverytoken"
	"github.com/dotwaffle/beamers/ent/webauthncredential"
)

var (
	// ErrAdministratorAccountNotFound means no enabled Account matches the
	// target of a change of Administrator authority or of a host recovery.
	ErrAdministratorAccountNotFound = errors.New("enabled Account not found")
	// ErrAdministratorRequired means the acting Account is not an enabled
	// Administrator at the time of the transaction.
	ErrAdministratorRequired = errors.New("administrator authority required")
	// ErrAdministratorUnchanged means the Account already has the requested
	// Administrator authority.
	ErrAdministratorUnchanged = errors.New("administrator authority is unchanged")
	// ErrInvalidHostSetupToken means a Host Setup Token is unknown, expired,
	// already used, or issued for a different or disabled Account.
	ErrInvalidHostSetupToken = errors.New("invalid host setup token")
)

// RequireAdministrator refuses with ErrAdministratorRequired unless the acting
// Account is an enabled Administrator now. A command that changes or removes
// Administrator authority calls it in its transaction, because the identity
// of the caller was read before the transaction started.
func (transaction *CommandTx) RequireAdministrator(ctx context.Context, actorAccountID int) error {
	if err := requireActor(ctx, "CommandTx.RequireAdministrator"); err != nil {
		return err
	}

	current, err := transaction.transaction.Account.Query().Where(
		account.IDEQ(actorAccountID),
		account.AdministratorEQ(true),
		account.DisabledAtIsNil(),
	).Exist(ctx)
	if err != nil {
		return opaqueError("check the authority of the acting Account", err)
	}
	if !current {
		return ErrAdministratorRequired
	}
	return nil
}

// SetAdministrator grants or revokes the Administrator authority of one
// enabled Account and revokes the sessions of that Account.
//
// A revocation is refused with ErrLastAdministrator unless another usable
// Administrator remains. The check and the write share this transaction.
func (transaction *CommandTx) SetAdministrator(
	ctx context.Context,
	accountID int,
	administrator bool,
	now time.Time,
) (AccountCredential, error) {
	if err := requireActor(ctx, "CommandTx.SetAdministrator"); err != nil {
		return AccountCredential{}, err
	}

	client := transaction.transaction.Client()
	target, err := client.Account.Query().Where(
		account.IDEQ(accountID),
		account.DisabledAtIsNil(),
	).Only(ctx)
	if ent.IsNotFound(err) {
		return AccountCredential{}, ErrAdministratorAccountNotFound
	}
	if err != nil {
		return AccountCredential{}, opaqueError("load Account for Administrator authority", err)
	}
	if target.Administrator == administrator {
		return AccountCredential{}, ErrAdministratorUnchanged
	}
	if !administrator {
		if lastErr := requireAnotherUsableAdministrator(ctx, client, accountID); lastErr != nil {
			return AccountCredential{}, lastErr
		}
	}
	updated, err := target.Update().SetAdministrator(administrator).Save(ctx)
	if err != nil {
		return AccountCredential{}, opaqueError("change Administrator authority", err)
	}
	if revokeErr := revokeAccountSessions(ctx, client, accountID, now); revokeErr != nil {
		return AccountCredential{}, revokeErr
	}
	return accountCredential(updated, ""), nil
}

// FindEnabledAccountID returns the ID of the enabled Account with this
// normalized name.
func (transaction *CommandTx) FindEnabledAccountID(
	ctx context.Context,
	normalizedName string,
) (int, error) {
	if err := requireActor(ctx, "CommandTx.FindEnabledAccountID"); err != nil {
		return 0, err
	}

	id, err := transaction.transaction.Account.Query().Where(
		account.NormalizedNameEQ(normalizedName),
		account.DisabledAtIsNil(),
	).OnlyID(ctx)
	if ent.IsNotFound(err) {
		return 0, ErrAdministratorAccountNotFound
	}
	if err != nil {
		return 0, opaqueError("find enabled Account", err)
	}
	return id, nil
}

// HostAdministratorParams contains the values for an Administrator Account
// that a host recovery creates. The Account has no credential until its Host
// Setup Token is redeemed.
type HostAdministratorParams struct {
	Name               string
	NormalizedName     string
	WebAuthnUserHandle []byte
	Now                time.Time
}

// CreateHostAdministrator creates an enabled Administrator Account without a
// credential.
func (transaction *CommandTx) CreateHostAdministrator(
	ctx context.Context,
	params HostAdministratorParams,
) (AccountCredential, error) {
	if err := requireActor(ctx, "CommandTx.CreateHostAdministrator"); err != nil {
		return AccountCredential{}, err
	}

	created, err := transaction.transaction.Account.Create().
		SetName(params.Name).
		SetNormalizedName(params.NormalizedName).
		SetWebauthnUserHandle(params.WebAuthnUserHandle).
		SetAdministrator(true).
		SetCreatedAt(params.Now).
		Save(ctx)
	if ent.IsConstraintError(err) {
		return AccountCredential{}, ErrAccountExists
	}
	if err != nil {
		return AccountCredential{}, opaqueError("create Administrator Account", err)
	}
	return accountCredential(created, ""), nil
}

// HostSetupTokenParams contains the values for one Host Setup Token.
type HostSetupTokenParams struct {
	AccountID int
	TokenHash string
	Now       time.Time
	ExpiresAt time.Time
}

// IssueHostSetupToken stores the digest of a new Host Setup Token for one
// enabled Account. It deletes each earlier token of that Account, so one token
// is outstanding for each Account.
func (transaction *CommandTx) IssueHostSetupToken(
	ctx context.Context,
	params HostSetupTokenParams,
) error {
	if err := requireActor(ctx, "CommandTx.IssueHostSetupToken"); err != nil {
		return err
	}

	client := transaction.transaction.Client()
	enabled, err := client.Account.Query().Where(
		account.IDEQ(params.AccountID),
		account.DisabledAtIsNil(),
	).Exist(ctx)
	if err != nil {
		return opaqueError("load Account for host recovery", err)
	}
	if !enabled {
		return ErrAdministratorAccountNotFound
	}
	if _, err = client.HostSetupToken.Delete().
		Where(hostsetuptoken.AccountIDEQ(params.AccountID)).
		Exec(ctx); err != nil {
		return opaqueError("replace earlier Host Setup Tokens", err)
	}
	if _, err = client.HostSetupToken.Create().
		SetAccountID(params.AccountID).
		SetTokenHash(params.TokenHash).
		SetCreatedAt(params.Now).
		SetExpiresAt(params.ExpiresAt).
		Save(ctx); err != nil {
		return opaqueError("store Host Setup Token", err)
	}
	return nil
}

// FindHostSetupTarget returns the Account that a Host Setup Token was issued
// for. It does not check that the token can still be redeemed: redemption
// decides that inside its transaction and records a refusal.
func (installation *SQLite) FindHostSetupTarget(
	ctx context.Context,
	tokenHash string,
) (AccountCredential, error) {
	if err := requireActor(ctx, "SQLite.FindHostSetupTarget"); err != nil {
		return AccountCredential{}, err
	}

	token, err := installation.client.HostSetupToken.Query().Where(
		hostsetuptoken.TokenHashEQ(tokenHash),
	).WithAccount().Only(ctx)
	if ent.IsNotFound(err) {
		return AccountCredential{}, ErrInvalidHostSetupToken
	}
	if err != nil {
		return AccountCredential{}, opaqueError("read Host Setup Token", err)
	}
	return accountCredential(token.Edges.Account, ""), nil
}

// RedeemHostSetupParams contains the values that a redemption commits.
type RedeemHostSetupParams struct {
	AccountID     int
	TokenHash     string
	PasswordHash  string
	SessionHash   string
	SessionCrew   bool
	Now           time.Time
	SessionExpiry time.Time
}

// RedeemHostSetupToken consumes a Host Setup Token and replaces the
// credentials of its Account in one transaction.
//
// It revokes each WebAuthn Credential and Federated Identity, deletes each
// Recovery Code and Recovery Token, sets the password, revokes each session,
// and creates one new session. The person who lost access may have lost
// control of the old credentials, so none of them stays active.
func (transaction *CommandTx) RedeemHostSetupToken(
	ctx context.Context,
	params RedeemHostSetupParams,
) (AccountCredential, error) {
	if err := requireActor(ctx, "CommandTx.RedeemHostSetupToken"); err != nil {
		return AccountCredential{}, err
	}

	client := transaction.transaction.Client()
	target, err := client.Account.Query().Where(
		account.IDEQ(params.AccountID),
		account.DisabledAtIsNil(),
	).Only(ctx)
	if ent.IsNotFound(err) {
		return AccountCredential{}, ErrInvalidHostSetupToken
	}
	if err != nil {
		return AccountCredential{}, opaqueError("load Account for host setup", err)
	}
	consumed, err := client.HostSetupToken.Update().Where(
		hostsetuptoken.AccountIDEQ(params.AccountID),
		hostsetuptoken.TokenHashEQ(params.TokenHash),
		hostsetuptoken.UsedAtIsNil(),
		hostsetuptoken.ExpiresAtGT(params.Now),
	).SetUsedAt(params.Now).Save(ctx)
	if err != nil {
		return AccountCredential{}, opaqueError("consume Host Setup Token", err)
	}
	if consumed != 1 {
		return AccountCredential{}, ErrInvalidHostSetupToken
	}
	if replaceErr := replaceAccountCredentials(
		ctx, client, params.AccountID, params.PasswordHash, params.Now,
	); replaceErr != nil {
		return AccountCredential{}, replaceErr
	}
	if revokeErr := revokeAccountSessions(ctx, client, params.AccountID, params.Now); revokeErr != nil {
		return AccountCredential{}, revokeErr
	}
	if err = createAccountSession(
		ctx, client.AccountSession, params.AccountID,
		params.SessionHash, params.SessionCrew, params.Now, params.SessionExpiry,
	); err != nil {
		return AccountCredential{}, opaqueError("create host setup session", err)
	}
	return accountCredential(target, params.PasswordHash), nil
}

// replaceAccountCredentials leaves the Account with one active credential: a
// password with this hash.
func replaceAccountCredentials(
	ctx context.Context,
	client *ent.Client,
	accountID int,
	passwordHash string,
	now time.Time,
) error {
	if _, err := client.WebAuthnCredential.Update().Where(
		webauthncredential.AccountIDEQ(accountID),
		webauthncredential.RevokedAtIsNil(),
	).SetRevokedAt(now).Save(ctx); err != nil {
		return opaqueError("revoke WebAuthn Credentials for host setup", err)
	}
	if _, err := client.FederatedIdentity.Update().Where(
		federatedidentity.AccountIDEQ(accountID),
		federatedidentity.RevokedAtIsNil(),
	).SetRevokedAt(now).Save(ctx); err != nil {
		return opaqueError("revoke Federated Identities for host setup", err)
	}
	if _, err := client.RecoveryCode.Delete().
		Where(recoverycode.AccountIDEQ(accountID)).Exec(ctx); err != nil {
		return opaqueError("delete Recovery Codes for host setup", err)
	}
	if _, err := client.RecoveryToken.Delete().
		Where(recoverytoken.AccountIDEQ(accountID)).Exec(ctx); err != nil {
		return opaqueError("delete Recovery Tokens for host setup", err)
	}
	credential, err := client.PasswordCredential.Query().
		Where(passwordcredential.AccountIDEQ(accountID)).
		Only(ctx)
	switch {
	case ent.IsNotFound(err):
		_, err = client.PasswordCredential.Create().
			SetAccountID(accountID).
			SetPasswordHash(passwordHash).
			SetCreatedAt(now).
			Save(ctx)
	case err == nil:
		_, err = credential.Update().
			SetPasswordHash(passwordHash).
			ClearRevokedAt().
			Save(ctx)
	}
	if err != nil {
		return opaqueError("replace Account password for host setup", err)
	}
	return nil
}

func revokeAccountSessions(
	ctx context.Context,
	client *ent.Client,
	accountID int,
	now time.Time,
) error {
	if _, err := client.AccountSession.Update().Where(
		accountsession.AccountIDEQ(accountID),
		accountsession.RevokedAtIsNil(),
	).SetRevokedAt(now).Save(ctx); err != nil {
		return opaqueError("revoke Account sessions", err)
	}
	return nil
}
