package auth

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/authz"
	"github.com/dotwaffle/beamers/internal/command"
	"github.com/dotwaffle/beamers/internal/store"
	"github.com/dotwaffle/beamers/internal/systemactor"
)

const hostTestPassword = "host recovered horse battery staple"

// openHostTestService returns a service whose next random token differs from
// the token of the bootstrap session.
func openHostTestService(t *testing.T) (*Service, Account) {
	t.Helper()
	service, administrator := openAccountTestService(t)
	if _, err := service.newToken(); err != nil {
		t.Fatalf("discard the first random token: %v", err)
	}
	return service, administrator
}

func hostAuditEntries(t *testing.T, service *Service, administrator Account, action string) []AuditEntry {
	t.Helper()
	entries, err := service.Accounts().ListAuditEntries(t.Context(), administrator)
	if err != nil {
		t.Fatalf("list Audit Entries: %v", err)
	}
	var found []AuditEntry
	for _, entry := range entries {
		if entry.Action == action {
			found = append(found, entry)
		}
	}
	return found
}

// TestHostRecoveryReplacesCredentialsAndSessions proves that a host recovery
// issues a token without setting a password, and that redemption replaces the
// password, revokes each session, works once, and is attributed to the host.
func TestHostRecoveryReplacesCredentialsAndSessions(t *testing.T) {
	service, administrator := openHostTestService(t)
	host := HostActor{User: "uid 1000"}
	before, err := service.Sessions().SignIn(t.Context(), administrator.Handle, "administrator password", CrewSession)
	if err != nil {
		t.Fatalf("sign in before host recovery: %v", err)
	}

	first, err := service.Recovery().RecoverAsHost(t.Context(), host, administrator.Handle, false, "host-recover-1")
	if err != nil {
		t.Fatalf("host recovery: %v", err)
	}
	if _, err = service.Sessions().Authenticate(t.Context(), before.Token); err != nil {
		t.Fatalf("issuing a Host Setup Token must not revoke a session: %v", err)
	}
	if _, err = service.Recovery().RecoverAsHost(
		t.Context(), host, administrator.Handle, false, "host-recover-1",
	); !errors.Is(err, ErrHostCommandAlreadyApplied) {
		t.Fatalf("retried host recovery error = %v, want %v", err, ErrHostCommandAlreadyApplied)
	}
	second, err := service.Recovery().RecoverAsHost(t.Context(), host, administrator.Handle, false, "host-recover-2")
	if err != nil {
		t.Fatalf("second host recovery: %v", err)
	}
	if _, err = service.Recovery().RedeemHostSetupToken(
		t.Context(), first.Token, hostTestPassword, "redeem-replaced", CrewSession); !errors.Is(err, ErrInvalidHostSetupToken) {
		t.Fatalf("replaced token error = %v, want %v", err, ErrInvalidHostSetupToken)
	}

	session, err := service.Recovery().RedeemHostSetupToken(t.Context(), second.Token, hostTestPassword, "redeem-1", CrewSession)
	if err != nil {
		t.Fatalf("redeem Host Setup Token: %v", err)
	}
	if !session.Account.Administrator || session.Account.ID != administrator.ID {
		t.Fatalf("redeemed session Account = %+v", session.Account)
	}
	if _, err = service.Sessions().Authenticate(t.Context(), before.Token); err == nil {
		t.Fatal("redemption left an earlier session active")
	}
	if _, err = service.Sessions().SignIn(
		t.Context(), administrator.Handle, "administrator password", CrewSession); !errors.Is(err, ErrAuthenticationFailed) {
		t.Fatalf("old password error = %v, want %v", err, ErrAuthenticationFailed)
	}
	if _, err = service.Sessions().SignIn(t.Context(), administrator.Handle, hostTestPassword, CrewSession); err != nil {
		t.Fatalf("sign in with the new password: %v", err)
	}
	if _, err = service.Recovery().RedeemHostSetupToken(
		t.Context(), second.Token, hostTestPassword, "redeem-2", CrewSession); !errors.Is(err, ErrInvalidHostSetupToken) {
		t.Fatalf("reused token error = %v, want %v", err, ErrInvalidHostSetupToken)
	}

	issued := hostAuditEntries(t, service, session.Account, "HostRecoverAccount")
	if len(issued) != 2 {
		t.Fatalf("host recovery Audit Entries = %d, want 2", len(issued))
	}
	for _, entry := range issued {
		if entry.ActorKind != "Host" || entry.ActorAccountID != 0 ||
			!strings.Contains(entry.Note, "uid 1000") ||
			entry.TargetID == "0" {
			t.Fatalf("host recovery Audit Entry = %+v", entry)
		}
		if strings.Contains(entry.Note, first.Token) || strings.Contains(entry.Note, second.Token) {
			t.Fatal("Audit Entry holds the Host Setup Token")
		}
	}
	// The reused token is known, so its refusal is recorded. The replaced
	// token was deleted and names no Account, so it leaves no record.
	redeemed := hostAuditEntries(t, service, session.Account, "RedeemHostSetupToken")
	if len(redeemed) != 2 || redeemed[0].Outcome != "Succeeded" ||
		redeemed[1].Outcome != "Rejected" || redeemed[1].Reason != "invalid_host_setup_token" {
		t.Fatalf("redemption Audit Entries = %+v, want one applied and one refused", redeemed)
	}
}

