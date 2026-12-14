// Package prizegivingtest builds a Live Ceremony with a Locked Prizegiving
// plan over a real store, for the tests of the timed Reveal publication.
package prizegivingtest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	// The ent runtime registers the schema hooks of the store.
	_ "github.com/dotwaffle/beamers/ent/runtime"
	"github.com/dotwaffle/beamers/internal/activation"
	"github.com/dotwaffle/beamers/internal/auth"
	"github.com/dotwaffle/beamers/internal/events"
	"github.com/dotwaffle/beamers/internal/prizegivingvalue"
	"github.com/dotwaffle/beamers/internal/programcontrol"
	"github.com/dotwaffle/beamers/internal/results"
	"github.com/dotwaffle/beamers/internal/rundown"
	"github.com/dotwaffle/beamers/internal/sessioncontrol"
	"github.com/dotwaffle/beamers/internal/store"
	"github.com/dotwaffle/beamers/internal/systemactor"
	"github.com/dotwaffle/beamers/internal/viewer"
)

// Start is the first value of the fake wall clock.
var Start = time.Date(2026, 8, 21, 14, 0, 0, 0, time.UTC)

// Clock is a fake wall clock that is safe for concurrent use.
type Clock struct {
	mu   sync.Mutex
	now  time.Time
	read chan struct{}
}

// Now returns the clock value.
func (clock *Clock) Now() time.Time {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	if clock.read != nil {
		close(clock.read)
		clock.read = nil
	}
	return clock.now
}

// NextRead returns a channel that closes at the next read of the clock.
func (clock *Clock) NextRead() <-chan struct{} {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	clock.read = make(chan struct{})
	return clock.read
}

// Set sets the clock value.
func (clock *Clock) Set(value time.Time) {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	clock.now = value
}

// Add moves the clock by step and returns the new value.
func (clock *Clock) Add(step time.Duration) time.Time {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	clock.now = clock.now.Add(step)
	return clock.now
}

// Options selects the shape of a Fixture.
type Options struct {
	// Policy is the release policy. The default is ProgressiveOnReveal.
	Policy results.ReleasePolicy
	// Reversed sets the publication order [B, A] for the stage sequence
	// [A, B].
	Reversed bool
	// Ceremonies is the number of Live Ceremonies. The default is 1.
	Ceremonies int
	// Method is the Reveal method of each item. The default is
	// SequentialPodium, which takes 3 s.
	Method results.RevealMethod
	// SecondHall adds the Location "Hall M" to the first Ceremony, with
	// its own Lane and the Competition SecondHallCompetition, which is not
	// in the plan.
	SecondHall bool
}

// Ceremony is one Live Ceremony of a Fixture, with the Competitions A and B
// of its stage sequence [A, B].
type Ceremony struct {
	ID           int
	Competitions [2]int
}

// Fixture is one Active Event with Live Ceremonies over a real store.
type Fixture struct {
	DataDir    string
	Storage    *store.SQLite
	Actor      auth.Account
	EventID    int
	Clock      *Clock
	Results    *results.Service
	Program    *programcontrol.Service
	Sessions   *sessioncontrol.Service
	Ceremonies []Ceremony
	// SecondHallCompetition is the Competition in "Hall M" when the
	// option SecondHall is set.
	SecondHallCompetition int
	// Publications counts the calls of the publication callback of the
	// Results service.
	Publications atomic.Int64
	// DisplayNotifications and ProgramNotifications count the hub
	// notifications of all services.
	DisplayNotifications atomic.Int64
	ProgramNotifications atomic.Int64
	commands             atomic.Int64
}

// Open builds a Fixture. Each Ceremony is Live, its plan is Locked, and the
// actor owns its Program Channel.
func Open(tb testing.TB, options Options) *Fixture {
	tb.Helper()
	if options.Ceremonies == 0 {
		options.Ceremonies = 1
	}
	if options.Policy == "" {
		options.Policy = results.ResultsProgressiveOnReveal
	}
	if options.Method == "" {
		options.Method = results.RevealSequentialPodium
	}
	fixture := &Fixture{DataDir: tb.TempDir(), Clock: &Clock{now: Start}}
	host := systemactor.NewContext(tb.Context(), systemactor.HostMaintenance)
	if err := store.Initialize(host, fixture.DataDir); err != nil {
		tb.Fatalf("initialize storage: %v", err)
	}
	storage, err := store.Open(host, fixture.DataDir)
	if err != nil {
		tb.Fatalf("open storage: %v", err)
	}
	fixture.Storage = storage
	tb.Cleanup(func() {
		if closeErr := fixture.Storage.Close(); closeErr != nil {
			tb.Errorf("close storage: %v", closeErr)
		}
	})
	fixture.bootstrap(tb)
	fixture.publishSessions(tb, options.Ceremonies, options.SecondHall)
	fixture.NewServices(tb)
	for index := range fixture.Ceremonies {
		fixture.lockPlan(tb, index, options)
	}
	fixture.activate(tb)
	for index, ceremony := range fixture.Ceremonies {
		if _, err := fixture.Sessions.Start(tb.Context(), fixture.Actor, sessioncontrol.StartInput{
			EventID: fixture.EventID, SessionID: ceremony.ID,
			CommandID: "start-ceremony-" + strconv.Itoa(index),
		}); err != nil {
			tb.Fatalf("start Ceremony: %v", err)
		}
		if _, err := fixture.Program.Control(tb.Context(), fixture.Actor, programcontrol.ControlInput{
			EventID: fixture.EventID, SessionID: ceremony.ID,
			Action: programcontrol.ControlClaim, CommandID: "claim-ceremony-" + strconv.Itoa(index),
		}); err != nil {
			tb.Fatalf("claim Program Channel: %v", err)
		}
	}
	return fixture
}

