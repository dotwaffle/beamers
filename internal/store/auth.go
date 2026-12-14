package store

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strconv"
	"time"

	"github.com/dotwaffle/beamers/ent"
	"github.com/dotwaffle/beamers/ent/account"
	"github.com/dotwaffle/beamers/ent/accountpreference"
	"github.com/dotwaffle/beamers/ent/accountprofile"
	"github.com/dotwaffle/beamers/ent/accountsession"
	"github.com/dotwaffle/beamers/ent/bootstrapcredential"
	"github.com/dotwaffle/beamers/ent/eventgrant"
	"github.com/dotwaffle/beamers/ent/favoritesession"
	"github.com/dotwaffle/beamers/ent/federatedidentity"
	"github.com/dotwaffle/beamers/ent/hostsetuptoken"
	"github.com/dotwaffle/beamers/ent/passwordcredential"
	"github.com/dotwaffle/beamers/ent/recoverycode"
	"github.com/dotwaffle/beamers/ent/recoverytoken"
	"github.com/dotwaffle/beamers/ent/webauthncredential"
	"github.com/dotwaffle/beamers/internal/profilevalue"
	"github.com/dotwaffle/beamers/internal/viewer"
)

var (
	// ErrBootstrapUnavailable means an Administrator or active bootstrap credential already exists.
	ErrBootstrapUnavailable = errors.New("administrator bootstrap is unavailable")
	// ErrInvalidBootstrap means the supplied bootstrap credential cannot create an Administrator.
	ErrInvalidBootstrap = errors.New("invalid bootstrap credential")
	// ErrInvalidSession means the supplied session is expired, revoked, or unknown.
	ErrInvalidSession = errors.New("invalid account session")
	// ErrAccountExists means an Account already uses the requested normalized name.
	ErrAccountExists = errors.New("account already exists")
	// ErrRegistrationClosed means the installation is not accepting new Accounts.
	ErrRegistrationClosed = errors.New("registration is closed")
	// ErrProfileEntryUnavailable means a Public Profile selected an unreleased Entry.
	ErrProfileEntryUnavailable = errors.New("profile Entry is unavailable")
	// ErrDisableAccountNotFound means an Account cannot be retired by the command.
	ErrDisableAccountNotFound = errors.New("account not found")
	// ErrLastAdministrator means retirement would leave no installation Administrator.
	ErrLastAdministrator = errors.New("last Administrator cannot be disabled")
	// ErrInvalidRecovery means a recovery credential is unknown, expired, or already used.
	ErrInvalidRecovery = errors.New("invalid Account recovery credential")
	// ErrFinalCredential means a mutation would leave an enabled Account unable to authenticate.
	ErrFinalCredential = errors.New("final Account credential cannot be removed")
)

// MaxActiveSessionsPerAccount is the durable concurrent Account session cap.
const MaxActiveSessionsPerAccount = 8

// SetupRequired reports whether the installation has no Account Credential.
func (view AccessReader) SetupRequired(ctx context.Context) (bool, error) {
	if err := requireActor(ctx, "SQLite.SetupRequired"); err != nil {
		return false, err
	}

	credentials, err := activeCredentialCount(ctx, view.s.client)
	if err != nil {
		return false, err
	}
	return credentials == 0, nil
}

// AccountCredential is the authentication projection of an Account.
type AccountCredential struct {
	ID                 int                       `json:"id"`
	Handle             string                    `json:"handle"`
	Name               string                    `json:"name"`
	PasswordHash       string                    `json:"-"`
	WebAuthnUserHandle []byte                    `json:"-"`
	Administrator      bool                      `json:"administrator"`
	EventRoles         map[int]viewer.Role       `json:"-"`
	EventNames         map[int]string            `json:"-"`
	EventScopes        map[int]viewer.EventScope `json:"-"`
	SessionExpiresAt   time.Time                 `json:"-"`
	// SessionCrew is true when the session that found this Account is a
	// Crew session.
	SessionCrew bool `json:"-"`
}

// AccountProfile is one Account's private profile settings or public projection.
type AccountProfile struct {
	Handle           string         `json:"handle"`
	DisplayName      string         `json:"display_name"`
	Published        bool           `json:"published"`
	Entries          []ProfileEntry `json:"entries"`
	AvailableEntries []ProfileEntry `json:"available_entries"`
}

// ReleasedProfileEntries lists Entries eligible for Public Profile selection.
func (view AccessReader) ReleasedProfileEntries(ctx context.Context) ([]ProfileEntry, error) {
	if err := requireActor(ctx, "SQLite.ReleasedProfileEntries"); err != nil {
		return []ProfileEntry(nil), err
	}

	found, err := view.s.client.ReleasedProfileEntry.Query().All(ctx)
	if err != nil {
		return nil, opaqueError("read released Profile Entries", err)
	}
	if len(found) == 0 {
		return nil, err
	}
	entries := make([]ProfileEntry, 0, len(found))
	for _, entry := range found {
		entries = append(entries, ProfileEntry{ID: entry.EntryID, Name: entry.Name})
	}
	slices.SortFunc(entries, func(left, right ProfileEntry) int {
		return cmp.Compare(left.ID, right.ID)
	})
	return entries, nil
}

// ProfileEntry is one released Entry selected for a Public Profile.
type ProfileEntry struct {
	ID   int    `json:"entry_id"`
	Name string `json:"name"`
}

// AccountReducedEffects returns one Account's presentation preference.
func (view AccessReader) AccountReducedEffects(
	ctx context.Context,
	accountID int,
) (bool, error) {
	if err := requireActor(ctx, "SQLite.AccountReducedEffects"); err != nil {
		return false, err
	}

	// Every Crew page shell reads this, so it reads the reader pool and does
	// not wait for the writer. A change commits before its response.
	preference, err := view.s.readClient().AccountPreference.Query().
		Where(accountpreference.AccountIDEQ(accountID)).
		Only(ctx)
	if ent.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, opaqueError("read Account Reduced Effects", err)
	}
	return preference.ReducedEffects, nil
}

