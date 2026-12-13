package store

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"entgo.io/ent/dialect/sql"

	"github.com/dotwaffle/beamers/ent/auditentry"
	"github.com/dotwaffle/beamers/ent/eventgrant"
	"github.com/dotwaffle/beamers/internal/viewer"
)

func TestEventAndGrantChangesCreateAuditEntries(t *testing.T) {
	t.Parallel()
	installation := openEventTestInstallation(t)
	now := time.Date(2026, time.July, 22, 12, 0, 0, 0, time.UTC)
	administrator := bootstrapEventTestAdministrator(t, installation, now)
	administratorContext := viewer.NewContext(hostMaintenanceContext(t.Context()), viewer.Identity{
		AccountID: administrator.ID, Administrator: true,
	})
	producer, err := createAccountCommand(t, installation, administratorContext, CreateAccountParams{
		ActorAccountID: administrator.ID,
		Name:           "Pat Producer",
		NormalizedName: "pat producer",
		PasswordHash:   "password hash",
		Now:            now.Add(time.Minute),
		CommandID:      "create-account-pat",
		PayloadHash:    strings.Repeat("c", 64),
	})
	if err != nil {
		t.Fatalf("create Producer Account: %v", err)
	}
	createdEvent, err := createEventCommand(t, installation, administratorContext, CreateEventParams{
		ActorAccountID:   administrator.ID,
		Name:             "Revision 2026",
		PlannedStartDate: "2026-08-21", PlannedEndDate: "2026-08-23",
		Timezone: "Europe/Berlin", EventLocale: "de-DE",
		ContentLanguage: "en-GB", EventDayBoundary: "06:00",
		TargetAdjustmentPresetsSeconds: []int{-120, 180},
		Now:                            now.Add(2 * time.Minute),
		CommandID:                      "create-event-revision", PayloadHash: strings.Repeat("d", 64),
	})
	if err != nil {
		t.Fatalf("create Event: %v", err)
	}
	if got := createdEvent.TargetAdjustmentPresets; got != "[-120,180]" {
		t.Fatalf("Adjust Target presets = %q, want [-120,180]", got)
	}
	_, grantErr := grantEventAccessCommand(t, installation, administratorContext, GrantEventAccessParams{
		ActorAccountID: administrator.ID,
		EventID:        createdEvent.ID,
		AccountID:      producer.ID,
		Role:           string(eventgrant.RoleProducer),
		Now:            now.Add(3 * time.Minute),
		CommandID:      "grant-pat-producer", PayloadHash: strings.Repeat("e", 64),
	})
	if grantErr != nil {
		t.Fatalf("grant Producer access: %v", grantErr)
	}

	entries, err := installation.client.AuditEntry.Query().
		Order(auditentry.ByID(sql.OrderAsc())).
		All(administratorContext)
	if err != nil {
		t.Fatalf("read Audit Entries: %v", err)
	}
	wantActions := []string{"CreateAccount", "CreateEvent", "CreateEventGrant"}
	if len(entries) != len(wantActions) {
		t.Fatalf("Audit Entry count = %d, want %d", len(entries), len(wantActions))
	}
	for index, want := range wantActions {
		if entries[index].Action != want || entries[index].Result != auditentry.ResultSucceeded {
			t.Errorf("Audit Entry %d = %s/%s, want %s/Succeeded", index, entries[index].Action, entries[index].Result, want)
		}
		if entries[index].ActorAccountID != administrator.ID {
			t.Errorf("Audit Entry %d actor = %d, want %d", index, entries[index].ActorAccountID, administrator.ID)
		}
	}
}