// TestHostSetupTokenExpiresAtConsumption proves that the token must be
// unexpired when it is consumed, not when the request arrived.
func TestHostSetupTokenExpiresAtConsumption(t *testing.T) {
	service, administrator := openHostTestService(t)
	issued, err := service.Recovery().RecoverAsHost(
		t.Context(), HostActor{User: "uid 1000"}, administrator.Handle, false, "host-recover-expiry",
	)
	if err != nil {
		t.Fatalf("host recovery: %v", err)
	}
	// The first reading is the arrival of the request, before the token
	// expires. Each later reading is after it.
	readings := 0
	arrival := issued.ExpiresAt.Add(-time.Second)
	service.now = func() time.Time {
		readings++
		if readings == 1 {
			return arrival
		}
		return issued.ExpiresAt.Add(time.Second)
	}
	if _, err = service.Recovery().RedeemHostSetupToken(
		t.Context(), issued.Token, hostTestPassword, "redeem-late", CrewSession); !errors.Is(err, ErrInvalidHostSetupToken) {
		t.Fatalf("redemption after expiry error = %v, want %v", err, ErrInvalidHostSetupToken)
	}
}

// TestStaleAdministratorCannotIssueARecoveryToken proves that the authority
// of the actor is checked inside the transaction.
func TestStaleAdministratorCannotIssueARecoveryToken(t *testing.T) {
	service, administrator := openHostTestService(t)
	member, err := service.Accounts().CreateAccount(
		t.Context(), administrator, "Mel Member", "member correct horse battery", "create-member",
	)
	if err != nil {
		t.Fatalf("create Account: %v", err)
	}
	stale := member
	stale.Administrator = true
	if _, err = service.Recovery().IssueRecoveryToken(
		t.Context(), stale, member.ID, "forgot password", "issue-by-stale-identity",
	); !errors.Is(err, ErrAdministratorRequired) {
		t.Fatalf("recovery token by a stale identity error = %v, want %v", err, ErrAdministratorRequired)
	}
}

// TestRecoveryCountsOnlyAUsableAdministrator proves that an Administrator
// without a credential does not let the last usable Administrator be recovered
// by another Administrator.
func TestRecoveryCountsOnlyAUsableAdministrator(t *testing.T) {
	service, administrator := openHostTestService(t)
	if _, err := service.Recovery().RecoverAsHost(
		t.Context(), HostActor{User: "root"}, "Grace Admin", true, "host-recover-create",
	); err != nil {
		t.Fatalf("create an Administrator without a credential: %v", err)
	}
	if _, err := service.Recovery().IssueRecoveryToken(
		t.Context(), administrator, administrator.ID, "forgot password", "issue-for-last-usable",
	); !errors.Is(err, ErrLastAdministrator) {
		t.Fatalf("recovery token for the last usable Administrator error = %v, want %v", err, ErrLastAdministrator)
	}
	codes, err := service.Recovery().ReplaceRecoveryCodes(t.Context(), administrator, "codes-for-last-usable")
	if err != nil {
		t.Fatalf("replace Recovery Codes: %v", err)
	}
	if _, err = service.Recovery().Recover(
		t.Context(), administrator.Handle, codes[0], hostTestPassword, "recover-last-usable", CrewSession); !errors.Is(err, ErrAuthenticationFailed) {
		t.Fatalf("Recovery Code of the last usable Administrator error = %v, want %v", err, ErrAuthenticationFailed)
	}
}