// NewServices builds the Results, Program, and Session services again, as
// a process start does. Program Channel ownership is lost.
func (fixture *Fixture) NewServices(tb testing.TB) {
	tb.Helper()
	notifyDisplays := func() { fixture.DisplayNotifications.Add(1) }
	notifyProgram := func() { fixture.ProgramNotifications.Add(1) }
	resultsService, err := results.New(fixture.Storage, fixture.Clock.Now, func() {
		fixture.Publications.Add(1)
		notifyDisplays()
		notifyProgram()
	})
	if err != nil {
		tb.Fatalf("create Results service: %v", err)
	}
	fixture.Results = resultsService
	fixture.Program, err = programcontrol.New(
		fixture.Storage, resultsService, fixture.Clock.Now, notifyDisplays, notifyProgram, nil,
	)
	if err != nil {
		tb.Fatalf("create Program control: %v", err)
	}
	fixture.Sessions, err = sessioncontrol.New(
		fixture.Storage, resultsService, fixture.Clock.Now, notifyDisplays, nil,
	)
	if err != nil {
		tb.Fatalf("create Session control: %v", err)
	}
}

// CommandID returns a new crew command ID with prefix.
func (fixture *Fixture) CommandID(prefix string) string {
	return prefix + "-" + strconv.FormatInt(fixture.commands.Add(1), 10)
}

// Current returns the Program state of one Ceremony with no write.
func (fixture *Fixture) Current(tb testing.TB, ceremony int) programcontrol.State {
	tb.Helper()
	state, err := fixture.Program.Current(tb.Context(), fixture.Actor, fixture.EventID, fixture.Ceremonies[ceremony].ID)
	if err != nil {
		tb.Fatalf("load Program state: %v", err)
	}
	return state
}

// Take takes the Preview of one Ceremony.
func (fixture *Fixture) Take(tb testing.TB, ceremony int) programcontrol.TakeResult {
	tb.Helper()
	state := fixture.Current(tb, ceremony)
	taken, err := fixture.Program.Take(tb.Context(), fixture.Actor, programcontrol.TakeInput{
		EventID: fixture.EventID, SessionID: fixture.Ceremonies[ceremony].ID,
		CommandID:               fixture.CommandID("take"),
		ExpectedRevision:        state.Channel.Revision,
		ExpectedControlRevision: state.ControlRevision,
		Item:                    state.Preview,
	})
	if err != nil {
		tb.Fatalf("Take Result: %v", err)
	}
	return taken
}

// TakeItem selects the Result of Competition competition (0 is A, 1 is B)
// of one Ceremony as Preview and takes it.
func (fixture *Fixture) TakeItem(tb testing.TB, ceremony, competition int) programcontrol.TakeResult {
	tb.Helper()
	sessionID := fixture.Ceremonies[ceremony].ID
	competitionID := fixture.Ceremonies[ceremony].Competitions[competition]
	state := fixture.Current(tb, ceremony)
	var selected programcontrol.Item
	for _, item := range state.Channel.Items {
		if item.Result != nil && item.Result.Ref.CompetitionSessionID == competitionID {
			selected = item
		}
	}
	if selected.Result == nil {
		tb.Fatalf("no Result Item for Competition %d", competitionID)
	}
	if _, err := fixture.Program.SelectPreview(tb.Context(), fixture.Actor, programcontrol.SelectPreviewInput{
		EventID: fixture.EventID, SessionID: sessionID, Item: selected,
		CommandID: fixture.CommandID("select"), ExpectedRevision: state.ControlRevision,
	}); err != nil {
		tb.Fatalf("select Preview: %v", err)
	}
	return fixture.Take(tb, ceremony)
}