func TestEventCreationAssignsUniqueHumanReadableSlugs(t *testing.T) {
	t.Parallel()
	installation := openEventTestInstallation(t)
	now := time.Date(2026, time.July, 22, 12, 0, 0, 0, time.UTC)
	administrator := bootstrapEventTestAdministrator(t, installation, now)
	ctx := viewer.NewContext(hostMaintenanceContext(t.Context()), viewer.Identity{
		AccountID: administrator.ID, Administrator: true,
	})
	params := CreateEventParams{
		ActorAccountID:   administrator.ID,
		Name:             "Summer Showcase!",
		PlannedStartDate: "2026-08-21", PlannedEndDate: "2026-08-23",
		Timezone: "Europe/Berlin", EventLocale: "en-GB", EventDayBoundary: "00:00",
		Now: now, CommandID: "create-slug-1", PayloadHash: strings.Repeat("a", 64),
	}
	first, err := createEventCommand(t, installation, ctx, params)
	if err != nil {
		t.Fatalf("create first Event: %v", err)
	}
	params.CommandID = "create-slug-2"
	params.PayloadHash = strings.Repeat("b", 64)
	second, err := createEventCommand(t, installation, ctx, params)
	if err != nil {
		t.Fatalf("create second Event: %v", err)
	}
	if first.PublicSlug != "summer-showcase" ||
		second.PublicSlug != "summer-showcase-2" {
		t.Fatalf("Event Slugs = %q, %q", first.PublicSlug, second.PublicSlug)
	}
	if got := eventSlug("東京大会"); got != "東京大会" {
		t.Fatalf("Unicode Event Slug = %q, want 東京大会", got)
	}
	if got := eventSlug("Cafe\u0301"); got != "cafe\u0301" {
		t.Fatalf("combining-mark Event Slug = %q, want café", got)
	}
	longName := strings.Repeat("界", 200)
	if got := eventSlug(longName); got != longName {
		t.Fatalf("long Unicode Event Slug has %d runes, want 200", utf8.RuneCountInString(got))
	}
}

func TestFirstPublicationAssignsSlugToMigratedEvent(t *testing.T) {
	t.Parallel()
	installation := openEventTestInstallation(t)
	legacy, err := installation.client.Event.Create().
		SetName("Imported Showcase").
		SetPlannedStartDate("2026-08-21").
		SetPlannedEndDate("2026-08-23").
		SetTimezone("Europe/Berlin").
		SetEventLocale("en-GB").
		SetEventDayBoundary("00:00").
		Save(hostMaintenanceContext(t.Context()))
	if err != nil {
		t.Fatalf("create migrated Event fixture: %v", err)
	}
	transaction, err := installation.BeginCommand(hostMaintenanceContext(t.Context()))
	if err != nil {
		t.Fatalf("begin Event update: %v", err)
	}
	defer func() { _ = transaction.Rollback() }()
	updated, err := transaction.Events().UpdateEvent(hostMaintenanceContext(t.Context()), UpdateEventParams{
		EventID: legacy.ID, Name: legacy.Name, Public: true,
		PlannedStartDate: legacy.PlannedStartDate, PlannedEndDate: legacy.PlannedEndDate,
		Timezone: legacy.Timezone, EventLocale: legacy.EventLocale,
		EventDayBoundary: legacy.EventDayBoundary, ExpectedRevision: legacy.Revision,
	})
	if err != nil {
		t.Fatalf("publish migrated Event: %v", err)
	}
	if err = transaction.Commit(); err != nil {
		t.Fatalf("commit migrated Event publication: %v", err)
	}
	if updated.PublicSlug != "imported-showcase" || !updated.Public {
		t.Fatalf("published migrated Event = %+v", updated)
	}
}