// TestSignInCannotOutliveARedemption proves that a sign-in which verified the
// old password before a redemption gets no session after it.
func TestSignInCannotOutliveARedemption(t *testing.T) {
	service, administrator := openHostTestService(t)
	ctx := systemactor.NewContext(t.Context(), systemactor.PublicVisitor)
	before, found, err := service.storage.Access().FindAccountCredential(ctx, administrator.Handle)
	if err != nil || !found {
		t.Fatalf("read the credential before redemption: found %t, %v", found, err)
	}
	issued, err := service.Recovery().RecoverAsHost(
		t.Context(), HostActor{User: "uid 1000"}, administrator.Handle, false, "host-recover-race",
	)
	if err != nil {
		t.Fatalf("host recovery: %v", err)
	}
	if _, err = service.Recovery().RedeemHostSetupToken(t.Context(), issued.Token, hostTestPassword, "redeem-race", CrewSession); err != nil {
		t.Fatalf("redeem: %v", err)
	}
	now := service.now().UTC()
	if _, err = service.storage.Access().CreateAccountSession(
		ctx, before.ID, before.PasswordHash, tokenDigest("late-session"), false, now, now.Add(time.Hour),
	); !errors.Is(err, store.ErrInvalidSession) {
		t.Fatalf("session for the replaced password error = %v, want %v", err, store.ErrInvalidSession)
	}
}

// TestHostRecoveryCreatesAnAdministrator proves that a host recovery can make
// an Administrator Account, which is not usable until its token is redeemed.
func TestHostRecoveryCreatesAnAdministrator(t *testing.T) {
	service, administrator := openHostTestService(t)
	host := HostActor{User: "root"}

	if _, err := service.Recovery().RecoverAsHost(
		t.Context(), host, "nobody", false, "host-recover-missing",
	); !errors.Is(err, ErrAdministratorAccountNotFound) {
		t.Fatalf("missing Account error = %v, want %v", err, ErrAdministratorAccountNotFound)
	}
	if _, err := service.Recovery().RecoverAsHost(
		t.Context(), host, administrator.Handle, true, "host-recover-exists",
	); !errors.Is(err, ErrAccountExists) {
		t.Fatalf("existing Account error = %v, want %v", err, ErrAccountExists)
	}
	issued, err := service.Recovery().RecoverAsHost(t.Context(), host, "Grace Admin", true, "host-recover-create")
	if err != nil {
		t.Fatalf("host recovery with a new Account: %v", err)
	}
	if !issued.Created || !issued.Account.Administrator {
		t.Fatalf("host recovery result = %+v", issued.Account)
	}
	// The new Administrator has no credential, so the first is still the last
	// usable Administrator.
	if err = service.Accounts().DisableAccount(
		t.Context(), administrator, administrator.ID, "disable-before-redeem", "crew_departed",
	); !errors.Is(err, ErrLastAdministrator) {
		t.Fatalf("disable before redemption error = %v, want %v", err, ErrLastAdministrator)
	}
	if _, err = service.Recovery().RedeemHostSetupToken(t.Context(), issued.Token, hostTestPassword, "redeem-new", CrewSession); err != nil {
		t.Fatalf("redeem for the new Administrator: %v", err)
	}
	if err = service.Accounts().DisableAccount(
		t.Context(), administrator, administrator.ID, "disable-after-redeem", "crew_departed",
	); err != nil {
		t.Fatalf("disable after redemption: %v", err)
	}
	refused := 0
	for _, entry := range hostAuditEntries(t, service, issued.Account, "HostRecoverAccount") {
		if entry.Outcome == "Rejected" {
			refused++
			if entry.ActorKind != "Host" || !strings.Contains(entry.Note, "root") {
				t.Fatalf("refused host recovery Audit Entry = %+v", entry)
			}
		}
	}
	if refused != 2 {
		t.Fatalf("refused host recovery Audit Entries = %d, want 2", refused)
	}
}