// ResultAction returns the input of a Result action on the Program Output of
// one Ceremony, with the current guard values.
func (fixture *Fixture) ResultAction(
	tb testing.TB,
	ceremony int,
	action programcontrol.ResultAction,
) programcontrol.ResultActionInput {
	tb.Helper()
	state := fixture.Current(tb, ceremony)
	return programcontrol.ResultActionInput{
		EventID: fixture.EventID, SessionID: fixture.Ceremonies[ceremony].ID,
		CommandID:               fixture.CommandID(strings.ToLower(string(action))),
		Action:                  action,
		Item:                    state.Channel.Output,
		ExpectedProgramRevision: state.Channel.Revision,
		ExpectedControlRevision: state.ControlRevision,
	}
}

// Act runs one Result action on the Program Output of one Ceremony.
func (fixture *Fixture) Act(
	tb testing.TB,
	ceremony int,
	action programcontrol.ResultAction,
) programcontrol.TakeResult {
	tb.Helper()
	done, err := fixture.Program.ActOnResult(tb.Context(), fixture.Actor, fixture.ResultAction(tb, ceremony, action))
	if err != nil {
		tb.Fatalf("%s Result: %v", action, err)
	}
	return done
}

// TakeAndReveal takes the Preview of one Ceremony and starts its Reveal at
// the clock value.
func (fixture *Fixture) TakeAndReveal(tb testing.TB, ceremony int) programcontrol.TakeResult {
	tb.Helper()
	fixture.Take(tb, ceremony)
	return fixture.Act(tb, ceremony, programcontrol.ResultReveal)
}

// Publication returns the current Prizegiving publication of one Ceremony.
func (fixture *Fixture) Publication(tb testing.TB, ceremony int) store.ResultsPublication {
	tb.Helper()
	found, err := fixture.Storage.LoadResultsPublication(
		systemactor.NewContext(tb.Context(), systemactor.HostMaintenance),
		fixture.EventID, store.ResultsPublicationPrizegiving, fixture.Ceremonies[ceremony].ID,
	)
	if err != nil {
		tb.Fatalf("load Prizegiving publication: %v", err)
	}
	return found
}

// Count runs one count query on the database file.
func (fixture *Fixture) Count(tb testing.TB, query string, args ...any) int {
	tb.Helper()
	var count int
	fixture.withDatabase(tb, func(database *sql.DB) {
		if err := database.QueryRowContext(tb.Context(), query, args...).Scan(&count); err != nil {
			tb.Fatalf("count %q: %v", query, err)
		}
	})
	return count
}

// HostReceipts counts the Command Receipts of host passes.
func (fixture *Fixture) HostReceipts(tb testing.TB) int {
	tb.Helper()
	return fixture.Count(tb,
		`SELECT count(*) FROM command_receipts WHERE action = 'CompleteTimedResultReveal'
		 AND actor_kind = 'Host' AND actor_host_user = 'server'`)
}

// HostAudits counts the Audit Entries of host passes with the given result.
func (fixture *Fixture) HostAudits(tb testing.TB, result string) int {
	tb.Helper()
	return fixture.Count(tb,
		`SELECT count(*) FROM audit_entries WHERE action = 'CompleteTimedResultReveal'
		 AND actor_kind = 'Host' AND result = ?`, result)
}

// CommandIDOf returns the command ID of the one receipt of action.
func (fixture *Fixture) CommandIDOf(tb testing.TB, action string) string {
	tb.Helper()
	var commandID string
	fixture.withDatabase(tb, func(database *sql.DB) {
		if err := database.QueryRowContext(
			tb.Context(), `SELECT command_id FROM command_receipts WHERE action = ?`, action,
		).Scan(&commandID); err != nil {
			tb.Fatalf("load the command ID of %s: %v", action, err)
		}
	})
	return commandID
}

// ReceiptTime returns the time of the Command Receipt of commandID.
func (fixture *Fixture) ReceiptTime(tb testing.TB, commandID string) time.Time {
	tb.Helper()
	var created time.Time
	fixture.withDatabase(tb, func(database *sql.DB) {
		if err := database.QueryRowContext(
			tb.Context(), `SELECT created_at FROM command_receipts WHERE command_id = ?`, commandID,
		).Scan(&created); err != nil {
			tb.Fatalf("load the receipt time of %s: %v", commandID, err)
		}
	})
	return created
}

// AddedByHost reports whether the first Prizegiving revision that holds
// the Result of competitionID records no Account. It fails when no revision
// holds it.
func (fixture *Fixture) AddedByHost(tb testing.TB, competitionID int) bool {
	tb.Helper()
	var host bool
	fixture.withDatabase(tb, func(database *sql.DB) {
		if err := database.QueryRowContext(tb.Context(),
			`SELECT created_by_account_id IS NULL FROM results_publications
			 WHERE scope = 'Prizegiving' AND EXISTS (
				SELECT 1 FROM json_each(items)
				WHERE json_extract(value, '$.competition_session_id') = ?)
			 ORDER BY revision LIMIT 1`, competitionID,
		).Scan(&host); err != nil {
			tb.Fatalf("load the revision that adds Competition %d: %v", competitionID, err)
		}
	})
	return host
}