// SetAccountReducedEffects updates one Account preference.
func (view AccessReader) SetAccountReducedEffects(
	ctx context.Context,
	accountID int,
	enabled bool,
) error {
	if err := requireActor(ctx, "SQLite.SetAccountReducedEffects"); err != nil {
		return err
	}

	preference, err := view.s.client.AccountPreference.Query().
		Where(accountpreference.AccountIDEQ(accountID)).
		Only(ctx)
	if ent.IsNotFound(err) {
		_, err = view.s.client.AccountPreference.Create().
			SetAccountID(accountID).
			SetReducedEffects(enabled).
			Save(ctx)
	} else if err == nil {
		_, err = preference.Update().
			SetReducedEffects(enabled).
			Save(ctx)
	}
	if err != nil {
		return opaqueError("set Account Reduced Effects", err)
	}
	return nil
}

// AccountSessionCounts is token-free durable session diagnostic data.
type AccountSessionCounts struct {
	Active int
	Stored int
}

// BootstrapAdministratorParams contains the values committed atomically when
// the first Administrator consumes a bootstrap credential.
type BootstrapAdministratorParams struct {
	BootstrapHash      string
	Name               string
	NormalizedName     string
	WebAuthnUserHandle []byte
	PasswordHash       string
	SessionHash        string
	SessionCrew        bool
	Now                time.Time
	SessionExpiry      time.Time
}

// CreateAccountParams contains the values committed atomically for a new Account.
type CreateAccountParams struct {
	ActorAccountID     int
	Name               string
	NormalizedName     string
	WebAuthnUserHandle []byte
	PasswordHash       string
	Now                time.Time
	CommandID          string
	PayloadHash        string
}

// RecoverAccountParams contains the values needed to replace an Account password.
type RecoverAccountParams struct {
	NormalizedName string
	SecretHash     string
	PasswordHash   string
	SessionHash    string
	SessionCrew    bool
	Now            time.Time
	SessionExpiry  time.Time
}

// RecoveryTokenParams contains one Administrator-assisted recovery grant.
type RecoveryTokenParams struct {
	AccountID int
	TokenHash string
	Now       time.Time
	ExpiresAt time.Time
}

// RegistrationOpen reports whether visitors may create Accounts. Visitors have
// no viewer identity, so the read states its decision explicitly.
func (view AccessReader) RegistrationOpen(ctx context.Context) (bool, error) {
	if err := requireActor(ctx, "SQLite.RegistrationOpen"); err != nil {
		return false, err
	}

	found, err := view.s.client.RegistrationPolicy.Query().Only(ctx)
	if ent.IsNotFound(err) {
		return true, nil
	}
	if err != nil {
		return false, opaqueError("read Registration Policy", err)
	}
	return found.RegistrationOpen, nil
}

// SetRegistrationOpen updates the installation Registration Policy.
func (view AccessReader) SetRegistrationOpen(ctx context.Context, open bool) error {
	if err := requireActor(ctx, "SQLite.SetRegistrationOpen"); err != nil {
		return err
	}

	found, err := view.s.client.RegistrationPolicy.Query().Only(ctx)
	if ent.IsNotFound(err) {
		_, err = view.s.client.RegistrationPolicy.Create().
			SetRegistrationOpen(open).
			Save(ctx)
	} else if err == nil {
		_, err = found.Update().SetRegistrationOpen(open).Save(ctx)
	}
	if err != nil {
		return opaqueError("set Registration Policy", err)
	}
	return nil
}

// RegisterAccount creates one visitor Account while registration remains open.
func (view AccessReader) RegisterAccount(
	ctx context.Context,
	params CreateAccountParams,
) (AccountCredential, error) {
	if err := requireActor(ctx, "SQLite.RegisterAccount"); err != nil {
		return AccountCredential{}, err
	}

	return withTx(ctx, view.s.client, "Account registration", func(transaction *ent.Tx) (AccountCredential, error) {
		return registerAccount(ctx, transaction, params)
	})
}

func registerAccount(
	ctx context.Context,
	transaction *ent.Tx,
	params CreateAccountParams,
) (AccountCredential, error) {
	credentials, err := activeCredentialCount(ctx, transaction.Client())
	if err != nil {
		return AccountCredential{}, err
	}
	policy, err := transaction.RegistrationPolicy.Query().Only(ctx)
	if err != nil && !ent.IsNotFound(err) {
		return AccountCredential{}, opaqueError("read Registration Policy", err)
	}
	if credentials == 0 || (policy != nil && !policy.RegistrationOpen) {
		return AccountCredential{}, ErrRegistrationClosed
	}
	created, err := transaction.Account.Create().
		SetName(params.Name).
		SetNormalizedName(params.NormalizedName).
		SetWebauthnUserHandle(params.WebAuthnUserHandle).
		SetAdministrator(false).
		SetCreatedAt(params.Now).
		Save(ctx)
	if ent.IsConstraintError(err) {
		return AccountCredential{}, ErrAccountExists
	}
	if err != nil {
		return AccountCredential{}, opaqueError("register Account", err)
	}
	if _, err = transaction.PasswordCredential.Create().
		SetAccountID(created.ID).
		SetPasswordHash(params.PasswordHash).
		SetCreatedAt(params.Now).
		Save(ctx); err != nil {
		return AccountCredential{}, opaqueError("create registered Account credential", err)
	}
	return accountCredential(created, params.PasswordHash), nil
}

// AccountProfile returns one enabled Account's private profile settings.
func (view AccessReader) AccountProfile(
	ctx context.Context,
	accountID int,
) (AccountProfile, bool, error) {
	if err := requireActor(ctx, "SQLite.AccountProfile"); err != nil {
		return AccountProfile{}, false, err
	}

	found, err := view.s.client.AccountProfile.Query().
		Where(accountprofile.AccountIDEQ(accountID)).
		Only(ctx)
	if ent.IsNotFound(err) {
		return AccountProfile{}, false, nil
	}
	if err != nil {
		return AccountProfile{}, false, opaqueError("read Account Profile", err)
	}
	return accountProfile(found), true, nil
}

