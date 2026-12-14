package store

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/ent"
	"github.com/dotwaffle/beamers/ent/eventgrant"
	"github.com/dotwaffle/beamers/internal/systemactor"
	"github.com/dotwaffle/beamers/internal/viewer"
)

// readPoolProbe names one read-only load that attendees and crew consoles
// issue while the single writer connection is busy with a live command.
type readPoolProbe struct {
	name string
	load func(context.Context, *SQLite, int) error
}

func TestReadOnlyLoadsDoNotQueueBehindTheWriter(t *testing.T) {
	t.Parallel()
	probes := []readPoolProbe{
		{
			name: "public Schedule",
			load: func(ctx context.Context, installationStore *SQLite, _ int) error {
				_, err := installationStore.Rundown().LoadPublicSchedule(ctx)
				return err
			},
		},
		{
			name: "crew Rundown",
			load: func(ctx context.Context, installationStore *SQLite, eventID int) error {
				_, err := installationStore.LoadCrewRundown(ctx, eventID)
				return err
			},
		},
		{
			name: "Display Locations",
			load: func(ctx context.Context, installationStore *SQLite, eventID int) error {
				_, err := installationStore.Rundown().LoadDisplayLocations(ctx, eventID)
				return err
			},
		},
		{
			name: "Display statuses",
			load: func(ctx context.Context, installationStore *SQLite, _ int) error {
				_, _, err := installationStore.Displays().ListDisplayStatuses(ctx)
				return err
			},
		},
	}
	for _, probe := range probes {
		t.Run(probe.name, func(t *testing.T) {
			t.Parallel()
			installationStore := openEventTestInstallation(t)
			now := time.Date(2026, time.July, 23, 18, 0, 0, 0, time.UTC)
			administrator := bootstrapEventTestAdministrator(t, installationStore, now)
			ctx := viewer.NewContext(hostMaintenanceContext(t.Context()), viewer.Identity{
				AccountID: administrator.ID, Administrator: true,
			})
			event := createEventTestEvent(
				t, installationStore, ctx, administrator.ID, "FOSDEM 2026", now,
			)
			grantEventTestRole(
				t, installationStore, ctx, administrator.ID, event.ID,
				administrator.ID, eventgrant.RoleProducer, now,
			)
			ctx = viewer.NewContext(ctx, viewer.Identity{
				AccountID: administrator.ID, Administrator: true,
				EventRoles: map[int]viewer.Role{event.ID: viewer.Role(eventgrant.RoleProducer)},
			})
			busy, err := installationStore.client.Tx(hostMaintenanceContext(t.Context()))
			if err != nil {
				t.Fatalf("occupy writer connection: %v", err)
			}
			t.Cleanup(func() {
				_ = busy.Rollback()
			})
			deadline, cancel := context.WithTimeout(ctx, 5*time.Second)
			t.Cleanup(cancel)
			if err := probe.load(deadline, installationStore, event.ID); err != nil {
				t.Fatalf("load %s while the writer is busy: %v", probe.name, err)
			}
		})
	}
}

// TestSessionLookupDoesNotQueueBehindTheWriter proves that the reads of
// every authenticated request use the reader pool. Each Crew page and each
// Operations request looks up its session and the Event Grants of its
// Account, and each Crew page shell reads Reduced Effects. On the writer they
// waited for every pending Display acknowledgment.
func TestSessionLookupDoesNotQueueBehindTheWriter(t *testing.T) {
	t.Parallel()
	installationStore := openEventTestInstallation(t)
	now := time.Date(2026, time.July, 23, 18, 0, 0, 0, time.UTC)
	administrator := bootstrapEventTestAdministrator(t, installationStore, now)
	ctx := viewer.NewContext(t.Context(), viewer.Identity{
		AccountID: administrator.ID, Administrator: true,
	})
	event := createEventTestEvent(
		t, installationStore, ctx, administrator.ID, "FOSDEM 2026", now,
	)
	grantEventTestRole(
		t, installationStore, ctx, administrator.ID, event.ID,
		administrator.ID, eventgrant.RoleProducer, now,
	)
	if err := installationStore.Access().SetAccountReducedEffects(ctx, administrator.ID, true); err != nil {
		t.Fatalf("set Reduced Effects: %v", err)
	}

	busy, err := installationStore.client.Tx(hostMaintenanceContext(t.Context()))
	if err != nil {
		t.Fatalf("occupy writer connection: %v", err)
	}
	deadline, cancel := context.WithTimeout(
		systemactor.NewContext(t.Context(), systemactor.PublicVisitor), 5*time.Second,
	)
	found, findErr := installationStore.Access().FindAccountSession(deadline, strings.Repeat("b", 64), now)
	reduced, reducedErr := installationStore.Access().AccountReducedEffects(deadline, administrator.ID)
	cancel()
	if rollbackErr := busy.Rollback(); rollbackErr != nil {
		t.Fatalf("release writer connection: %v", rollbackErr)
	}
	if findErr != nil {
		t.Fatalf("find the session while the writer is busy: %v", findErr)
	}
	if found.ID != administrator.ID || found.EventRoles[event.ID] != viewer.Role(eventgrant.RoleProducer) {
		t.Fatalf("session lookup = Account %d with roles %v, want Account %d with the Producer grant",
			found.ID, found.EventRoles, administrator.ID)
	}
	if reducedErr != nil || !reduced {
		t.Fatalf("Reduced Effects while the writer is busy = %v, %v; want true", reduced, reducedErr)
	}
}