// StoredStates returns the stored Result Item states of one Ceremony.
func (fixture *Fixture) StoredStates(tb testing.TB, ceremony int) []prizegivingvalue.StageState {
	tb.Helper()
	var encoded string
	fixture.withDatabase(tb, func(database *sql.DB) {
		if err := database.QueryRowContext(
			tb.Context(), `SELECT item_states FROM prizegivings WHERE ceremony_session_id = ?`,
			fixture.Ceremonies[ceremony].ID,
		).Scan(&encoded); err != nil {
			tb.Fatalf("load stored Result states: %v", err)
		}
	})
	var states []prizegivingvalue.StageState
	if err := json.Unmarshal([]byte(encoded), &states); err != nil {
		tb.Fatalf("decode stored Result states: %v", err)
	}
	return states
}

// SetActiveEvent sets the Active Event in the database file directly. A nil
// value clears it.
func (fixture *Fixture) SetActiveEvent(tb testing.TB, eventID any) {
	tb.Helper()
	fixture.Exec(tb, `UPDATE installations SET active_event_id = ?`, eventID)
}

// Exec runs one statement on the database file.
func (fixture *Fixture) Exec(tb testing.TB, statement string, args ...any) {
	tb.Helper()
	fixture.withDatabase(tb, func(database *sql.DB) {
		if _, err := database.ExecContext(tb.Context(), statement, args...); err != nil {
			tb.Fatalf("run %q: %v", statement, err)
		}
	})
}

// ExecContext runs one statement on the database file and returns its
// error. A goroutine other than the test goroutine can call it.
func (fixture *Fixture) ExecContext(ctx context.Context, statement string, args ...any) error {
	database, err := sql.Open(
		"sqlite",
		"file:"+filepath.Join(fixture.DataDir, "beamers.db")+"?mode=rw&_pragma=busy_timeout(5000)",
	)
	if err != nil {
		return err
	}
	_, err = database.ExecContext(ctx, statement, args...)
	return errors.Join(err, database.Close())
}

func (fixture *Fixture) withDatabase(tb testing.TB, use func(*sql.DB)) {
	tb.Helper()
	database, err := sql.Open(
		"sqlite",
		"file:"+filepath.Join(fixture.DataDir, "beamers.db")+"?mode=rw&_pragma=busy_timeout(5000)",
	)
	if err != nil {
		tb.Fatalf("open raw SQLite database: %v", err)
	}
	defer func() {
		if closeErr := database.Close(); closeErr != nil {
			tb.Errorf("close raw SQLite database: %v", closeErr)
		}
	}()
	use(database)
}

// crewSessionToken is the token of the crew session of the actor.
var crewSessionToken = base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte("s"), 32))

// CrewSession sets the expiry of the crew session of the actor to
// expiresAt in the database file, and returns the token of the session.
func (fixture *Fixture) CrewSession(tb testing.TB, expiresAt time.Time) string {
	tb.Helper()
	fixture.Exec(tb, `UPDATE account_sessions SET expires_at = ? WHERE account_id = ?`,
		expiresAt, fixture.Actor.ID)
	return crewSessionToken
}

func (fixture *Fixture) bootstrap(tb testing.TB) {
	tb.Helper()
	host := systemactor.NewContext(tb.Context(), systemactor.HostMaintenance)
	now := time.Date(2026, 8, 1, 10, 0, 0, 0, time.UTC)
	bootstrapHash := strings.Repeat("b", 64)
	if err := fixture.Storage.IssueBootstrap(host, bootstrapHash, now, now.Add(time.Hour)); err != nil {
		tb.Fatalf("issue bootstrap: %v", err)
	}
	sessionDigest := sha256.Sum256([]byte(crewSessionToken))
	created, err := fixture.Storage.BootstrapAdministrator(host, store.BootstrapAdministratorParams{
		BootstrapHash: bootstrapHash, Name: "Producer", NormalizedName: "producer",
		PasswordHash: "test-password-hash", SessionHash: fmt.Sprintf("%x", sessionDigest),
		SessionCrew: true, Now: now, SessionExpiry: now.Add(time.Hour),
	})
	if err != nil {
		tb.Fatalf("bootstrap Administrator: %v", err)
	}
	fixture.Actor = auth.Account{ID: created.ID, Name: created.Name, Administrator: true}
	eventService, err := events.New(fixture.Storage, func() time.Time { return now }, nil, nil)
	if err != nil {
		tb.Fatalf("create Event service: %v", err)
	}
	event, err := eventService.Create(tb.Context(), fixture.Actor, events.CreateInput{
		Name: "Revision 2026", PlannedStartDate: "2026-08-21",
		PlannedEndDate: "2026-08-23", Timezone: "Europe/Berlin",
		EventLocale: "de-DE", EventDayBoundary: "06:00",
		CommandID: "create-timed-reveal-event",
	})
	if err != nil {
		tb.Fatalf("create Event: %v", err)
	}
	if _, err = eventService.GrantEventAccess(
		tb.Context(), fixture.Actor, event.ID, fixture.Actor.ID, "Producer", "grant-timed-reveal-producer",
	); err != nil {
		tb.Fatalf("grant Producer: %v", err)
	}
	fixture.Actor.EventRoles = map[int]viewer.Role{event.ID: viewer.Producer}
	fixture.EventID = event.ID
}