// PublicProfile returns the published profile matching a case-insensitive
// Handle. Visitors have no viewer identity, so the read states its decision
// explicitly and confines itself to published profiles.
func (view AccessReader) PublicProfile(
	ctx context.Context,
	normalizedHandle string,
) (AccountProfile, bool, error) {
	if err := requireActor(ctx, "SQLite.PublicProfile"); err != nil {
		return AccountProfile{}, false, err
	}

	found, err := view.s.client.AccountProfile.Query().
		Where(
			accountprofile.NormalizedHandleEQ(normalizedHandle),
			accountprofile.PublishedEQ(true),
		).
		Only(ctx)
	if ent.IsNotFound(err) {
		return AccountProfile{}, false, nil
	}
	if err != nil {
		return AccountProfile{}, false, opaqueError("read Public Profile", err)
	}
	return accountProfile(found), true, nil
}

// UpdateAccountProfileParams contains one proposed Account Profile revision.
type UpdateAccountProfileParams struct {
	AccountID     int
	AccountHandle string
	DisplayName   string
	Published     bool
	EntryIDs      []int
}

// UpdateAccountProfile replaces one Account's profile and released Entry
// selection inside a command transaction, so the change carries a Command
// Receipt and Audit Entry like every other user-attributed mutation.
func (view AccessTx) UpdateAccountProfile(
	ctx context.Context,
	params UpdateAccountProfileParams,
) (AccountProfile, error) {
	if err := requireActor(ctx, "CommandTx.UpdateAccountProfile"); err != nil {
		return AccountProfile{}, err
	}

	entryIDs := slices.Compact(slices.Sorted(slices.Values(params.EntryIDs)))
	selectedEntries := make([]profilevalue.Entry, 0, len(entryIDs))
	if len(entryIDs) != 0 {
		released, releaseErr := view.tx.transaction.ReleasedProfileEntry.Query().All(ctx)
		if releaseErr != nil {
			return AccountProfile{}, opaqueError("read released Profile Entries", releaseErr)
		}
		releasedByID := make(map[int]*ent.ReleasedProfileEntry, len(released))
		for _, entry := range released {
			releasedByID[entry.EntryID] = entry
		}
		for _, entryID := range entryIDs {
			entry, ok := releasedByID[entryID]
			if !ok {
				return AccountProfile{}, ErrProfileEntryUnavailable
			}
			selectedEntries = append(
				selectedEntries,
				profilevalue.Entry{ID: entry.EntryID, Name: entry.Name},
			)
		}
	}
	if _, err := view.tx.transaction.Account.UpdateOneID(params.AccountID).
		SetName(params.DisplayName).
		Save(ctx); err != nil {
		return AccountProfile{}, opaqueError("update Account Profile", err)
	}
	found, err := view.tx.transaction.AccountProfile.Query().
		Where(accountprofile.AccountIDEQ(params.AccountID)).
		Only(ctx)
	var stored *ent.AccountProfile
	switch {
	case ent.IsNotFound(err):
		stored, err = view.tx.transaction.AccountProfile.Create().
			SetAccountID(params.AccountID).
			SetNormalizedHandle(params.AccountHandle).
			SetDisplayName(params.DisplayName).
			SetSelectedEntries(selectedEntries).
			SetPublished(params.Published).
			Save(ctx)
		if err != nil {
			return AccountProfile{}, opaqueError("create Account Profile", err)
		}
	case err != nil:
		return AccountProfile{}, opaqueError("read Account Profile", err)
	default:
		stored, err = found.Update().
			SetDisplayName(params.DisplayName).
			SetSelectedEntries(selectedEntries).
			SetPublished(params.Published).
			Save(ctx)
		if err != nil {
			return AccountProfile{}, opaqueError("update Account Profile", err)
		}
	}
	return accountProfile(stored), nil
}

func accountProfile(found *ent.AccountProfile) AccountProfile {
	entries := make([]ProfileEntry, 0, len(found.SelectedEntries))
	for _, entry := range found.SelectedEntries {
		entries = append(entries, ProfileEntry{ID: entry.ID, Name: entry.Name})
	}
	return AccountProfile{
		Handle: found.NormalizedHandle, DisplayName: found.DisplayName,
		Published: found.Published, Entries: entries,
	}
}

// DisabledAccount is the durable outcome of retiring one enabled Account.
type DisabledAccount struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