// TestAdministratorAuthorityChanges proves the grant and revocation rules for
// the host and for an Administrator.
func TestAdministratorAuthorityChanges(t *testing.T) {
	service, administrator := openHostTestService(t)
	host := HostActor{User: "uid 1000"}
	member, err := service.Accounts().CreateAccount(
		t.Context(), administrator, "Mel Member", "member correct horse battery", "create-member",
	)
	if err != nil {
		t.Fatalf("create Account: %v", err)
	}
	memberSession, err := service.Sessions().SignIn(t.Context(), member.Handle, "member correct horse battery", CrewSession)
	if err != nil {
		t.Fatalf("sign in member: %v", err)
	}

	if err = service.Administrators().GrantAdministrator(
		t.Context(), member, proofTestSession, administrator.ID, "grant-by-member",
	); !errors.Is(err, ErrAdministratorRequired) {
		t.Fatalf("grant by a non-Administrator error = %v, want %v", err, ErrAdministratorRequired)
	}
	service.recordProof(newProofKey(proofTestSession, AuthorityRevoke, administrator.ID))
	if err = service.Administrators().RevokeAdministrator(
		t.Context(), administrator, proofTestSession, administrator.ID, "revoke-last",
	); !errors.Is(err, ErrLastAdministrator) {
		t.Fatalf("revoke the last Administrator error = %v, want %v", err, ErrLastAdministrator)
	}
	granted, err := service.Administrators().GrantAdministratorAsHost(t.Context(), host, member.Handle, "host-grant")
	if err != nil {
		t.Fatalf("host grant: %v", err)
	}
	if !granted.Administrator {
		t.Fatalf("granted Account = %+v", granted)
	}
	if _, err = service.Sessions().Authenticate(t.Context(), memberSession.Token); err == nil {
		t.Fatal("a grant left the sessions of the target active")
	}
	if _, err = service.Administrators().GrantAdministratorAsHost(
		t.Context(), host, member.Handle, "host-grant-again",
	); !errors.Is(err, ErrAdministratorUnchanged) {
		t.Fatalf("repeated grant error = %v, want %v", err, ErrAdministratorUnchanged)
	}

	// The stale identity of the member still says it is no Administrator. A
	// stale identity that says Administrator must be refused in the same way
	// after a revocation.
	service.recordProof(newProofKey(proofTestSession, AuthorityRevoke, member.ID))
	if err = service.Administrators().RevokeAdministrator(
		t.Context(), administrator, proofTestSession, member.ID, "revoke-member",
	); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if err = service.Administrators().RevokeAdministrator(
		t.Context(), granted, proofTestSession, administrator.ID, "revoke-by-stale-identity",
	); !errors.Is(err, ErrAdministratorRequired) {
		t.Fatalf("revoke by a revoked Administrator error = %v, want %v", err, ErrAdministratorRequired)
	}
	if err = service.Accounts().DisableAccount(
		t.Context(), granted, administrator.ID, "disable-by-stale-identity", "crew_departed",
	); !errors.Is(err, ErrAdministratorRequired) {
		t.Fatalf("disable by a revoked Administrator error = %v, want %v", err, ErrAdministratorRequired)
	}
	if entries := hostAuditEntries(t, service, administrator, "HostGrantAdministrator"); len(entries) != 2 ||
		entries[0].ActorKind != "Host" || entries[1].Outcome != "Rejected" {
		t.Fatalf("host grant Audit Entries = %+v", entries)
	}
}

// TestHostCommandsRefuseDegradedStorage proves that no change of authority is
// accepted while storage is degraded.
func TestHostCommandsRefuseDegradedStorage(t *testing.T) {
	service, administrator := openHostTestService(t)
	service.storageState = staticStorageState(true)
	host := HostActor{User: "uid 1000"}
	if _, err := service.Recovery().RecoverAsHost(
		t.Context(), host, administrator.Handle, false, "degraded-recover",
	); !errors.Is(err, ErrStorageDegraded) {
		t.Fatalf("degraded host recovery error = %v, want %v", err, ErrStorageDegraded)
	}
	if _, err := service.Administrators().GrantAdministratorAsHost(
		t.Context(), host, administrator.Handle, "degraded-grant",
	); !errors.Is(err, ErrStorageDegraded) {
		t.Fatalf("degraded host grant error = %v, want %v", err, ErrStorageDegraded)
	}
	if err := service.Administrators().RevokeAdministrator(
		t.Context(), administrator, proofTestSession, administrator.ID, "degraded-revoke",
	); !errors.Is(err, ErrStorageDegraded) {
		t.Fatalf("degraded revocation error = %v, want %v", err, ErrStorageDegraded)
	}
	if _, err := service.Recovery().RedeemHostSetupToken(
		t.Context(), "token", hostTestPassword, "degraded-redeem", CrewSession); !errors.Is(err, ErrStorageDegraded) {
		t.Fatalf("degraded redemption error = %v, want %v", err, ErrStorageDegraded)
	}
}