func (fixture *Fixture) publishSessions(tb testing.TB, ceremonies int, secondHall bool) {
	tb.Helper()
	now := fixture.Clock.Now
	commands, err := rundown.NewCommands(fixture.Storage, now, nil, nil)
	if err != nil {
		tb.Fatalf("create Rundown commands: %v", err)
	}
	queries, err := rundown.NewQueries(fixture.Storage, nil)
	if err != nil {
		tb.Fatalf("create Rundown queries: %v", err)
	}
	start := time.Date(2026, 8, 21, 10, 0, 0, 0, time.UTC)
	input := rundown.EditDraftInput{EventID: fixture.EventID, CommandID: "create-timed-reveal-sessions"}
	for index := range ceremonies {
		suffix := strconv.Itoa(index)
		input.Locations = append(input.Locations, rundown.LocationDraftInput{Ref: "hall-" + suffix, Name: "Hall " + suffix})
		input.Lanes = append(input.Lanes, rundown.LaneDraftInput{
			Ref: "lane-" + suffix, Name: "Lane " + suffix,
			Location: rundown.TargetRef{Ref: "hall-" + suffix},
		})
		for position, title := range []string{"A", "B"} {
			sessionStart := start.Add(time.Duration(position) * time.Hour)
			input.Sessions = append(input.Sessions, rundown.SessionDraftInput{
				Ref: title + "-" + suffix, Title: title + "-" + suffix,
				Type:               rundown.SessionCompetition,
				AudienceVisibility: rundown.AudiencePublic,
				PlannedStart:       sessionStart, PlannedEnd: sessionStart.Add(time.Hour),
				TimingPolicy: rundown.TimingFixedEnd, MinimumDuration: 30 * time.Minute,
				StartBoundary: rundown.BoundaryHard, EndBoundary: rundown.BoundarySoft,
				SubmissionDeadline: start.Add(-time.Hour),
				Lanes:              []rundown.TargetRef{{Ref: "lane-" + suffix}},
			})
		}
		lanes := []rundown.TargetRef{{Ref: "lane-" + suffix}}
		if secondHall && index == 0 {
			lanes = append(lanes, rundown.TargetRef{Ref: "lane-m"})
		}
		input.Sessions = append(input.Sessions, rundown.SessionDraftInput{
			Ref: "ceremony-" + suffix, Title: "Prizegiving-" + suffix,
			Type:               rundown.SessionCeremony,
			AudienceVisibility: rundown.AudiencePublic,
			PlannedStart:       start.Add(3 * time.Hour), PlannedEnd: start.Add(5 * time.Hour),
			TimingPolicy: rundown.TimingFixedEnd, MinimumDuration: 30 * time.Minute,
			StartBoundary: rundown.BoundaryHard, EndBoundary: rundown.BoundarySoft,
			Lanes: lanes,
		})
	}
	if secondHall {
		input.Locations = append(input.Locations, rundown.LocationDraftInput{Ref: "hall-m", Name: "Hall M"})
		input.Lanes = append(input.Lanes, rundown.LaneDraftInput{
			Ref: "lane-m", Name: "Lane M", Location: rundown.TargetRef{Ref: "hall-m"},
		})
		input.Sessions = append(input.Sessions, rundown.SessionDraftInput{
			Ref: "C-m", Title: "C-m",
			Type:               rundown.SessionCompetition,
			AudienceVisibility: rundown.AudiencePublic,
			PlannedStart:       start.Add(2 * time.Hour), PlannedEnd: start.Add(3 * time.Hour),
			TimingPolicy: rundown.TimingFixedEnd, MinimumDuration: 30 * time.Minute,
			StartBoundary: rundown.BoundaryHard, EndBoundary: rundown.BoundarySoft,
			SubmissionDeadline: start.Add(-time.Hour),
			Lanes:              []rundown.TargetRef{{Ref: "lane-m"}},
		})
	}
	edited, err := commands.EditDraft(tb.Context(), fixture.Actor, input)
	if err != nil {
		tb.Fatalf("create Ceremony sessions: %v", err)
	}
	changeIDs := make([]int, 0, len(edited.Changes))
	for _, change := range edited.Changes {
		changeIDs = append(changeIDs, change.ID)
	}
	preview, err := queries.PublishPreview(tb.Context(), fixture.Actor, rundown.PublishPreviewInput{
		EventID: fixture.EventID, ChangeIDs: changeIDs,
	})
	if err != nil {
		tb.Fatalf("preview Ceremony sessions: %v", err)
	}
	if _, err = commands.Publish(tb.Context(), fixture.Actor, rundown.PublishInput{
		EventID: fixture.EventID, CommandID: "publish-timed-reveal-sessions",
		Confirmation: rundown.PublishConfirmation{
			DraftRevision: preview.DraftRevision, PublishedRevision: preview.PublishedRevision,
			ChangeIDs: preview.ChangeIDs, Fingerprint: preview.Fingerprint,
			AffectedDisplayIDs: preview.AffectedDisplayIDs,
		},
	}); err != nil {
		tb.Fatalf("publish Ceremony sessions: %v", err)
	}
	crew, err := queries.CrewRundown(tb.Context(), fixture.Actor, fixture.EventID)
	if err != nil {
		tb.Fatalf("load Ceremony sessions: %v", err)
	}
	ids := make(map[string]int, len(crew.Sessions))
	for _, session := range crew.Sessions {
		ids[session.Title] = session.ID
	}
	fixture.SecondHallCompetition = ids["C-m"]
	for index := range ceremonies {
		suffix := strconv.Itoa(index)
		fixture.Ceremonies = append(fixture.Ceremonies, Ceremony{
			ID:           ids["Prizegiving-"+suffix],
			Competitions: [2]int{ids["A-"+suffix], ids["B-"+suffix]},
		})
	}
}