// DisableAccount retires an enabled Account and revokes all current access atomically.
func (view AccessTx) DisableAccount(
	ctx context.Context,
	accountID int,
	now time.Time,
) (DisabledAccount, error) {
	if err := requireActor(ctx, "CommandTx.DisableAccount"); err != nil {
		return DisabledAccount{}, err
	}

	authorizedContext := ctx
	target, err := view.tx.transaction.Account.Query().Where(
		account.IDEQ(accountID),
		account.DisabledAtIsNil(),
	).Only(authorizedContext)
	if ent.IsNotFound(err) {
		return DisabledAccount{}, ErrDisableAccountNotFound
	}
	if err != nil {
		return DisabledAccount{}, opaqueError("load Account to disable", err)
	}
	if target.Administrator {
		if lastErr := requireAnotherUsableAdministrator(
			authorizedContext, view.tx.transaction.Client(), accountID,
		); lastErr != nil {
			return DisabledAccount{}, lastErr
		}
	}
	placeholder := "\x1fdisabled-account-" + strconv.Itoa(accountID)
	if _, deleteErr := view.tx.transaction.AccountProfile.Delete().
		Where(accountprofile.AccountIDEQ(accountID)).
		Exec(authorizedContext); deleteErr != nil {
		return DisabledAccount{}, opaqueError("detach Account Profile", deleteErr)
	}
	if _, deleteErr := view.tx.transaction.FavoriteSession.Delete().
		Where(favoritesession.AccountIDEQ(accountID)).
		Exec(ctx); deleteErr != nil {
		return DisabledAccount{}, opaqueError("detach Favorite Sessions", deleteErr)
	}
	if _, deleteErr := view.tx.transaction.RecoveryCode.Delete().
		Where(recoverycode.AccountIDEQ(accountID)).
		Exec(ctx); deleteErr != nil {
		return DisabledAccount{}, opaqueError("detach Recovery Codes", deleteErr)
	}
	if _, deleteErr := view.tx.transaction.RecoveryToken.Delete().
		Where(recoverytoken.AccountIDEQ(accountID)).
		Exec(ctx); deleteErr != nil {
		return DisabledAccount{}, opaqueError("detach Recovery Tokens", deleteErr)
	}
	if _, deleteErr := view.tx.transaction.HostSetupToken.Delete().
		Where(hostsetuptoken.AccountIDEQ(accountID)).
		Exec(ctx); deleteErr != nil {
		return DisabledAccount{}, opaqueError("detach Host Setup Tokens", deleteErr)
	}
	updated, err := view.tx.transaction.Account.Update().Where(
		account.IDEQ(accountID),
		account.DisabledAtIsNil(),
	).
		SetNormalizedName(placeholder).
		SetDisabledAt(now).
		Save(authorizedContext)
	if err != nil {
		return DisabledAccount{}, opaqueError("disable Account", err)
	}
	if updated != 1 {
		return DisabledAccount{}, ErrDisableAccountNotFound
	}
	if _, err := view.tx.transaction.AccountSession.Update().Where(
		accountsession.AccountIDEQ(accountID),
		accountsession.RevokedAtIsNil(),
	).SetRevokedAt(now).Save(ctx); err != nil {
		return DisabledAccount{}, opaqueError("revoke Account sessions", err)
	}
	if _, err := view.tx.transaction.PasswordCredential.Update().Where(
		passwordcredential.AccountIDEQ(accountID),
		passwordcredential.RevokedAtIsNil(),
	).SetRevokedAt(now).Save(ctx); err != nil {
		return DisabledAccount{}, opaqueError("revoke Account credentials", err)
	}
	if _, err := view.tx.transaction.WebAuthnCredential.Update().Where(
		webauthncredential.AccountIDEQ(accountID),
		webauthncredential.RevokedAtIsNil(),
	).SetRevokedAt(now).Save(ctx); err != nil {
		return DisabledAccount{}, opaqueError("revoke Account WebAuthn Credentials", err)
	}
	if _, err := view.tx.transaction.FederatedIdentity.Update().Where(
		federatedidentity.AccountIDEQ(accountID),
		federatedidentity.RevokedAtIsNil(),
	).SetRevokedAt(now).Save(ctx); err != nil {
		return DisabledAccount{}, opaqueError("revoke Account Federated Identities", err)
	}
	if _, err := view.tx.transaction.EventGrant.Delete().Where(
		eventgrant.AccountIDEQ(accountID),
	).Exec(ctx); err != nil {
		return DisabledAccount{}, opaqueError("revoke Account Event Grants", err)
	}
	return DisabledAccount{ID: target.ID, Name: target.Name}, nil
}

// requireAnotherUsableAdministrator refuses with ErrLastAdministrator unless
// an Administrator other than accountID can still sign in. A usable
// Administrator is enabled and has at least one active credential. An
// Administrator Account that a Sanitized Restore preserved has no credential,
// so it does not count.
//
// Each caller must run this in the write transaction that removes the
// authority of accountID. The installation has one writer connection and
// starts each transaction with BEGIN IMMEDIATE, so two Administrators that act
// on each other cannot both pass.
//
// A write that revokes one credential does not call this. RemovePassword and
// RevokeWebAuthnCredential refuse to remove the final credential of an
// Account, so they cannot make an Administrator unusable.
func requireAnotherUsableAdministrator(
	ctx context.Context,
	client *ent.Client,
	accountID int,
) error {
	usable, err := client.Account.Query().Where(
		account.IDNEQ(accountID),
		account.AdministratorEQ(true),
		account.DisabledAtIsNil(),
		account.Or(
			account.HasPasswordCredentialWith(passwordcredential.RevokedAtIsNil()),
			account.HasWebauthnCredentialsWith(webauthncredential.RevokedAtIsNil()),
			account.HasFederatedIdentitiesWith(federatedidentity.RevokedAtIsNil()),
		),
	).Exist(ctx)
	if err != nil {
		return opaqueError("find another usable Administrator", err)
	}
	if !usable {
		return ErrLastAdministrator
	}
	return nil
}

// CreateAccount mutates Account state without owning command lifecycle evidence.
func (view AccessTx) CreateAccount(
	ctx context.Context,
	params CreateAccountParams,
) (AccountCredential, error) {
	if err := requireActor(ctx, "CommandTx.CreateAccount"); err != nil {
		return AccountCredential{}, err
	}

	created, err := view.tx.transaction.Account.Create().
		SetName(params.Name).
		SetNormalizedName(params.NormalizedName).
		SetWebauthnUserHandle(params.WebAuthnUserHandle).
		SetAdministrator(false).
		SetCreatedAt(params.Now).
		Save(ctx)
	if ent.IsConstraintError(err) {
		return AccountCredential{}, ErrAccountExists
	}
	if err != nil {
		return AccountCredential{}, opaqueError("create Account", err)
	}
	if _, credentialErr := view.tx.transaction.PasswordCredential.Create().
		SetAccountID(created.ID).
		SetPasswordHash(params.PasswordHash).
		SetCreatedAt(params.Now).
		Save(ctx); credentialErr != nil {
		return AccountCredential{}, opaqueError("create Account credential", credentialErr)
	}
	return accountCredential(created, params.PasswordHash), nil
}