func TestEventSlugAliasesShareNamespaceAndPermitWarnedReuse(t *testing.T) {
	t.Parallel()
	installation := openEventTestInstallation(t)
	now := time.Date(2026, time.July, 22, 12, 0, 0, 0, time.UTC)
	administrator := bootstrapEventTestAdministrator(t, installation, now)
	ctx := viewer.NewContext(hostMaintenanceContext(t.Context()), viewer.Identity{
		AccountID: administrator.ID, Administrator: true,
	})
	create := func(name, commandID string) Event {
		t.Helper()
		created, err := createEventCommand(t, installation, ctx, CreateEventParams{
			ActorAccountID: administrator.ID, Name: name,
			PlannedStartDate: "2026-08-21", PlannedEndDate: "2026-08-23",
			Timezone: "Europe/Berlin", EventLocale: "en-GB", EventDayBoundary: "00:00",
			Now: now, CommandID: commandID, PayloadHash: commandID,
		})
		if err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		return created
	}
	updateSlug := func(found Event, slug string) (Event, error) {
		t.Helper()
		transaction, err := installation.BeginCommand(ctx)
		if err != nil {
			t.Fatalf("begin Event Slug update: %v", err)
		}
		defer func() { _ = transaction.Rollback() }()
		updated, err := transaction.Events().UpdateEvent(hostMaintenanceContext(ctx), UpdateEventParams{
			EventID: found.ID, Name: found.Name, Public: true, PublicSlug: slug,
			PlannedStartDate: found.PlannedStartDate, PlannedEndDate: found.PlannedEndDate,
			Timezone: found.Timezone, EventLocale: found.EventLocale,
			EventDayBoundary: found.EventDayBoundary, ExpectedRevision: found.Revision,
		})
		if err != nil {
			return Event{}, err
		}
		if err = transaction.Commit(); err != nil {
			t.Fatalf("commit Event Slug update: %v", err)
		}
		return updated, nil
	}

	first := create("Summer Showcase", "create-summer")
	second := create("Winter Showcase", "create-winter")
	first, err := updateSlug(first, first.PublicSlug)
	if err != nil {
		t.Fatalf("publish Event under initial Slug: %v", err)
	}
	renamed, err := updateSlug(first, "autumn-showcase")
	if err != nil {
		t.Fatalf("rename Event Slug: %v", err)
	}
	resolved, alias, err := installation.Events().FindPublicEvent(hostMaintenanceContext(t.Context()), "summer-showcase")
	if err != nil || !alias || resolved.ID != first.ID || resolved.PublicSlug != "autumn-showcase" {
		t.Fatalf("resolve retained Event Slug Alias = %+v, alias=%t, err=%v", resolved, alias, err)
	}
	aliases, err := installation.Events().ListEventSlugAliases(ctx)
	if err != nil || len(aliases) != 1 || aliases[0].Slug != "summer-showcase" {
		t.Fatalf("Event Slug Aliases = %+v, err=%v", aliases, err)
	}
	if _, err = updateSlug(second, "summer-showcase"); !errors.Is(err, ErrEventSlugUnavailable) {
		t.Fatalf("reuse retained Event Slug Alias error = %v, want %v", err, ErrEventSlugUnavailable)
	}
	transaction, err := installation.BeginCommand(ctx)
	if err != nil {
		t.Fatalf("begin Event Slug Alias pruning: %v", err)
	}
	if _, err = transaction.Events().PruneEventSlugAlias(ctx, aliases[0].ID); err != nil {
		t.Fatalf("prune Event Slug Alias: %v", err)
	}
	if err = transaction.Commit(); err != nil {
		t.Fatalf("commit Event Slug Alias pruning: %v", err)
	}
	reused, err := updateSlug(second, "summer-showcase")
	if err != nil || reused.PublicSlug != "summer-showcase" {
		t.Fatalf("reuse pruned Event Slug Alias = %+v, err=%v", reused, err)
	}
	resolved, alias, err = installation.Events().FindPublicEvent(hostMaintenanceContext(t.Context()), "summer-showcase")
	if err != nil || alias || resolved.ID != second.ID {
		t.Fatalf("resolve reused current Event Slug = %+v, alias=%t, err=%v", resolved, alias, err)
	}
	if _, alias, err = installation.Events().FindPublicEvent(hostMaintenanceContext(t.Context()), renamed.PublicSlug); err != nil || alias {
		t.Fatalf("resolve renamed current Event Slug alias=%t, err=%v", alias, err)
	}
}