func (fixture *Fixture) lockPlan(tb testing.TB, index int, options Options) {
	tb.Helper()
	ceremony := fixture.Ceremonies[index]
	prefix := "ceremony-" + strconv.Itoa(index)
	service := fixture.Results
	if _, err := service.DesignatePrizegiving(tb.Context(), fixture.Actor, results.DesignatePrizegivingInput{
		EventID: fixture.EventID, CeremonySessionID: ceremony.ID, CommandID: "designate-" + prefix,
	}); err != nil {
		tb.Fatalf("designate Prizegiving: %v", err)
	}
	items := make([]results.ResultItem, 0, 2)
	for position, competitionID := range ceremony.Competitions {
		draft, err := service.Save(tb.Context(), fixture.Actor, results.SaveInput{
			EventID: fixture.EventID, SessionID: competitionID,
			CommandID: "save-" + prefix + "-" + strconv.Itoa(position), Disposition: results.Publish,
			Score: results.ScorePolicy{Type: results.None},
		})
		if err != nil {
			tb.Fatalf("save Results: %v", err)
		}
		if _, err = service.MarkReady(tb.Context(), fixture.Actor, results.MarkReadyInput{
			EventID: fixture.EventID, SessionID: competitionID,
			CommandID:        "ready-" + prefix + "-" + strconv.Itoa(position),
			ExpectedRevision: draft.Revision,
		}); err != nil {
			tb.Fatalf("mark Results Ready: %v", err)
		}
		items = append(items, results.ResultItem{
			Kind: results.ResultItemCompetition, CompetitionSessionID: competitionID,
			DisplayOrder: position + 1, RevealMethod: options.Method,
		})
	}
	order := []results.ResultItemRef{items[0].Ref(1), items[1].Ref(2)}
	if options.Reversed {
		order = []results.ResultItemRef{items[1].Ref(1), items[0].Ref(2)}
	}
	plan, err := service.SavePrizegivingPlan(tb.Context(), fixture.Actor, results.SavePrizegivingPlanInput{
		EventID: fixture.EventID, CeremonySessionID: ceremony.ID, CommandID: "plan-" + prefix,
		CompetitionSessionIDs: ceremony.Competitions[:],
		Sequence:              items, PublicationOrder: order, ReleasePolicy: options.Policy,
		Template: results.TextTemplate{Revision: 1, Source: "{{.EventTitle}}\n"},
	})
	if err != nil {
		tb.Fatalf("save Prizegiving plan: %v", err)
	}
	if _, err = service.RunPrizegivingPreflight(tb.Context(), fixture.Actor, results.RunPrizegivingPreflightInput{
		EventID: fixture.EventID, CeremonySessionID: ceremony.ID,
		CommandID: "lock-" + prefix, ExpectedRevision: plan.Revision,
	}); err != nil {
		tb.Fatalf("lock Prizegiving plan: %v", err)
	}
}