// IssueBootstrap records one active credential for a new or fully sanitized
// installation when no unexpired bootstrap credential exists.
func (installation *SQLite) IssueBootstrap(
	ctx context.Context,
	tokenHash string,
	now time.Time,
	expiresAt time.Time,
) error {
	if err := requireActor(ctx, "SQLite.IssueBootstrap"); err != nil {
		return err
	}

	return withVoidTx(ctx, installation.client, "bootstrap issuance", func(transaction *ent.Tx) error {
		credentialCount, err := activeCredentialCount(ctx, transaction.Client())
		if err != nil {
			return err
		}
		if credentialCount != 0 {
			return ErrBootstrapUnavailable
		}
		activeCount, err := transaction.BootstrapCredential.Query().
			Where(
				bootstrapcredential.UsedAtIsNil(),
				bootstrapcredential.ExpiresAtGT(now),
			).
			Count(ctx)
		if err != nil {
			return opaqueError("count active bootstrap credentials", err)
		}
		if activeCount != 0 {
			return ErrBootstrapUnavailable
		}
		if _, err := transaction.BootstrapCredential.Create().
			SetTokenHash(tokenHash).
			SetCreatedAt(now).
			SetExpiresAt(expiresAt).
			Save(ctx); err != nil {
			return opaqueError("record bootstrap credential", err)
		}
		return nil
	})
}

// BootstrapAdministrator consumes a bootstrap credential and either commits
// the first Administrator or re-credentials one preserved Administrator.
func (installation *SQLite) BootstrapAdministrator(
	ctx context.Context,
	params BootstrapAdministratorParams,
) (AccountCredential, error) {
	if err := requireActor(ctx, "SQLite.BootstrapAdministrator"); err != nil {
		return AccountCredential{}, err
	}

	return withTx(ctx, installation.client, "Administrator bootstrap", func(transaction *ent.Tx) (AccountCredential, error) {
		return bootstrapAdministrator(ctx, transaction, params)
	})
}

func bootstrapAdministrator(
	ctx context.Context,
	transaction *ent.Tx,
	params BootstrapAdministratorParams,
) (AccountCredential, error) {
	credential, err := transaction.BootstrapCredential.Query().
		Where(
			bootstrapcredential.TokenHashEQ(params.BootstrapHash),
			bootstrapcredential.UsedAtIsNil(),
			bootstrapcredential.ExpiresAtGT(params.Now),
		).
		Only(ctx)
	if ent.IsNotFound(err) {
		return AccountCredential{}, ErrInvalidBootstrap
	}
	if err != nil {
		return AccountCredential{}, opaqueError("read bootstrap credential", err)
	}

	credentialCount, err := activeCredentialCount(ctx, transaction.Client())
	if err != nil {
		return AccountCredential{}, err
	}
	if credentialCount != 0 {
		return AccountCredential{}, ErrInvalidBootstrap
	}
	accounts, err := transaction.Account.Query().All(ctx)
	if err != nil {
		return AccountCredential{}, opaqueError("read Accounts during bootstrap", err)
	}
	var administrator *ent.Account
	switch len(accounts) {
	case 0:
		administrator, err = transaction.Account.Create().
			SetName(params.Name).
			SetNormalizedName(params.NormalizedName).
			SetWebauthnUserHandle(params.WebAuthnUserHandle).
			SetAdministrator(true).
			SetCreatedAt(params.Now).
			Save(ctx)
		if err != nil {
			return AccountCredential{}, opaqueError("create first Administrator", err)
		}
	default:
		for _, candidate := range accounts {
			if candidate.NormalizedName == params.NormalizedName &&
				candidate.Administrator &&
				candidate.DisabledAt == nil {
				administrator = candidate
				break
			}
		}
		if administrator == nil {
			return AccountCredential{}, ErrInvalidBootstrap
		}
	}
	_, credentialCreateErr := transaction.PasswordCredential.Create().
		SetAccountID(administrator.ID).
		SetPasswordHash(params.PasswordHash).
		SetCreatedAt(params.Now).
		Save(ctx)
	if credentialCreateErr != nil {
		return AccountCredential{}, opaqueError("create Administrator credential", credentialCreateErr)
	}
	updated, err := transaction.BootstrapCredential.Update().
		Where(
			bootstrapcredential.IDEQ(credential.ID),
			bootstrapcredential.UsedAtIsNil(),
			bootstrapcredential.ExpiresAtGT(params.Now),
		).
		SetUsedAt(params.Now).
		Save(ctx)
	if err != nil {
		return AccountCredential{}, opaqueError("consume bootstrap credential", err)
	}
	if updated != 1 {
		return AccountCredential{}, ErrInvalidBootstrap
	}
	if err := createAccountSession(
		ctx,
		transaction.AccountSession,
		administrator.ID,
		params.SessionHash,
		params.SessionCrew,
		params.Now,
		params.SessionExpiry,
	); err != nil {
		return AccountCredential{}, opaqueError("create initial Account session", err)
	}
	return accountCredential(administrator, params.PasswordHash), nil
}

// FindAccountCredential returns the enabled Account matching a normalized name.
func (view AccessReader) FindAccountCredential(
	ctx context.Context,
	normalizedName string,
) (AccountCredential, bool, error) {
	if err := requireActor(ctx, "SQLite.FindAccountCredential"); err != nil {
		return AccountCredential{}, false, err
	}

	found, err := view.s.client.PasswordCredential.Query().
		Where(
			passwordcredential.RevokedAtIsNil(),
			passwordcredential.HasAccountWith(
				account.NormalizedNameEQ(normalizedName),
				account.DisabledAtIsNil(),
			),
		).
		WithAccount().
		Only(ctx)
	if ent.IsNotFound(err) {
		return AccountCredential{}, false, nil
	}
	if err != nil {
		return AccountCredential{}, false, opaqueError("read Account credential", err)
	}
	foundAccount, err := found.Edges.AccountOrErr()
	if err != nil {
		return AccountCredential{}, false, opaqueError("read credential Account", err)
	}
	return accountCredential(foundAccount, found.PasswordHash), true, nil
}

// ListAccounts returns enabled Accounts in stable creation order.
func (view AccessReader) ListAccounts(ctx context.Context) ([]AccountCredential, error) {
	if err := requireActor(ctx, "SQLite.ListAccounts"); err != nil {
		return []AccountCredential(nil), err
	}

	found, err := view.s.client.Account.Query().
		Where(account.DisabledAtIsNil()).
		Order(ent.Asc(account.FieldID)).
		All(ctx)
	if err != nil {
		return nil, opaqueError("list Accounts", err)
	}
	accounts := make([]AccountCredential, 0, len(found))
	for _, item := range found {
		accounts = append(accounts, accountCredential(item, ""))
	}
	return accounts, nil
}