// hostActorPlan returns a plan for a Host action that only records success.
func hostActorPlan(service *Service, identity store.CommandIdentity) command.Plan[bool] {
	return command.Plan[bool]{
		Storage:       service.storage,
		Identity:      identity,
		Authorization: command.Authorization{Facts: authz.Installation(), Refusals: accountRejections},
		Replay:        func(string) (bool, error) { return false, nil },
		Apply: func(*store.CommandTx) (command.Execution[bool], error) {
			return command.Success(true, `{"account_id":1}`), nil
		},
	}
}

// TestHostAuthorityNeedsTheHostActorAndTheHostCaller proves that neither half
// of host authority is enough, and that a host receipt answers only the host.
func TestHostAuthorityNeedsTheHostActorAndTheHostCaller(t *testing.T) {
	service, administrator := openHostTestService(t)
	hostContext := systemactor.NewContext(t.Context(), systemactor.HostMaintenance)
	identity := func(commandID string, actor store.CommandActor) store.CommandIdentity {
		found := store.CommandIdentity{
			Actor: actor, CommandID: commandID, PayloadHash: command.PayloadHash("same"),
			Action: "HostRecoverAccount", TargetType: "Account", TargetID: "1",
			Now: service.now().UTC(),
		}
		if actor == store.CommandActorAccount {
			found.ActorAccountID = administrator.ID
		}
		return found
	}
	var refusal *authz.RefusalError

	// The plan names the host, and the caller is an Administrator.
	applied, err := command.Execute(
		administrator.Context(t.Context()),
		hostActorPlan(service, identity("host-actor-only", store.CommandActorHost)),
	)
	if applied || !errors.As(err, &refusal) {
		t.Fatalf("host actor without a host caller = %t, %v, want a refusal", applied, err)
	}
	// The caller is the host, and the plan names an Account.
	applied, err = command.Execute(
		hostContext, hostActorPlan(service, identity("host-caller-only", store.CommandActorAccount)),
	)
	if applied || !errors.As(err, &refusal) {
		t.Fatalf("host caller without the host actor = %t, %v, want a refusal", applied, err)
	}
	// Both halves.
	applied, err = command.Execute(
		hostContext, hostActorPlan(service, identity("host-both", store.CommandActorHost)),
	)
	if !applied || err != nil {
		t.Fatalf("host command = %t, %v, want it applied", applied, err)
	}
	// The same Command ID, action and payload from an Account is a conflict,
	// not a replay of the host receipt.
	if _, err = command.Execute(
		administrator.Context(t.Context()),
		hostActorPlan(service, identity("host-both", store.CommandActorAccount)),
	); !errors.Is(err, store.ErrCommandConflict) {
		t.Fatalf("Account reuse of a host Command ID error = %v, want %v", err, store.ErrCommandConflict)
	}
	// A different host user is a conflict too.
	other := identity("host-both", store.CommandActorHost)
	other.HostUser = "uid 0"
	if _, err = command.Execute(hostContext, hostActorPlan(service, other)); !errors.Is(err, store.ErrCommandConflict) {
		t.Fatalf("other host user reuse error = %v, want %v", err, store.ErrCommandConflict)
	}
}

// TestRedemptionGivesOneSessionExpiry proves that the returned session and
// the stored session expire at the same time, set when the token is consumed.
func TestRedemptionGivesOneSessionExpiry(t *testing.T) {
	service, administrator := openHostTestService(t)
	issued, err := service.Recovery().RecoverAsHost(
		t.Context(), HostActor{User: "uid 1000"}, administrator.Handle, false, "host-recover-one-expiry",
	)
	if err != nil {
		t.Fatalf("host recovery: %v", err)
	}
	// Each reading of the clock is one second later, as when the command
	// waits for the writer.
	current := service.now()
	service.now = func() time.Time {
		current = current.Add(time.Second)
		return current
	}
	session, err := service.Recovery().RedeemHostSetupToken(t.Context(), issued.Token, hostTestPassword, "redeem-one-expiry", CrewSession)
	if err != nil {
		t.Fatalf("redeem: %v", err)
	}
	ctx := systemactor.NewContext(t.Context(), systemactor.PublicVisitor)
	stored, err := service.storage.Access().FindAccountSession(ctx, tokenDigest(session.Token), session.ExpiresAt.Add(-time.Minute))
	if err != nil {
		t.Fatalf("find stored session: %v", err)
	}
	if !stored.SessionExpiresAt.Equal(session.ExpiresAt) {
		t.Fatalf("stored expiry = %s, returned expiry = %s", stored.SessionExpiresAt, session.ExpiresAt)
	}
}