func (fixture *Fixture) activate(tb testing.TB) {
	tb.Helper()
	service, err := activation.New(fixture.Storage, fixture.Clock.Now, nil, nil)
	if err != nil {
		tb.Fatalf("create Activation service: %v", err)
	}
	preflight, err := service.Preflight(tb.Context(), fixture.Actor, fixture.EventID)
	if err != nil {
		tb.Fatalf("preflight Event activation: %v", err)
	}
	if _, err = service.Activate(tb.Context(), fixture.Actor, activation.ActivateInput{
		EventID: fixture.EventID, CommandID: "activate-timed-reveal-event",
		Confirmation: preflight.Confirmation,
	}); err != nil {
		tb.Fatalf("activate Event: %v", err)
	}
}

// LiveStateRevision returns the live state revision of one Session.
func (fixture *Fixture) LiveStateRevision(tb testing.TB, sessionID int) int {
	tb.Helper()
	return fixture.Count(tb, `SELECT live_state_revision FROM sessions WHERE id = ?`, sessionID)
}

// Lifecycle returns the lifecycle of one Session.
func (fixture *Fixture) Lifecycle(tb testing.TB, sessionID int) string {
	tb.Helper()
	var lifecycle string
	fixture.withDatabase(tb, func(database *sql.DB) {
		if err := database.QueryRowContext(
			tb.Context(), `SELECT lifecycle FROM sessions WHERE id = ?`, sessionID,
		).Scan(&lifecycle); err != nil {
			tb.Fatalf("load Session lifecycle: %v", err)
		}
	})
	return lifecycle
}

// EndInput returns a new End command for one Session.
func (fixture *Fixture) EndInput(tb testing.TB, sessionID int) sessioncontrol.EndInput {
	tb.Helper()
	return sessioncontrol.EndInput{
		EventID: fixture.EventID, SessionID: sessionID, CommandID: fixture.CommandID("end"),
		ExpectedLiveStateRevision: fixture.LiveStateRevision(tb, sessionID),
	}
}

// CancelInput returns a new confirmed Cancel command for one Session.
func (fixture *Fixture) CancelInput(tb testing.TB, sessionID int) sessioncontrol.CancelInput {
	tb.Helper()
	return sessioncontrol.CancelInput{
		EventID: fixture.EventID, SessionID: sessionID, CommandID: fixture.CommandID("cancel"),
		ExpectedLiveStateRevision: fixture.LiveStateRevision(tb, sessionID), Confirmed: true,
	}
}

// AddProgramDisplay assigns one enrolled Display to the Location of one
// Ceremony with the view that consumes its Program Output.
func (fixture *Fixture) AddProgramDisplay(tb testing.TB, ceremony int) {
	tb.Helper()
	fixture.AddProgramDisplayAt(tb, "Hall "+strconv.Itoa(ceremony))
}

// LocationID returns the ID of the Location named locationName.
func (fixture *Fixture) LocationID(tb testing.TB, locationName string) int {
	tb.Helper()
	var locationID int
	fixture.withDatabase(tb, func(database *sql.DB) {
		if err := database.QueryRowContext(
			tb.Context(), `SELECT location_id FROM location_drafts WHERE name = ?`, locationName,
		).Scan(&locationID); err != nil {
			tb.Fatalf("load Location %q: %v", locationName, err)
		}
	})
	return locationID
}

// AddProgramDisplayAt assigns one new enrolled Display to the Location
// named locationName with the view that consumes Program Output, and
// returns the ID of the Display. It writes the database file directly, so
// it does not reconcile the Reveal coverage.
func (fixture *Fixture) AddProgramDisplayAt(tb testing.TB, locationName string) int {
	tb.Helper()
	locationID := fixture.LocationID(tb, locationName)
	at := fixture.Clock.Now()
	var displayID int64
	fixture.withDatabase(tb, func(database *sql.DB) {
		display, err := database.ExecContext(tb.Context(),
			`INSERT INTO displays (name, created_at, enrolled_at) VALUES (?, ?, ?)`,
			"Program "+locationName+" "+strconv.FormatInt(fixture.commands.Add(1), 10), at, at)
		if err != nil {
			tb.Fatalf("create Display: %v", err)
		}
		displayID, err = display.LastInsertId()
		if err != nil {
			tb.Fatalf("read Display ID: %v", err)
		}
		if _, err = database.ExecContext(tb.Context(),
			`INSERT INTO display_assignments
				(view_key, created_at, updated_at, display_id, event_id, location_id, display_group_keys)
				VALUES ('competition-output', ?, ?, ?, ?, ?, '["main"]')`,
			at, at, displayID, fixture.EventID, locationID); err != nil {
			tb.Fatalf("assign Display: %v", err)
		}
	})
	return int(displayID)
}