// ReplaceRecoveryCodes invalidates prior codes and stores one replacement digest set.
func (view AccessTx) ReplaceRecoveryCodes(
	ctx context.Context,
	accountID int,
	codeHashes []string,
	now time.Time,
) error {
	if err := requireActor(ctx, "CommandTx.ReplaceRecoveryCodes"); err != nil {
		return err
	}

	if _, err := view.tx.transaction.RecoveryCode.Delete().
		Where(recoverycode.AccountIDEQ(accountID)).
		Exec(ctx); err != nil {
		return opaqueError("replace prior Recovery Codes", err)
	}
	builders := make([]*ent.RecoveryCodeCreate, 0, len(codeHashes))
	for _, codeHash := range codeHashes {
		builders = append(builders, view.tx.transaction.RecoveryCode.Create().
			SetAccountID(accountID).
			SetCodeHash(codeHash).
			SetCreatedAt(now))
	}
	if _, err := view.tx.transaction.RecoveryCode.CreateBulk(builders...).Save(ctx); err != nil {
		return opaqueError("store Recovery Codes", err)
	}
	return nil
}

// IssueRecoveryToken records one short-lived token and revokes the target's sessions.
func (view AccessTx) IssueRecoveryToken(
	ctx context.Context,
	params RecoveryTokenParams,
) error {
	if err := requireActor(ctx, "CommandTx.IssueRecoveryToken"); err != nil {
		return err
	}

	authorizedContext := ctx
	target, err := view.tx.transaction.Account.Query().Where(
		account.IDEQ(params.AccountID),
		account.DisabledAtIsNil(),
	).Only(authorizedContext)
	if ent.IsNotFound(err) {
		return ErrInvalidRecovery
	}
	if err != nil {
		return opaqueError("load recovery Account", err)
	}
	if target.Administrator {
		if lastErr := requireAnotherUsableAdministrator(
			authorizedContext, view.tx.transaction.Client(), params.AccountID,
		); lastErr != nil {
			return lastErr
		}
	}
	if _, err = view.tx.transaction.RecoveryToken.Delete().
		Where(recoverytoken.AccountIDEQ(params.AccountID)).
		Exec(ctx); err != nil {
		return opaqueError("replace prior Recovery Tokens", err)
	}
	if _, err = view.tx.transaction.RecoveryToken.Create().
		SetAccountID(params.AccountID).
		SetTokenHash(params.TokenHash).
		SetCreatedAt(params.Now).
		SetExpiresAt(params.ExpiresAt).
		Save(ctx); err != nil {
		return opaqueError("store Recovery Token", err)
	}
	if _, err = view.tx.transaction.AccountSession.Update().
		Where(
			accountsession.AccountIDEQ(params.AccountID),
			accountsession.RevokedAtIsNil(),
		).
		SetRevokedAt(params.Now).
		Save(ctx); err != nil {
		return opaqueError("revoke Account sessions for recovery", err)
	}
	return nil
}

// FindRecoveryTarget identifies an enabled Account before its proof is
// validated inside the recovery command transaction.
func (view AccessReader) FindRecoveryTarget(
	ctx context.Context,
	normalizedName string,
) (AccountCredential, error) {
	if err := requireActor(ctx, "SQLite.FindRecoveryTarget"); err != nil {
		return AccountCredential{}, err
	}

	found, err := findEnabledRecoveryAccount(ctx, view.s.client, normalizedName)
	if err != nil {
		return AccountCredential{}, err
	}
	return accountCredential(found, ""), nil
}

// RecoverAccount consumes one Account or Administrator recovery credential,
// replaces the password, and creates the only post-recovery session.
func (view AccessTx) RecoverAccount(
	ctx context.Context,
	params RecoverAccountParams,
) (AccountCredential, error) {
	if err := requireActor(ctx, "CommandTx.RecoverAccount"); err != nil {
		return AccountCredential{}, err
	}

	client := view.tx.transaction.Client()
	found, codeID, tokenID, err := findRecoveryAccount(
		ctx,
		client,
		params.NormalizedName,
		params.SecretHash,
		params.Now,
	)
	if err != nil {
		return AccountCredential{}, err
	}
	if codeID != 0 {
		updated, updateErr := client.RecoveryCode.Update().Where(
			recoverycode.IDEQ(codeID),
			recoverycode.UsedAtIsNil(),
		).SetUsedAt(params.Now).Save(ctx)
		if updateErr != nil {
			return AccountCredential{}, opaqueError("consume Recovery Code", updateErr)
		}
		if updated != 1 {
			return AccountCredential{}, ErrInvalidRecovery
		}
	} else {
		updated, updateErr := client.RecoveryToken.Update().Where(
			recoverytoken.IDEQ(tokenID),
			recoverytoken.UsedAtIsNil(),
			recoverytoken.ExpiresAtGT(params.Now),
		).SetUsedAt(params.Now).Save(ctx)
		if updateErr != nil {
			return AccountCredential{}, opaqueError("consume Recovery Token", updateErr)
		}
		if updated != 1 {
			return AccountCredential{}, ErrInvalidRecovery
		}
	}
	credential, err := client.PasswordCredential.Query().
		Where(passwordcredential.AccountIDEQ(found.ID)).
		Only(ctx)
	switch {
	case ent.IsNotFound(err):
		_, err = client.PasswordCredential.Create().
			SetAccountID(found.ID).
			SetPasswordHash(params.PasswordHash).
			SetCreatedAt(params.Now).
			Save(ctx)
	case err == nil:
		_, err = credential.Update().
			SetPasswordHash(params.PasswordHash).
			ClearRevokedAt().
			Save(ctx)
	}
	if err != nil {
		return AccountCredential{}, opaqueError("replace Account password", err)
	}
	if _, err = client.AccountSession.Update().
		Where(
			accountsession.AccountIDEQ(found.ID),
			accountsession.RevokedAtIsNil(),
		).
		SetRevokedAt(params.Now).
		Save(ctx); err != nil {
		return AccountCredential{}, opaqueError("revoke recovered Account sessions", err)
	}
	if err = createAccountSession(
		ctx,
		client.AccountSession,
		found.ID,
		params.SessionHash,
		params.SessionCrew,
		params.Now,
		params.SessionExpiry,
	); err != nil {
		return AccountCredential{}, opaqueError("create recovered Account session", err)
	}
	return accountCredential(found, params.PasswordHash), nil
}