func TestEventCommandRetryReturnsOriginalOutcomeAndConflictIsAudited(t *testing.T) {
	t.Parallel()
	installation := openEventTestInstallation(t)
	now := time.Date(2026, time.July, 22, 12, 0, 0, 0, time.UTC)
	administrator := bootstrapEventTestAdministrator(t, installation, now)
	ctx := viewer.NewContext(hostMaintenanceContext(t.Context()), viewer.Identity{
		AccountID: administrator.ID, Administrator: true,
	})
	params := CreateEventParams{
		ActorAccountID: administrator.ID, CommandID: "create-event-retry",
		PayloadHash: strings.Repeat("a", 64), Name: "Revision 2026",
		PlannedStartDate: "2026-08-21", PlannedEndDate: "2026-08-23",
		Timezone: "Europe/Berlin", EventLocale: "de-DE", EventDayBoundary: "00:00", Now: now,
	}
	first, err := createEventCommand(t, installation, ctx, params)
	if err != nil {
		t.Fatalf("create Event: %v", err)
	}
	retry, err := createEventCommand(t, installation, ctx, params)
	if err != nil {
		t.Fatalf("retry Event creation: %v", err)
	}
	if !reflect.DeepEqual(retry, first) {
		t.Errorf("retry outcome = %+v, want original %+v", retry, first)
	}
	params.PayloadHash = strings.Repeat("b", 64)
	_, conflictErr := createEventCommand(t, installation, ctx, params)
	if !errors.Is(conflictErr, ErrCommandConflict) {
		t.Fatalf("conflicting retry error = %v, want %v", conflictErr, ErrCommandConflict)
	}

	eventCount, err := installation.client.Event.Query().Count(hostMaintenanceContext(t.Context()))
	if err != nil {
		t.Fatalf("count Events: %v", err)
	}
	receiptCount, err := installation.client.CommandReceipt.Query().Count(hostMaintenanceContext(t.Context()))
	if err != nil {
		t.Fatalf("count Command Receipts: %v", err)
	}
	auditCount, err := installation.client.AuditEntry.Query().Count(ctx)
	if err != nil {
		t.Fatalf("count Audit Entries: %v", err)
	}
	if eventCount != 1 || receiptCount != 1 || auditCount != 2 {
		t.Errorf(
			"Events/receipts/audits = %d/%d/%d, want 1/1/2",
			eventCount, receiptCount, auditCount,
		)
	}
}