// TestSessionLookupReadsOneSnapshot proves that a session lookup sees one
// committed state. A commit that changes the authority of the Account and
// revokes the session in one transaction lands between the session read and
// a later read of the lookup. The lookup must return the state before the
// commit or refuse the session. An active session with the authority of the
// later commit is a state that never existed.
func TestSessionLookupReadsOneSnapshot(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		// intercept runs commit before the read that the case names.
		intercept func(*SQLite, ent.Interceptor)
		change    string
		// stale reports whether the lookup mixed the session with the change.
		stale func(AccountCredential, int) bool
	}{
		{
			name: "Account read",
			intercept: func(installationStore *SQLite, interceptor ent.Interceptor) {
				installationStore.reader.Account.Intercept(interceptor)
			},
			change: "UPDATE accounts SET administrator = 0 WHERE id = ?",
			stale: func(found AccountCredential, _ int) bool {
				return !found.Administrator
			},
		},
		{
			name: "Event Grant read",
			intercept: func(installationStore *SQLite, interceptor ent.Interceptor) {
				installationStore.reader.EventGrant.Intercept(interceptor)
			},
			change: "DELETE FROM event_grants WHERE account_id = ?",
			stale: func(found AccountCredential, eventID int) bool {
				_, granted := found.EventRoles[eventID]
				return !granted
			},
		},
	}
	for _, snapshotCase := range cases {
		t.Run(snapshotCase.name, func(t *testing.T) {
			t.Parallel()
			installationStore := openEventTestInstallation(t)
			now := time.Date(2026, time.July, 23, 18, 0, 0, 0, time.UTC)
			administrator := bootstrapEventTestAdministrator(t, installationStore, now)
			ctx := viewer.NewContext(t.Context(), viewer.Identity{
				AccountID: administrator.ID, Administrator: true,
			})
			event := createEventTestEvent(t, installationStore, ctx, administrator.ID, "FOSDEM 2026", now)
			grantEventTestRole(
				t, installationStore, ctx, administrator.ID, event.ID,
				administrator.ID, eventgrant.RoleProducer, now,
			)
			sessionHash := strings.Repeat("b", 64)

			var commitOnce sync.Once
			var commitErr error
			snapshotCase.intercept(installationStore, ent.InterceptFunc(func(next ent.Querier) ent.Querier {
				return ent.QuerierFunc(func(queryCtx context.Context, query ent.Query) (ent.Value, error) {
					commitOnce.Do(func() {
						commitErr = commitAuthorityChangeWithRevocation(
							queryCtx, installationStore, snapshotCase.change, administrator.ID, sessionHash,
						)
					})
					return next.Query(queryCtx, query)
				})
			}))

			lookupCtx := systemactor.NewContext(t.Context(), systemactor.PublicVisitor)
			found, err := installationStore.Access().FindAccountSession(lookupCtx, sessionHash, now)
			if commitErr != nil {
				t.Fatalf("commit between the reads of the lookup: %v", commitErr)
			}
			switch {
			case errors.Is(err, ErrInvalidSession):
			case err != nil:
				t.Fatalf("find the session: %v", err)
			case snapshotCase.stale(found, event.ID):
				t.Fatal("the lookup returned an active session with the authority of the commit that revoked it")
			}
			// The commit landed during the lookup, so the next lookup refuses.
			if _, err = installationStore.Access().FindAccountSession(
				lookupCtx, sessionHash, now,
			); !errors.Is(err, ErrInvalidSession) {
				t.Fatalf("lookup after the commit = %v, want %v", err, ErrInvalidSession)
			}
		})
	}
}

// commitAuthorityChangeWithRevocation changes the authority of an Account
// and revokes one of its sessions in one writer transaction, as an
// authority change does.
func commitAuthorityChangeWithRevocation(
	ctx context.Context,
	installationStore *SQLite,
	change string,
	accountID int,
	sessionHash string,
) error {
	transaction, err := installationStore.database.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if _, err = transaction.ExecContext(ctx, change, accountID); err != nil {
		return errors.Join(err, transaction.Rollback())
	}
	if _, err = transaction.ExecContext(ctx,
		"UPDATE account_sessions SET revoked_at = '2026-07-23 18:00:00' WHERE token_hash = ?",
		sessionHash); err != nil {
		return errors.Join(err, transaction.Rollback())
	}
	return transaction.Commit()
}