// ReplaceProgramOutput activates an Urgent Notice that replaces the
// Program Output of one Ceremony at the clock value for duration. A zero
// duration activates it until cleared.
func (fixture *Fixture) ReplaceProgramOutput(
	tb testing.TB,
	ceremony int,
	duration time.Duration,
) store.DisplayOverride {
	tb.Helper()
	ctx := fixture.Actor.Context(tb.Context())
	transaction, err := fixture.Storage.BeginCommand(ctx)
	if err != nil {
		tb.Fatalf("begin Override: %v", err)
	}
	defer func() { _ = transaction.Rollback() }()
	now := fixture.Clock.Now()
	activated, err := transaction.Displays().ActivatePriorityOverride(ctx, store.ActivatePriorityOverrideParams{
		EventID: fixture.EventID,
		Target: store.DisplayOverrideTarget{
			Type: store.DisplayOverrideTargetProgramChannel, ID: fixture.Ceremonies[ceremony].ID,
		},
		Kind: store.DisplayOverrideUrgentNotice, Presentation: store.DisplayOverrideReplace,
		Text: "Full", Duration: duration, UntilCleared: duration == 0,
		Now: now, WriterAt: now,
	})
	if err != nil {
		tb.Fatalf("activate Override: %v", err)
	}
	if err = transaction.Commit(); err != nil {
		tb.Fatalf("commit Override: %v", err)
	}
	return activated
}

// contentionLimit bounds each wait of a contention test, so a worker that
// fails or stops early fails the test and does not hang it.
const contentionLimit = 10 * time.Second

// AwaitSignal waits until signal closes. The worker that reports to done
// closes signal on its way. The test fails when the worker finishes first,
// or when the wait passes the limit.
func AwaitSignal(tb testing.TB, signal <-chan struct{}, done <-chan error) {
	tb.Helper()
	timer := time.NewTimer(contentionLimit)
	defer timer.Stop()
	select {
	case <-signal:
	case err := <-done:
		tb.Fatalf("worker finished before the signal: %v", err)
	case <-timer.C:
		tb.Fatal("worker did not reach the signal")
	}
}

// WaitForWriterWait waits until a command that command.Execute runs is in
// BeginCommand. The caller holds the writer, so the command then waits for
// it there, after every read that comes before the transaction. The test
// fails when the worker that reports to done finishes first, or when the
// wait passes the limit.
func WaitForWriterWait(tb testing.TB, done <-chan error) {
	tb.Helper()
	deadline := time.Now().Add(contentionLimit)
	buffer := make([]byte, 8<<20)
	for time.Now().Before(deadline) {
		select {
		case err := <-done:
			tb.Fatalf("worker finished before it waited for the writer: %v", err)
		default:
		}
		stacks := string(buffer[:runtime.Stack(buffer, true)])
		for goroutine := range strings.SplitSeq(stacks, "\n\n") {
			if strings.Contains(goroutine, "internal/store.(*SQLite).BeginCommand(") &&
				strings.Contains(goroutine, "internal/command.Execute[") {
				return
			}
		}
		time.Sleep(time.Millisecond)
	}
	tb.Fatal("no command waits for the writer")
}

// HoldWriter begins a command transaction that holds the writer. A cleanup
// rolls it back, so a failed test releases the writer.
func (fixture *Fixture) HoldWriter(tb testing.TB) *store.CommandTx {
	tb.Helper()
	holder, err := fixture.Storage.BeginCommand(HostContext(tb.Context()))
	if err != nil {
		tb.Fatalf("hold the writer: %v", err)
	}
	tb.Cleanup(func() { _ = holder.Rollback() })
	return holder
}

// ClearOverride clears one Override at the clock value.
func (fixture *Fixture) ClearOverride(tb testing.TB, found store.DisplayOverride) {
	tb.Helper()
	ctx := fixture.Actor.Context(tb.Context())
	transaction, err := fixture.Storage.BeginCommand(ctx)
	if err != nil {
		tb.Fatalf("begin Override clear: %v", err)
	}
	defer func() { _ = transaction.Rollback() }()
	now := fixture.Clock.Now()
	if _, err = transaction.Displays().ClearDisplayOverride(
		ctx, fixture.EventID, found.ID, found.Revision, now, now, false,
	); err != nil {
		tb.Fatalf("clear Override: %v", err)
	}
	if err = transaction.Commit(); err != nil {
		tb.Fatalf("commit Override clear: %v", err)
	}
}

// HostContext returns a context that names host maintenance, for direct
// store reads in a test.
func HostContext(ctx context.Context) context.Context {
	return systemactor.NewContext(ctx, systemactor.HostMaintenance)
}