func TestRejectedCommandRetryKeepsOneAuditWithDomainTarget(t *testing.T) {
	t.Parallel()
	installation := openEventTestInstallation(t)
	now := time.Date(2026, time.July, 22, 12, 0, 0, 0, time.UTC)
	administrator := bootstrapEventTestAdministrator(t, installation, now)
	ctx := viewer.NewContext(hostMaintenanceContext(t.Context()), viewer.Identity{
		AccountID: administrator.ID, Administrator: true,
	})

	for attempt := range 2 {
		transaction, err := installation.BeginCommand(ctx)
		if err != nil {
			t.Fatalf("begin rejected command attempt %d: %v", attempt+1, err)
		}
		identity := CommandIdentity{
			ActorAccountID: administrator.ID, CommandID: "grant-invalid-role",
			PayloadHash: strings.Repeat("f", 64), Action: "CreateEventGrant",
			TargetType: "EventGrant", TargetID: "7:11", Now: now,
		}
		_, retry, err := transaction.LookupReceipt(ctx, identity)
		if err != nil {
			t.Fatalf("lookup rejected command attempt %d: %v", attempt+1, err)
		}
		if !retry {
			if err := transaction.RecordRejection(ctx, identity, CommandRejection{Code: "producer_required"}); err != nil {
				t.Fatalf("record rejected command attempt %d: %v", attempt+1, err)
			}
			if err := transaction.Commit(); err != nil {
				t.Fatalf("commit rejected command attempt %d: %v", attempt+1, err)
			}
		} else if err := transaction.Rollback(); err != nil {
			t.Fatalf("rollback rejected retry attempt %d: %v", attempt+1, err)
		}
		if retry != (attempt == 1) {
			t.Errorf("attempt %d retry = %t, want %t", attempt+1, retry, attempt == 1)
		}
	}

	entries, err := installation.client.AuditEntry.Query().All(ctx)
	if err != nil {
		t.Fatalf("read rejected Audit Entry: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("rejected Audit Entry count = %d, want 1", len(entries))
	}
	entry := entries[0]
	if entry.Result != auditentry.ResultRejected ||
		entry.TargetType != "EventGrant" || entry.TargetID != "7:11" {
		t.Errorf(
			"rejected Audit Entry = %s %s/%s, want Rejected EventGrant/7:11",
			entry.Result, entry.TargetType, entry.TargetID,
		)
	}
}

func createEventTestEvent(
	t *testing.T,
	installation *SQLite,
	ctx context.Context,
	administratorID int,
	name string,
	now time.Time,
) Event {
	t.Helper()
	created, err := createEventCommand(t, installation, ctx, CreateEventParams{
		ActorAccountID: administratorID, Name: name,
		PlannedStartDate: "2026-08-21", PlannedEndDate: "2026-08-23",
		Timezone: "Europe/Berlin", EventLocale: "de-DE", EventDayBoundary: "00:00", Now: now,
		CommandID:   "create-event-" + strings.ReplaceAll(strings.ToLower(name), " ", "-"),
		PayloadHash: strings.Repeat("b", 64),
	})
	if err != nil {
		t.Fatalf("create %s: %v", name, err)
	}
	return created
}

func grantEventTestRole(
	t *testing.T,
	installation *SQLite,
	ctx context.Context,
	administratorID int,
	eventID int,
	accountID int,
	role eventgrant.Role,
	now time.Time,
) {
	t.Helper()
	if _, err := grantEventAccessCommand(t, installation, ctx, GrantEventAccessParams{
		ActorAccountID: administratorID, EventID: eventID, AccountID: accountID,
		Role: string(role), Now: now,
		CommandID:   "grant-" + strconv.Itoa(eventID) + "-" + strconv.Itoa(accountID),
		PayloadHash: strings.Repeat("c", 64),
	}); err != nil {
		t.Fatalf("grant %s role: %v", role, err)
	}
}

func createEventCommand(
	t *testing.T,
	installation *SQLite,
	ctx context.Context,
	params CreateEventParams,
) (Event, error) {
	t.Helper()
	identity := CommandIdentity{
		ActorAccountID: params.ActorAccountID, CommandID: params.CommandID,
		PayloadHash: params.PayloadHash, Action: "CreateEvent", TargetType: "Event", Now: params.Now,
	}
	return executeTestCommand(t, installation, ctx, identity, func(transaction *CommandTx) (Event, error) {
		return transaction.Events().CreateEvent(ctx, params)
	}, func(created Event) string { return strconv.Itoa(created.ID) })
}

func createAccountCommand(
	t *testing.T,
	installation *SQLite,
	ctx context.Context,
	params CreateAccountParams,
) (AccountCredential, error) {
	t.Helper()
	identity := CommandIdentity{
		ActorAccountID: params.ActorAccountID, CommandID: params.CommandID,
		PayloadHash: params.PayloadHash, Action: "CreateAccount", TargetType: "Account", Now: params.Now,
	}
	return executeTestCommand(t, installation, ctx, identity, func(transaction *CommandTx) (AccountCredential, error) {
		return transaction.Access().CreateAccount(ctx, params)
	}, func(created AccountCredential) string { return strconv.Itoa(created.ID) })
}

func grantEventAccessCommand(
	t *testing.T,
	installation *SQLite,
	ctx context.Context,
	params GrantEventAccessParams,
) (EventGrant, error) {
	t.Helper()
	identity := CommandIdentity{
		ActorAccountID: params.ActorAccountID, CommandID: params.CommandID,
		PayloadHash: params.PayloadHash, Action: "CreateEventGrant", TargetType: "EventGrant",
		TargetID: strconv.Itoa(params.EventID) + ":" + strconv.Itoa(params.AccountID), Now: params.Now,
	}
	return executeTestCommand(t, installation, ctx, identity, func(transaction *CommandTx) (EventGrant, error) {
		return transaction.Events().GrantEventAccess(ctx, params)
	}, nil)
}

func executeTestCommand[T any](
	t *testing.T,
	installation *SQLite,
	ctx context.Context,
	identity CommandIdentity,
	mutate func(*CommandTx) (T, error),
	targetID func(T) string,
) (T, error) {
	t.Helper()
	var zero T
	transaction, err := installation.BeginCommand(ctx)
	if err != nil {
		return zero, err
	}
	defer func() { _ = transaction.Rollback() }()
	outcome, retry, err := transaction.LookupReceipt(ctx, identity)
	if errors.Is(err, ErrCommandConflict) {
		if commitErr := transaction.CommitConflict(ctx, identity); commitErr != nil {
			return zero, commitErr
		}
		return zero, ErrCommandConflict
	}
	if err != nil {
		return zero, err
	}
	if retry {
		var original T
		if decodeErr := DecodeCommandReceipt(outcome, &original); decodeErr != nil {
			return zero, decodeErr
		}
		return original, nil
	}
	result, err := mutate(transaction)
	if err != nil {
		return zero, err
	}
	if targetID != nil {
		identity.TargetID = targetID(result)
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		return zero, err
	}
	if err := transaction.RecordOutcome(ctx, identity, string(encoded), false); err != nil {
		return zero, err
	}
	if err := transaction.Commit(); err != nil {
		return zero, err
	}
	return result, nil
}

func openEventTestInstallation(t *testing.T) *SQLite {
	t.Helper()
	dataDir := t.TempDir()
	if err := Initialize(hostMaintenanceContext(t.Context()), dataDir); err != nil {
		t.Fatalf("initialize Event database: %v", err)
	}
	installation, err := Open(hostMaintenanceContext(t.Context()), dataDir)
	if err != nil {
		t.Fatalf("open Event database: %v", err)
	}
	if startupErr := installation.StartupError(); startupErr != nil {
		_ = installation.Close()
		t.Fatalf("open Event database in recovery mode: %v", startupErr)
	}
	t.Cleanup(func() {
		if err := installation.Close(); err != nil {
			t.Errorf("close Event database: %v", err)
		}
	})
	return installation
}

func bootstrapEventTestAdministrator(
	t *testing.T,
	installation *SQLite,
	now time.Time,
) AccountCredential {
	t.Helper()
	bootstrapHash := strings.Repeat("a", 64)
	if err := installation.IssueBootstrap(hostMaintenanceContext(t.Context()), bootstrapHash, now, now.Add(time.Minute)); err != nil {
		t.Fatalf("issue bootstrap: %v", err)
	}
	administrator, err := installation.BootstrapAdministrator(
		hostMaintenanceContext(t.Context()),
		BootstrapAdministratorParams{
			BootstrapHash: bootstrapHash, Name: "Ada Admin", NormalizedName: "ada admin",
			PasswordHash: "password hash", SessionHash: strings.Repeat("b", 64),
			Now: now, SessionExpiry: now.Add(time.Hour),
		},
	)
	if err != nil {
		t.Fatalf("bootstrap Administrator: %v", err)
	}
	return administrator
}