func findRecoveryAccount(
	ctx context.Context,
	client *ent.Client,
	normalizedName string,
	secretHash string,
	now time.Time,
) (*ent.Account, int, int, error) {
	found, err := findEnabledRecoveryAccount(ctx, client, normalizedName)
	if err != nil {
		return nil, 0, 0, err
	}
	if found.Administrator {
		if lastErr := requireAnotherUsableAdministrator(ctx, client, found.ID); lastErr != nil {
			return nil, 0, 0, lastErr
		}
	}
	code, codeErr := client.RecoveryCode.Query().Where(
		recoverycode.AccountIDEQ(found.ID),
		recoverycode.CodeHashEQ(secretHash),
		recoverycode.UsedAtIsNil(),
	).Only(ctx)
	if code != nil {
		return found, code.ID, 0, nil
	}
	if codeErr != nil && !ent.IsNotFound(codeErr) {
		return nil, 0, 0, opaqueError("read Recovery Code", codeErr)
	}
	token, tokenErr := client.RecoveryToken.Query().Where(
		recoverytoken.AccountIDEQ(found.ID),
		recoverytoken.TokenHashEQ(secretHash),
		recoverytoken.UsedAtIsNil(),
		recoverytoken.ExpiresAtGT(now),
	).Only(ctx)
	if ent.IsNotFound(tokenErr) {
		return nil, 0, 0, ErrInvalidRecovery
	}
	if tokenErr != nil {
		return nil, 0, 0, opaqueError("read Recovery Token", tokenErr)
	}
	return found, 0, token.ID, nil
}

func findEnabledRecoveryAccount(
	ctx context.Context,
	client *ent.Client,
	normalizedName string,
) (*ent.Account, error) {
	found, err := client.Account.Query().Where(
		account.NormalizedNameEQ(normalizedName),
		account.DisabledAtIsNil(),
	).Only(ctx)
	if ent.IsNotFound(err) {
		return nil, ErrInvalidRecovery
	}
	if err != nil {
		return nil, opaqueError("load Account for recovery", err)
	}
	return found, nil
}

// CreateAccountSession persists a new session for an Account whose password
// the caller verified against passwordHash.
//
// The caller read that hash before this transaction. A recovery can replace
// the password and revoke each session in between, so the transaction checks
// that the Account is enabled and that the same hash is still its active
// password. It returns ErrInvalidSession when it is not.
func (view AccessReader) CreateAccountSession(
	ctx context.Context,
	accountID int,
	passwordHash string,
	tokenHash string,
	crew bool,
	now time.Time,
	expiresAt time.Time,
) ([]string, error) {
	if err := requireActor(ctx, "SQLite.CreateAccountSession"); err != nil {
		return []string(nil), err
	}

	return withTx(ctx, view.s.client, "Account session creation", func(transaction *ent.Tx) ([]string, error) {
		current, err := transaction.PasswordCredential.Query().Where(
			passwordcredential.AccountIDEQ(accountID),
			passwordcredential.PasswordHashEQ(passwordHash),
			passwordcredential.RevokedAtIsNil(),
			passwordcredential.HasAccountWith(account.DisabledAtIsNil()),
		).Exist(ctx)
		if err != nil {
			return nil, opaqueError("check the verified password", err)
		}
		if !current {
			return nil, ErrInvalidSession
		}
		return createBoundedAccountSession(ctx, transaction, accountID, tokenHash, crew, now, expiresAt)
	})
}

func createBoundedAccountSession(
	ctx context.Context,
	transaction *ent.Tx,
	accountID int,
	tokenHash string,
	crew bool,
	now time.Time,
	expiresAt time.Time,
) ([]string, error) {
	if _, err := transaction.AccountSession.Delete().Where(
		accountsession.Or(
			accountsession.RevokedAtNotNil(),
			accountsession.ExpiresAtLTE(now),
		),
	).Exec(ctx); err != nil {
		return nil, opaqueError("prune inactive Account sessions", err)
	}
	if createErr := createAccountSession(
		ctx,
		transaction.AccountSession,
		accountID,
		tokenHash,
		crew,
		now,
		expiresAt,
	); createErr != nil {
		return nil, opaqueError("create Account session", createErr)
	}
	active, err := transaction.AccountSession.Query().
		Where(
			accountsession.AccountIDEQ(accountID),
			accountsession.RevokedAtIsNil(),
			accountsession.ExpiresAtGT(now),
		).
		Order(
			ent.Asc(accountsession.FieldCreatedAt),
			ent.Asc(accountsession.FieldID),
		).
		All(ctx)
	if err != nil {
		return nil, opaqueError("list active Account sessions", err)
	}
	var revoked []string
	if excess := len(active) - MaxActiveSessionsPerAccount; excess > 0 {
		ids := make([]int, excess)
		revoked = make([]string, excess)
		for index, session := range active[:excess] {
			ids[index] = session.ID
			revoked[index] = session.TokenHash
		}
		if _, err = transaction.AccountSession.Delete().
			Where(accountsession.IDIn(ids...)).
			Exec(ctx); err != nil {
			return nil, opaqueError("revoke oldest Account sessions", err)
		}
	}
	return revoked, nil
}