// proofTestSession is the session token that the proof tests bind to.
const proofTestSession = "proof-test-session-token"

// TestAuthorityChangeNeedsAFreshProof proves that a grant needs a proof for
// the same session, action and Account, that a proof works one time, that it
// expires, and that a retry of an applied command needs no new proof.
func TestAuthorityChangeNeedsAFreshProof(t *testing.T) {
	service, administrator := openHostTestService(t)
	member, err := service.Accounts().CreateAccount(
		t.Context(), administrator, "Mel Member", "member correct horse battery", "create-member",
	)
	if err != nil {
		t.Fatalf("create Account: %v", err)
	}
	other, err := service.Accounts().CreateAccount(
		t.Context(), administrator, "Olive Other", "other correct horse battery", "create-other",
	)
	if err != nil {
		t.Fatalf("create Account: %v", err)
	}
	grant := func(session string, accountID int, commandID string) error {
		return service.Administrators().GrantAdministrator(t.Context(), administrator, session, accountID, commandID)
	}

	if err = grant(proofTestSession, member.ID, "grant-without-proof"); !errors.Is(err, ErrFreshProofRequired) {
		t.Fatalf("grant without a proof error = %v, want %v", err, ErrFreshProofRequired)
	}
	refused := hostAuditEntries(t, service, administrator, "GrantAdministrator")
	if len(refused) != 1 || refused[0].Outcome != "Rejected" || refused[0].Reason != "fresh_proof_required" {
		t.Fatalf("Audit Entries of a grant without a proof = %+v, want one refusal", refused)
	}

	// A wrong password records no proof.
	if err = service.Proofs().ProveWithPassword(
		t.Context(), administrator, proofTestSession, AuthorityGrant, member.ID, "wrong password here",
	); !errors.Is(err, ErrAuthenticationFailed) {
		t.Fatalf("proof with a wrong password error = %v, want %v", err, ErrAuthenticationFailed)
	}
	if service.Proofs().HasFreshProof(proofTestSession, AuthorityGrant, member.ID) {
		t.Fatal("a wrong password recorded a proof")
	}

	prove := func() {
		t.Helper()
		if proveErr := service.Proofs().ProveWithPassword(
			t.Context(), administrator, proofTestSession, AuthorityGrant, member.ID, "administrator password",
		); proveErr != nil {
			t.Fatalf("prove: %v", proveErr)
		}
	}
	// The proof is bound to the session, the action and the target.
	prove()
	if err = grant("another-session-token", member.ID, "grant-other-session"); !errors.Is(err, ErrFreshProofRequired) {
		t.Fatalf("grant from another session error = %v, want %v", err, ErrFreshProofRequired)
	}
	if err = grant(proofTestSession, other.ID, "grant-other-target"); !errors.Is(err, ErrFreshProofRequired) {
		t.Fatalf("grant for another Account error = %v, want %v", err, ErrFreshProofRequired)
	}
	if err = service.Administrators().RevokeAdministrator(
		t.Context(), administrator, proofTestSession, member.ID, "revoke-with-grant-proof",
	); !errors.Is(err, ErrFreshProofRequired) {
		t.Fatalf("revoke with a proof for a grant error = %v, want %v", err, ErrFreshProofRequired)
	}

	// The proof expires.
	start := service.now()
	service.now = func() time.Time { return start.Add(proofTTL) }
	if err = grant(proofTestSession, member.ID, "grant-expired-proof"); !errors.Is(err, ErrFreshProofRequired) {
		t.Fatalf("grant with an expired proof error = %v, want %v", err, ErrFreshProofRequired)
	}
	service.now = func() time.Time { return start }

	// The proof works one time, and a retry of the applied command replays.
	prove()
	if err = grant(proofTestSession, member.ID, "grant-member"); err != nil {
		t.Fatalf("grant with a proof: %v", err)
	}
	if err = grant(proofTestSession, member.ID, "grant-member"); err != nil {
		t.Fatalf("retry of the applied grant: %v", err)
	}
	if service.Proofs().HasFreshProof(proofTestSession, AuthorityGrant, member.ID) {
		t.Fatal("the grant left its proof")
	}
}