// CountAccountSessions returns token-free durable session counts.
func (view AccessReader) CountAccountSessions(
	ctx context.Context,
	now time.Time,
) (AccountSessionCounts, error) {
	if err := requireActor(ctx, "SQLite.CountAccountSessions"); err != nil {
		return AccountSessionCounts{}, err
	}

	stored, err := view.s.client.AccountSession.Query().Count(ctx)
	if err != nil {
		return AccountSessionCounts{}, opaqueError("count stored Account sessions", err)
	}
	active, err := view.s.client.AccountSession.Query().
		Where(
			accountsession.RevokedAtIsNil(),
			accountsession.ExpiresAtGT(now),
			accountsession.HasAccountWith(account.DisabledAtIsNil()),
		).
		Count(ctx)
	if err != nil {
		return AccountSessionCounts{}, opaqueError("count active Account sessions", err)
	}
	return AccountSessionCounts{Active: active, Stored: stored}, nil
}

// FindAccountSession returns the enabled Account for an active session.
//
// Every authenticated request calls it, so it reads the reader pool and does
// not wait for the writer. A revocation, a disable, and a grant change commit
// on the writer before their command returns, and in WAL mode a reader
// transaction that starts after a commit sees it. So a lookup that starts
// after the revoking command returned refuses the session, on any
// connection. The lookup reads the session, the Account, and the Event
// Grants in one read transaction, so it sees one snapshot and never mixes
// the Account of a later commit with a session that the same commit revoked.
func (view AccessReader) FindAccountSession(
	ctx context.Context,
	tokenHash string,
	now time.Time,
) (AccountCredential, error) {
	if err := requireActor(ctx, "SQLite.FindAccountSession"); err != nil {
		return AccountCredential{}, err
	}

	return withReadTx(ctx, view.s.readClient(), "Account session lookup", func(
		transaction *ent.Tx,
	) (AccountCredential, error) {
		session, err := transaction.AccountSession.Query().
			Where(
				accountsession.TokenHashEQ(tokenHash),
				accountsession.RevokedAtIsNil(),
				accountsession.ExpiresAtGT(now),
				accountsession.HasAccountWith(account.DisabledAtIsNil()),
			).
			WithAccount().
			Only(ctx)
		if ent.IsNotFound(err) {
			return AccountCredential{}, ErrInvalidSession
		}
		if err != nil {
			return AccountCredential{}, opaqueError("read Account session", err)
		}
		found, err := session.Edges.AccountOrErr()
		if err != nil {
			return AccountCredential{}, opaqueError("read session Account", err)
		}
		credential := accountCredential(found, "")
		credential.EventRoles, credential.EventNames, credential.EventScopes, err =
			findEventAccess(ctx, transaction.Client(), found.ID)
		if err != nil {
			return AccountCredential{}, err
		}
		credential.SessionExpiresAt = session.ExpiresAt
		credential.SessionCrew = session.Crew
		return credential, nil
	})
}

func findEventAccess(
	ctx context.Context,
	client *ent.Client,
	accountID int,
) (map[int]viewer.Role, map[int]string, map[int]viewer.EventScope, error) {
	found, err := client.EventGrant.Query().
		Where(eventgrant.AccountIDEQ(accountID)).
		WithEvent().
		All(ctx)
	if err != nil {
		return nil, nil, nil, opaqueError("read Account Event Grants", err)
	}
	roles := make(map[int]viewer.Role, len(found))
	names := make(map[int]string, len(found))
	scopes := make(map[int]viewer.EventScope, len(found))
	for _, grant := range found {
		grantedEvent, eventErr := grant.Edges.EventOrErr()
		if eventErr != nil {
			return nil, nil, nil, opaqueError("read granted Event", eventErr)
		}
		roles[grant.EventID] = viewer.Role(grant.Role)
		names[grant.EventID] = grantedEvent.Name
		scope := viewer.EventScope{
			LaneIDs:          make(map[int]struct{}, len(grant.LaneIds)),
			DisplayGroupKeys: make(map[string]struct{}, len(grant.DisplayGroupKeys)),
			Capabilities:     make(map[viewer.Capability]struct{}, len(grant.Capabilities)),
		}
		for _, laneID := range grant.LaneIds {
			scope.LaneIDs[laneID] = struct{}{}
		}
		for _, key := range grant.DisplayGroupKeys {
			scope.DisplayGroupKeys[key] = struct{}{}
		}
		for _, capability := range grant.Capabilities {
			scope.Capabilities[viewer.Capability(capability)] = struct{}{}
		}
		scopes[grant.EventID] = scope
	}
	return roles, names, scopes, nil
}

// RevokeAccountSession makes a session durably unusable. Unknown and already
// revoked session tokens have the same successful result. It reports whether
// this call revoked a session.
func (view AccessReader) RevokeAccountSession(
	ctx context.Context,
	tokenHash string,
	now time.Time,
) (bool, error) {
	if err := requireActor(ctx, "SQLite.RevokeAccountSession"); err != nil {
		return false, err
	}

	revoked, err := view.s.client.AccountSession.Update().
		Where(
			accountsession.TokenHashEQ(tokenHash),
			accountsession.RevokedAtIsNil(),
		).
		SetRevokedAt(now).
		Save(ctx)
	if err != nil {
		return false, opaqueError("revoke Account session", err)
	}
	return revoked > 0, nil
}

func createAccountSession(
	ctx context.Context,
	sessions *ent.AccountSessionClient,
	accountID int,
	tokenHash string,
	crew bool,
	now time.Time,
	expiresAt time.Time,
) error {
	_, err := sessions.Create().
		SetAccountID(accountID).
		SetTokenHash(tokenHash).
		SetCrew(crew).
		SetCreatedAt(now).
		SetExpiresAt(expiresAt).
		Save(ctx)
	return err
}

func accountCredential(found *ent.Account, passwordHash string) AccountCredential {
	return AccountCredential{
		ID:                 found.ID,
		Handle:             found.NormalizedName,
		Name:               found.Name,
		PasswordHash:       passwordHash,
		WebAuthnUserHandle: slices.Clone(found.WebauthnUserHandle),
		Administrator:      found.Administrator,
	}
}
