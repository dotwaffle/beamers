package acceptance_test

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"maps"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

type programJSONRef struct {
	Kind    string `json:"kind"`
	EntryID int    `json:"entry_id,omitempty"`
	Retry   bool   `json:"retry,omitempty"`
	// Result names a Prizegiving Result Item. The client echoes it.
	Result json.RawMessage `json:"result,omitempty"`
}

type programJSONItem struct {
	Ref           programJSONRef `json:"ref"`
	Title         string         `json:"title"`
	EntryRevision *int           `json:"entry_revision"`
	Result        *struct {
		Status string `json:"status"`
	} `json:"result"`
}

type programJSONOwner struct {
	AccountID int  `json:"account_id"`
	Connected bool `json:"connected"`
}

type programJSONChannel struct {
	ViewerAccountID      int               `json:"viewer_account_id"`
	ControlGeneration    string            `json:"control_generation"`
	LiveStateRevision    int               `json:"live_state_revision"`
	ControlStateRevision int               `json:"control_state_revision"`
	Previous             *programJSONItem  `json:"previous"`
	Current              *programJSONItem  `json:"current"`
	Next                 *programJSONItem  `json:"next"`
	Preview              *programJSONItem  `json:"preview"`
	ProgramOutput        *programJSONItem  `json:"program_output"`
	Items                []programJSONItem `json:"items"`
	ControlOwner         *programJSONOwner `json:"control_owner"`
	HandoverRequester    *programJSONOwner `json:"handover_requester"`
	ConsumingDisplays    []struct {
		DeliveryState string `json:"delivery_state"`
	} `json:"consuming_displays"`
	EntryOrder *struct {
		Revision    int    `json:"revision"`
		Fingerprint string `json:"fingerprint"`
	} `json:"entry_order"`
}

type programJSONAnswer struct {
	status int
	header http.Header
	body   []byte
}

type programJSONError struct {
	Code              string `json:"code"`
	Message           string `json:"message"`
	RequestID         string `json:"request_id"`
	Recorded          bool   `json:"recorded"`
	Replayed          *bool  `json:"replayed"`
	GenerationChanged *bool  `json:"generation_changed"`
}

// programJSONClient sends Program control requests as the console does:
// the Crew cookie, the build header and same-origin Fetch Metadata.
type programJSONClient struct {
	t         *testing.T
	client    *http.Client
	address   string
	build     string
	sessionID int64
}

func (program programJSONClient) send(method, path, build, body string) programJSONAnswer {
	program.t.Helper()
	request, err := http.NewRequestWithContext(
		program.t.Context(), method, "http://"+program.address+path, bytes.NewBufferString(body),
	)
	if err != nil {
		program.t.Fatalf("create %s %s: %v", method, path, err)
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Sec-Fetch-Site", "same-origin")
	request.Header.Set("Origin", "http://"+program.address)
	if build != "" {
		request.Header.Set("X-Beamers-Build", build)
	}
	if method == http.MethodPost {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := program.client.Do(request)
	if err != nil {
		program.t.Fatalf("%s %s: %v", method, path, err)
	}
	read, readErr := io.ReadAll(response.Body)
	if err = errors.Join(readErr, response.Body.Close()); err != nil {
		program.t.Fatalf("read %s %s: %v", method, path, err)
	}
	return programJSONAnswer{status: response.StatusCode, header: response.Header, body: read}
}

// newProgramJSONClient returns a Program JSON client of the Session for
// the signed-in client. It learns the server build from a refused read,
// as a console learns it from the page.
func newProgramJSONClient(t *testing.T, client *http.Client, address string, sessionID int64) programJSONClient {
	t.Helper()
	program := programJSONClient{t: t, client: client, address: address, sessionID: sessionID}
	program.build = program.send(
		http.MethodGet, fmt.Sprintf("/crew/program/%d/channel?event_id=1", sessionID), "", "",
	).header.Get("X-Beamers-Build")
	if program.build == "" {
		t.Fatal("Program JSON answer without X-Beamers-Build")
	}
	return program
}

// body returns a command body built from the channel that the command
// follows, with the command's own members.
func (program programJSONClient) body(
	commandID string, current programJSONChannel, members map[string]any,
) map[string]any {
	body := map[string]any{
		"event_id": 1, "command_id": commandID,
		"expected_account_id":             current.ViewerAccountID,
		"expected_control_state_revision": current.ControlStateRevision,
		"control_generation":              current.ControlGeneration,
	}
	maps.Copy(body, members)
	return body
}

// takeBody returns a Take of the Preview of the channel.
func (program programJSONClient) takeBody(commandID string, current programJSONChannel) map[string]any {
	program.t.Helper()
	members := map[string]any{
		"preview": current.Preview.Ref, "expected_live_state_revision": current.LiveStateRevision,
		"expected_entry_order_revision": 0,
	}
	if current.EntryOrder != nil {
		members["expected_entry_order_revision"] = current.EntryOrder.Revision
		members["entry_order_fingerprint"] = current.EntryOrder.Fingerprint
	}
	return program.body(commandID, current, members)
}

// takePreview reads the channel, takes its Preview, and returns the
// channel after the Take.
func (program programJSONClient) takePreview(commandID string) programJSONChannel {
	program.t.Helper()
	program.mustApply("take", program.takeBody(commandID, program.channel()))
	return program.channel()
}

// claim claims control of the Program Channel and returns the channel
// after the claim.
func (program programJSONClient) claim(commandID string) programJSONChannel {
	program.t.Helper()
	program.mustApply("control", program.body(commandID, program.channel(), map[string]any{"action": "Claim"}))
	return program.channel()
}

func (program programJSONClient) channel() programJSONChannel {
	program.t.Helper()
	answer := program.send(
		http.MethodGet, fmt.Sprintf("/crew/program/%d/channel?event_id=1", program.sessionID),
		program.build, "",
	)
	if answer.status != http.StatusOK {
		program.t.Fatalf("channel read = %d %s", answer.status, answer.body)
	}
	var wrapped struct {
		Channel programJSONChannel `json:"channel"`
	}
	if err := json.Unmarshal(answer.body, &wrapped); err != nil {
		program.t.Fatalf("decode channel: %v", err)
	}
	return wrapped.Channel
}

func (program programJSONClient) command(name string, body map[string]any) programJSONAnswer {
	program.t.Helper()
	encoded, err := json.Marshal(body)
	if err != nil {
		program.t.Fatalf("encode %s: %v", name, err)
	}
	return program.send(
		http.MethodPost, fmt.Sprintf("/crew/program/%d/%s", program.sessionID, name),
		program.build, string(encoded),
	)
}

func (program programJSONClient) mustApply(name string, body map[string]any) {
	program.t.Helper()
	if answer := program.command(name, body); answer.status != http.StatusNoContent {
		program.t.Fatalf("%s = %d %s", name, answer.status, answer.body)
	}
}

func (program programJSONClient) refusal(
	answer programJSONAnswer, status int, code string, recorded bool,
) programJSONError {
	program.t.Helper()
	var refused programJSONError
	if err := json.Unmarshal(answer.body, &refused); err != nil {
		program.t.Fatalf("decode refusal %s: %v", answer.body, err)
	}
	if answer.status != status || refused.Code != code || refused.Recorded != recorded ||
		refused.RequestID == "" || answer.header.Get("X-Request-ID") != refused.RequestID {
		program.t.Fatalf("refusal = %d %+v, want %d %s recorded %t", answer.status, refused, status, code, recorded)
	}
	return refused
}

// recordedRefusal checks a recorded refusal of a Program command and its
// replayed and generation_changed members.
func (program programJSONClient) recordedRefusal(
	answer programJSONAnswer, status int, code string, replayed, generationChanged bool,
) {
	program.t.Helper()
	refused := program.refusal(answer, status, code, true)
	if refused.Replayed == nil || *refused.Replayed != replayed ||
		refused.GenerationChanged == nil || *refused.GenerationChanged != generationChanged {
		program.t.Fatalf("%s refusal = %s, want replayed %t, generation_changed %t",
			code, answer.body, replayed, generationChanged)
	}
}

// TestCrewControlsProgramThroughJSON drives Program control through the
// JSON routes, with exact repeats and recorded refusals.
func TestCrewControlsProgramThroughJSON(t *testing.T) {
	administrator, server := startAuthenticatedAdministrator(t)
	prepareActiveSchedule(t, administrator, server)
	competitionID, _ := addCompetitionSession(t, administrator, server)
	for index, name := range []string{"Aurora", "Beacon"} {
		createEntryThroughEntries(t, administrator, server.address, competitionID, fmt.Sprintf("create-json-entry-%d", index), name)
	}
	configureReadinessThroughEntries(t, administrator, server.address, competitionID, "disable-json-file-delivery", false, false)
	startSessionThroughOperations(t, administrator, server.address, competitionID, "start-json-competition")

	program := programJSONClient{t: t, client: administrator, address: server.address, sessionID: competitionID}
	// A read without the build header is refused before it reconciles,
	// and every answer names the server build.
	unbuilt := program.send(http.MethodGet, fmt.Sprintf("/crew/program/%d/channel?event_id=1", competitionID), "", "")
	program.refusal(unbuilt, http.StatusForbidden, "permission_denied", false)
	program.build = unbuilt.header.Get("X-Beamers-Build")
	if program.build == "" {
		t.Fatal("JSON answer without X-Beamers-Build")
	}
	stale := program.send(http.MethodGet, fmt.Sprintf("/crew/program/%d/channel?event_id=1", competitionID), "obsolete-build", "")
	program.refusal(stale, http.StatusConflict, "reload_required", false)

	channel := program.channel()
	if channel.ViewerAccountID != 1 || channel.ControlGeneration == "" || channel.EntryOrder == nil {
		t.Fatalf("first channel read = %+v", channel)
	}
	common := func(commandID string, current programJSONChannel) map[string]any {
		return map[string]any{
			"event_id": 1, "command_id": commandID,
			"expected_account_id":             current.ViewerAccountID,
			"expected_control_state_revision": current.ControlStateRevision,
			"control_generation":              current.ControlGeneration,
		}
	}
	with := func(body map[string]any, members map[string]any) map[string]any {
		maps.Copy(body, members)
		return body
	}
	program.mustApply("control", with(common("program-control-claim", channel), map[string]any{"action": "Claim"}))

	takeNext := func(commandID string) map[string]any {
		current := program.channel()
		return with(common(commandID, current), map[string]any{
			"preview": current.Preview.Ref, "expected_live_state_revision": current.LiveStateRevision,
			"expected_entry_order_revision": current.EntryOrder.Revision,
			"entry_order_fingerprint":       current.EntryOrder.Fingerprint,
		})
	}
	upcoming := takeNext("program-take-upcoming")
	program.mustApply("take", upcoming)
	// The exact repeat answers the same and commits nothing new.
	program.mustApply("take", upcoming)
	program.mustApply("take", takeNext("program-take-starting"))
	afterTakes := program.channel()
	if afterTakes.ProgramOutput == nil || afterTakes.ProgramOutput.Ref.Kind != "Starting" ||
		afterTakes.Next == nil || afterTakes.Next.Ref.Kind != "Entry" || afterTakes.Next.EntryRevision == nil {
		t.Fatalf("channel after two Takes = %+v", afterTakes)
	}

	// The same command ID with another payload is a recorded conflict.
	conflict := with(common("program-take-upcoming", afterTakes), map[string]any{
		"preview": afterTakes.Preview.Ref, "expected_live_state_revision": afterTakes.LiveStateRevision,
		"expected_entry_order_revision": afterTakes.EntryOrder.Revision,
		"entry_order_fingerprint":       afterTakes.EntryOrder.Fingerprint,
	})
	program.recordedRefusal(program.command("take", conflict), http.StatusConflict, "aborted", true, false)

	// A stale revision is a recorded refusal, and its repeat replays it.
	staleTake := with(common("program-take-stale", afterTakes), map[string]any{
		"preview": afterTakes.Preview.Ref, "expected_live_state_revision": afterTakes.LiveStateRevision - 1,
		"expected_entry_order_revision": afterTakes.EntryOrder.Revision,
		"entry_order_fingerprint":       afterTakes.EntryOrder.Fingerprint,
	})
	program.recordedRefusal(program.command("take", staleTake), http.StatusConflict, "aborted", false, false)
	program.recordedRefusal(program.command("take", staleTake), http.StatusConflict, "aborted", true, false)

	// A command from another control generation, such as one built before
	// a restart, is a recorded refusal with its own code.
	otherGeneration := with(common("program-take-other-generation", afterTakes), map[string]any{
		"preview": afterTakes.Preview.Ref, "expected_live_state_revision": afterTakes.LiveStateRevision,
		"expected_entry_order_revision": afterTakes.EntryOrder.Revision,
		"entry_order_fingerprint":       afterTakes.EntryOrder.Fingerprint,
		"control_generation":            "generation-before-a-restart",
	})
	program.recordedRefusal(
		program.command("take", otherGeneration), http.StatusConflict, "control_generation_stale", false, true,
	)

	// A command that names another Account is refused before the service
	// runs: no Audit Entry, no record, and no replayed member.
	otherAccount := with(common("program-take-other-account", afterTakes), map[string]any{
		"preview": afterTakes.Preview.Ref, "expected_live_state_revision": afterTakes.LiveStateRevision,
		"expected_entry_order_revision": afterTakes.EntryOrder.Revision,
		"entry_order_fingerprint":       afterTakes.EntryOrder.Fingerprint,
		"expected_account_id":           afterTakes.ViewerAccountID + 1,
	})
	mismatch := program.refusal(program.command("take", otherAccount), http.StatusConflict, "account_mismatch", false)
	if mismatch.Replayed != nil || mismatch.GenerationChanged != nil {
		t.Fatalf("Account mismatch carries command members: %+v", mismatch)
	}

	// Defer uses the Entry revision of the channel read, with no other read.
	program.mustApply("defer-entry", with(common("program-defer-next", afterTakes), map[string]any{
		"entry_id": afterTakes.Next.Ref.EntryID, "expected_entry_revision": *afterTakes.Next.EntryRevision,
		"expected_program_revision": afterTakes.LiveStateRevision,
	}))
	deferred := program.channel()
	if deferred.Next == nil || deferred.Next.Ref.EntryID == afterTakes.Next.Ref.EntryID {
		t.Fatalf("channel after Defer = %+v", deferred)
	}

	// Preview selection names an item by its reference.
	var ending programJSONRef
	for _, item := range deferred.Items {
		if item.Ref.Kind == "Ending" {
			ending = item.Ref
		}
	}
	program.mustApply("select-preview", with(common("program-preview-ending", deferred), map[string]any{
		"item": ending,
	}))
	selected := program.channel()
	if selected.Preview == nil || selected.Preview.Ref.Kind != "Ending" {
		t.Fatalf("channel after Preview selection = %+v", selected.Preview)
	}

	// A Result action on an Entry is a recorded refusal of the Result route.
	resultOnEntry := with(common("program-result-on-entry", selected), map[string]any{
		"action": "Reveal", "item": deferred.Next.Ref,
		"expected_program_revision": selected.LiveStateRevision,
	})
	program.recordedRefusal(
		program.command("result-action", resultOnEntry), http.StatusBadRequest, "invalid_argument", false, false,
	)
	staleResult := with(common("program-result-other-generation", selected), map[string]any{
		"action": "Reveal", "item": deferred.Next.Ref,
		"expected_program_revision": selected.LiveStateRevision,
		"control_generation":        "generation-before-a-restart",
	})
	program.recordedRefusal(
		program.command("result-action", staleResult), http.StatusConflict, "control_generation_stale", false, true,
	)

	// Every command route answers a recorded refusal with its replayed and
	// generation_changed members.
	for route, members := range map[string]map[string]any{
		"control":        {"action": "Claim"},
		"select-preview": {"item": ending},
		"defer-entry": {
			"entry_id": afterTakes.Next.Ref.EntryID, "expected_entry_revision": *afterTakes.Next.EntryRevision,
			"expected_program_revision": selected.LiveStateRevision,
		},
	} {
		stale := with(common("program-"+route+"-other-generation", selected), members)
		stale["control_generation"] = "generation-before-a-restart"
		program.recordedRefusal(program.command(route, stale), http.StatusConflict, "control_generation_stale", false, true)
	}

	// An unknown Program Channel is not found, and the read records nothing.
	unknown := program.send(http.MethodGet, "/crew/program/999999/channel?event_id=1", program.build, "")
	program.refusal(unknown, http.StatusNotFound, "not_found", false)
	// An unknown Event fails the Program capability check, which runs
	// before any load, so it answers as a refusal, not as an error.
	unknownEvent := program.send(
		http.MethodGet, fmt.Sprintf("/crew/program/%d/channel?event_id=999", competitionID), program.build, "",
	)
	program.refusal(unknownEvent, http.StatusForbidden, "permission_denied", false)

	// A malformed command is refused before the service, without a record.
	malformed := program.send(
		http.MethodPost, fmt.Sprintf("/crew/program/%d/take", competitionID),
		program.build, `{"event_id":1,"commandId":"x"}`,
	)
	program.refusal(malformed, http.StatusBadRequest, "invalid_argument", false)

	entries, _ := readAuditHistory(t, administrator, server.address)
	outcomes := map[string]int{}
	for _, entry := range entries {
		if entry.Action == "TakeProgramOutput" {
			outcomes[entry.Outcome+" "+entry.Reason]++
		}
	}
	// One entry per command: the exact repeats and the repeated stale Take
	// replay their receipts, and the Account mismatch leaves none.
	if len(outcomes) != 4 || outcomes["Succeeded "] != 2 ||
		outcomes["Rejected command_id_conflict"] != 1 ||
		outcomes["Rejected program_revision_conflict"] != 1 ||
		outcomes["Rejected program_control_generation_stale"] != 1 {
		t.Fatalf("Take Audit Entries = %v", outcomes)
	}
	server.stop(t)
}

type programJSONResultChannel struct {
	ViewerAccountID      int                     `json:"viewer_account_id"`
	ControlGeneration    string                  `json:"control_generation"`
	LiveStateRevision    int                     `json:"live_state_revision"`
	ControlStateRevision int                     `json:"control_state_revision"`
	Preview              *programJSONResultItem  `json:"preview"`
	Next                 *programJSONResultItem  `json:"next"`
	Items                []programJSONResultItem `json:"items"`
	ProgramOutput        *programJSONResultItem  `json:"program_output"`
}

type programJSONResultItem struct {
	Ref    json.RawMessage `json:"ref"`
	Result *struct {
		Status  string `json:"status"`
		Release string `json:"release"`
		Replay  bool   `json:"replay"`
	} `json:"result"`
}

// programResultFixture is a Live Ceremony with a claimed Program Channel.
// newProgramResultFixture also takes its first Result to Program Output.
type programResultFixture struct {
	t          *testing.T
	program    programJSONClient
	ceremonyID int64
}

func newProgramResultFixture(t *testing.T, administrator *http.Client, server *runningServer) programResultFixture {
	t.Helper()
	fixture := newClaimedProgramResultFixture(t, administrator, server)
	channel := fixture.read()
	take := fixture.common("result-json-take", channel)
	take["preview"] = channel.Preview.Ref
	take["expected_live_state_revision"] = channel.LiveStateRevision
	fixture.program.mustApply("take", take)
	return fixture
}

func newClaimedProgramResultFixture(
	t *testing.T, administrator *http.Client, server *runningServer,
) programResultFixture {
	t.Helper()
	prepareActiveSchedule(t, administrator, server)
	ceremonyID := prepareBrowserPrizegiving(t, administrator, server)
	program := programJSONClient{t: t, client: administrator, address: server.address, sessionID: ceremonyID}
	program.build = program.send(
		http.MethodGet, fmt.Sprintf("/crew/program/%d/channel?event_id=1", ceremonyID), "", "",
	).header.Get("X-Beamers-Build")
	fixture := programResultFixture{t: t, program: program, ceremonyID: ceremonyID}
	channel := fixture.read()
	claim := fixture.common("result-json-claim", channel)
	claim["action"] = "Claim"
	program.mustApply("control", claim)
	return fixture
}

func (fixture programResultFixture) read() programJSONResultChannel {
	fixture.t.Helper()
	answer := fixture.program.send(
		http.MethodGet, fmt.Sprintf("/crew/program/%d/channel?event_id=1", fixture.ceremonyID),
		fixture.program.build, "",
	)
	var wrapped struct {
		Channel programJSONResultChannel `json:"channel"`
	}
	if answer.status != http.StatusOK || json.Unmarshal(answer.body, &wrapped) != nil {
		fixture.t.Fatalf("Ceremony channel read = %d %s", answer.status, answer.body)
	}
	return wrapped.Channel
}

func (fixture programResultFixture) common(commandID string, current programJSONResultChannel) map[string]any {
	return map[string]any{
		"event_id": 1, "command_id": commandID,
		"expected_account_id":             current.ViewerAccountID,
		"expected_control_state_revision": current.ControlStateRevision,
		"control_generation":              current.ControlGeneration,
	}
}

// act applies one Result action on Program Output. It reads the channel
// before the action only.
func (fixture programResultFixture) act(commandID, action string) {
	fixture.t.Helper()
	current := fixture.read()
	body := fixture.common(commandID, current)
	body["action"] = action
	body["item"] = current.ProgramOutput.Ref
	body["expected_program_revision"] = current.LiveStateRevision
	fixture.program.mustApply("result-action", body)
}

// sequentialPodiumReveal is the server time of the Reveal of the fixture
// Result. The acceptance harness cannot set the server clock, so a test
// accepts the end of a Reveal only after this time has passed.
const sequentialPodiumReveal = 3 * time.Second

// TestCrewActsOnResultsThroughJSON drives the Result actions of a Live
// Ceremony through the JSON routes.
func TestCrewActsOnResultsThroughJSON(t *testing.T) {
	administrator, server := startAuthenticatedAdministrator(t)
	fixture := newProgramResultFixture(t, administrator, server)
	sent := time.Now()
	fixture.act("result-json-reveal", "Reveal")
	// A slow test process can read after the Reveal ended.
	if status := fixture.read().ProgramOutput.Result.Status; status != "Revealing" &&
		(status != "Revealed" || time.Since(sent) < sequentialPodiumReveal) {
		t.Fatalf("Result after Reveal = %s after %v", status, time.Since(sent))
	}
	revealed := fixture.read()
	for revealed.ProgramOutput.Result.Status == "Revealing" {
		if time.Since(sent) > sequentialPodiumReveal+10*time.Second {
			t.Fatalf("Result is still Revealing after %v", time.Since(sent))
		}
		time.Sleep(100 * time.Millisecond)
		revealed = fixture.read()
	}
	if status := revealed.ProgramOutput.Result.Status; status != "Revealed" ||
		time.Since(sent) < sequentialPodiumReveal {
		t.Fatalf("Result after the Reveal = %s after %v", status, time.Since(sent))
	}
	fixture.act("result-json-replay", "ReplayReveal")
	// Replay reveal starts a new presentation only.
	replayed := fixture.read()
	if result := replayed.ProgramOutput.Result; !result.Replay || result.Status != "Revealed" ||
		result.Release != revealed.ProgramOutput.Result.Release ||
		replayed.LiveStateRevision <= revealed.LiveStateRevision {
		t.Fatalf("Result after Replay reveal = %+v at revision %d, before %+v at revision %d",
			result, replayed.LiveStateRevision, revealed.ProgramOutput.Result, revealed.LiveStateRevision)
	}

	// Only the Control Owner acts on a Result; the refusal is recorded.
	producer := provisionProgramProducer(t, fixture.program.client, server)
	other := fixture
	other.program.client = producer
	current := other.read()
	body := other.common("result-json-not-owner", current)
	body["action"] = "ReplayReveal"
	body["item"] = current.ProgramOutput.Ref
	body["expected_program_revision"] = current.LiveStateRevision
	for attempt := range 2 {
		other.program.recordedRefusal(
			other.program.command("result-action", body), http.StatusForbidden, "permission_denied",
			attempt == 1, false,
		)
	}
	server.stop(t)
}

// TestCrewSkipsToFinalThroughJSON skips the Reveal of a Taken Result. It
// starts no timed Reveal, so it does not depend on the latency of the test.
func TestCrewSkipsToFinalThroughJSON(t *testing.T) {
	administrator, server := startAuthenticatedAdministrator(t)
	fixture := newProgramResultFixture(t, administrator, server)
	if status := fixture.read().ProgramOutput.Result.Status; status != "Taken" {
		t.Fatalf("Result before Skip to final = %s", status)
	}
	fixture.act("result-json-skip-to-final", "SkipToFinal")
	if status := fixture.read().ProgramOutput.Result.Status; status != "Revealed" {
		t.Fatalf("Result after Skip to final = %s", status)
	}
	server.stop(t)
}

// TestAResultCommandPublishesBeforeAnyRead pins that the Result command
// itself publishes a revealed Result. The test fetches the public revision
// after Skip to final and before it reads the channel again.
// TestProgramChannelRefusesAnUnknownStoredResultState proves that the
// channel read answers 500 internal when the store holds a Result Release
// that the documented shape does not name. The channel never sends a value
// that a client cannot read.
func TestProgramChannelRefusesAnUnknownStoredResultState(t *testing.T) {
	administrator, server := startAuthenticatedAdministrator(t)
	fixture := newProgramResultFixture(t, administrator, server)
	database, err := sql.Open(
		"sqlite", "file:"+filepath.Join(server.dataDir, "beamers.db")+"?mode=rw&_pragma=busy_timeout(5000)",
	)
	if err != nil {
		t.Fatalf("open the Program database: %v", err)
	}
	changed, err := database.ExecContext(t.Context(),
		`UPDATE prizegivings
		SET item_states = CAST(replace(CAST(item_states AS TEXT), '"release":"', '"release":"Unknown') AS BLOB)
		WHERE ceremony_session_id = ? AND CAST(item_states AS TEXT) LIKE '%"release":"%'`,
		fixture.ceremonyID,
	)
	if err != nil {
		t.Fatalf("store an unknown Result Release: %v", err)
	}
	if rows, rowsErr := changed.RowsAffected(); rowsErr != nil || rows != 1 {
		t.Fatalf("store an unknown Result Release: %d rows, error %v", rows, rowsErr)
	}
	if err = database.Close(); err != nil {
		t.Fatalf("close the Program database: %v", err)
	}
	answer := fixture.program.send(
		http.MethodGet, fmt.Sprintf("/crew/program/%d/channel?event_id=1", fixture.ceremonyID),
		fixture.program.build, "",
	)
	var failure struct {
		Code string `json:"code"`
	}
	if answer.status != http.StatusInternalServerError ||
		json.Unmarshal(answer.body, &failure) != nil || failure.Code != "internal" {
		t.Fatalf("channel read with an unknown Result Release = %d %s, want 500 internal", answer.status, answer.body)
	}
}

func TestAResultCommandPublishesBeforeAnyRead(t *testing.T) {
	administrator, server := startAuthenticatedAdministratorWithPublicListener(t)
	fixture := newProgramResultFixture(t, administrator, server)
	publication := fmt.Sprintf("/results/events/1/prizegiving/%d/revisions/1/results.json", fixture.ceremonyID)
	if before := getFrontendPage(t, authenticatedClient(t), server.publicAddress, publication); before.status != http.StatusNotFound {
		t.Fatalf("publication before Skip to final = %d %q", before.status, before.body)
	}
	fixture.act("publish-skip-to-final", "SkipToFinal")
	if published := getFrontendPage(t, authenticatedClient(t), server.publicAddress, publication); published.status != http.StatusOK ||
		!strings.Contains(published.body, `"status": "Partial"`) {
		t.Fatalf("publication after Skip to final = %d %q", published.status, published.body)
	}
	if status := fixture.read().ProgramOutput.Result.Status; status != "Revealed" {
		t.Fatalf("Result after Skip to final = %s", status)
	}
	server.stop(t)
}

// TestCrewSkipsAResultFromStageThroughJSON skips the Pending Result that is
// both Preview and Next, so it never reaches Program Output.
func TestCrewSkipsAResultFromStageThroughJSON(t *testing.T) {
	administrator, server := startAuthenticatedAdministrator(t)
	fixture := newClaimedProgramResultFixture(t, administrator, server)
	before := fixture.read()
	if before.Preview == nil || before.Next == nil || before.Preview.Result == nil ||
		before.Preview.Result.Status != "Pending" || !bytes.Equal(before.Preview.Ref, before.Next.Ref) {
		t.Fatalf("claimed Ceremony channel = %+v", before)
	}
	body := fixture.common("result-json-skip-from-stage", before)
	body["action"] = "SkipFromStage"
	body["item"] = before.Preview.Ref
	body["expected_program_revision"] = before.LiveStateRevision
	fixture.program.mustApply("result-action", body)
	after := fixture.read()
	if after.LiveStateRevision <= before.LiveStateRevision ||
		len(after.Items) != 1 || after.Items[0].Result.Status != "Skipped" ||
		!bytes.Equal(after.ProgramOutput.Ref, before.ProgramOutput.Ref) {
		t.Fatalf("channel after Skip from stage = %+v", after)
	}
	server.stop(t)
}

// provisionProgramProducer creates a second Producer of the Event and signs
// it in.
func provisionProgramProducer(t *testing.T, administrator *http.Client, server *runningServer) *http.Client {
	t.Helper()
	const password = "producer correct horse battery staple"
	assertJSONRequest(
		t, administrator, server.address, "/admin/accounts",
		map[string]string{"name": "Pat Producer", "password": password, "command_id": "create-account-pat"},
		http.StatusCreated, "{\"id\":2,\"name\":\"Pat Producer\",\"administrator\":false}\n",
	)
	assertJSONRequest(
		t, administrator, server.address, "/admin/events/1/grants",
		map[string]any{"account_id": 2, "role": "Producer", "command_id": "grant-pat-producer"},
		http.StatusCreated, "{\"event_id\":1,\"account_id\":2,\"role\":\"Producer\"}\n",
	)
	producer := authenticatedClient(t)
	assertJSONRequest(
		t, producer, server.address, "/auth/sign-in",
		map[string]string{"name": "Pat Producer", "password": password},
		http.StatusNoContent, "",
	)
	return producer
}

// TestOnlyTheChannelReadPublishesAnElapsedReveal pins that the Program
// page and the Program stream read without reconciling: after a timed
// Reveal has elapsed, neither the page nor a stream event publishes the
// Result. The channel read then publishes it.
func TestOnlyTheChannelReadPublishesAnElapsedReveal(t *testing.T) {
	administrator, server := startAuthenticatedAdministratorWithPublicListener(t)
	fixture := newProgramResultFixture(t, administrator, server)
	publication := fmt.Sprintf("/results/events/1/prizegiving/%d/revisions/1/results.json", fixture.ceremonyID)
	published := func() frontendResponse {
		t.Helper()
		return getFrontendPage(t, authenticatedClient(t), server.publicAddress, publication)
	}
	// The test reads the channel before the Reveal only: a read after it
	// publishes the Result when a slow test process reaches it after the
	// Reveal ended. The Items and the control generation do not change with
	// the Reveal.
	taken := fixture.read()
	if taken.ProgramOutput.Result.Status != "Taken" || len(taken.Items) == 0 {
		t.Fatalf("channel before Reveal = %+v", taken)
	}
	fixture.act("elapsed-reveal", "Reveal")
	revealedAt := time.Now()
	// The Reveal ends by server time; the wait only grows with a pause.
	time.Sleep(time.Until(revealedAt.Add(sequentialPodiumReveal + time.Second)))

	page := getFrontendPage(
		t, administrator, server.address, fmt.Sprintf("/crew/program/%d?event_id=1", fixture.ceremonyID),
	)
	if page.status != http.StatusOK {
		t.Fatalf("Program page = %d", page.status)
	}
	// A Preview selection notifies the stream, so the stream reads the
	// channel again for its second event. The command reads no channel
	// before it.
	stream := openProgramStream(t, administrator, server.address, fixture.ceremonyID)
	opened := stream.next()
	// The console closes a stream that is bound to another Account.
	if opened.AccountID == 0 || opened.AccountID != taken.ViewerAccountID {
		t.Fatalf("Program stream Account = %d, want %d", opened.AccountID, taken.ViewerAccountID)
	}
	selectPreview := fixture.common("elapsed-select-preview", taken)
	selectPreview["expected_control_state_revision"] = opened.ControlRevision
	selectPreview["item"] = taken.Items[0].Ref
	fixture.program.mustApply("select-preview", selectPreview)
	if notified := stream.nextAbove(opened.ControlRevision); notified.AccountID != opened.AccountID {
		t.Fatalf("Program stream notification Account = %d, want %d", notified.AccountID, opened.AccountID)
	}
	stream.close()
	if early := published(); early.status != http.StatusNotFound {
		t.Fatalf("Program page or stream published the elapsed Reveal: %d %q", early.status, early.body)
	}

	if status := fixture.read().ProgramOutput.Result.Status; status != "Revealed" {
		t.Fatalf("Result after the elapsed Reveal = %s", status)
	}
	if partial := published(); partial.status != http.StatusOK || !strings.Contains(partial.body, `"status": "Partial"`) {
		t.Fatalf("channel read did not publish the elapsed Reveal: %d %q", partial.status, partial.body)
	}
	server.stop(t)
}

type programStreamEvent struct {
	AccountID       int `json:"account_id"`
	LiveRevision    int `json:"live_state_revision"`
	ControlRevision int `json:"control_state_revision"`
}

// programStream is an open Program event stream, as the console opens it.
type programStream struct {
	t      *testing.T
	cancel context.CancelFunc
	body   io.ReadCloser
	lines  *bufio.Scanner
}

func openProgramStream(t *testing.T, client *http.Client, address string, sessionID int64) programStream {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	request, err := http.NewRequestWithContext(
		ctx, http.MethodGet, fmt.Sprintf("http://%s/crew/program/%d/events?event_id=1", address, sessionID), http.NoBody,
	)
	if err != nil {
		cancel()
		t.Fatalf("create Program stream request: %v", err)
	}
	request.Header.Set("Accept", "text/event-stream")
	request.Header.Set("Sec-Fetch-Site", "same-origin")
	response, err := client.Do(request)
	if err != nil {
		cancel()
		t.Fatalf("open Program stream: %v", err)
	}
	if response.StatusCode != http.StatusOK {
		_ = response.Body.Close()
		cancel()
		t.Fatalf("Program stream = %d", response.StatusCode)
	}
	return programStream{t: t, cancel: cancel, body: response.Body, lines: bufio.NewScanner(response.Body)}
}

// next reads the data of the next invalidate event.
func (stream programStream) next() programStreamEvent {
	stream.t.Helper()
	invalidate := false
	for stream.lines.Scan() {
		line := stream.lines.Text()
		if line == "event: invalidate" {
			invalidate = true
			continue
		}
		data, found := strings.CutPrefix(line, "data: ")
		if !invalidate || !found {
			continue
		}
		var event programStreamEvent
		if err := json.Unmarshal([]byte(data), &event); err != nil {
			stream.t.Fatalf("decode Program stream event: %v", err)
		}
		return event
	}
	stream.t.Fatalf("Program stream ended before an event: %v", stream.lines.Err())
	return programStreamEvent{}
}

// nextAbove reads events until one shows a control revision above the
// given one. The stream can first replay earlier notifications; the read
// deadline of the stream bounds the wait.
func (stream programStream) nextAbove(controlRevision int) programStreamEvent {
	stream.t.Helper()
	for {
		if event := stream.next(); event.ControlRevision > controlRevision {
			return event
		}
	}
}

func (stream programStream) close() {
	_ = stream.body.Close()
	stream.cancel()
}

// TestProducerCorrectsAPrizegivingPublication drives a Results Correction
// of Prizegiving scope through the Results page: save, review and publish.
// The corrected revision is then public.
func TestProducerCorrectsAPrizegivingPublication(t *testing.T) {
	administrator, server := startAuthenticatedAdministratorWithPublicListener(t)
	fixture := newProgramResultFixture(t, administrator, server)
	fixture.act("correction-skip-to-final", "SkipToFinal")
	administrator.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	path := "/backstage/events/1/results"
	ceremony := strconv.FormatInt(fixture.ceremonyID, 10)
	targets := []string{"correction_scope", "correction_scope_session_id", "expected_correction_revision", "command_id"}
	submit := func(action string, extra url.Values) url.Values {
		t.Helper()
		page := getFrontendPage(t, administrator, server.address, path)
		values := frontendFormValues(t, page.body, `name="action" value="`+action+`"`, append(targets, "base_publication_revision")...)
		if values.Get("correction_scope") != "Prizegiving" || values.Get("correction_scope_session_id") != ceremony {
			t.Fatalf("%s form targets %v, want the Prizegiving of Ceremony %s", action, values, ceremony)
		}
		values.Set("csrf_token", requireFrontendCSRF(t, page))
		values.Set("action", action)
		maps.Copy(values, extra)
		if answer := postFrontendForm(t, administrator, server.address, path, values); answer.status != http.StatusSeeOther {
			t.Fatalf("%s = %d %q", action, answer.status, answer.body)
		}
		return values
	}
	page := getFrontendPage(t, administrator, server.address, path)
	corrected := regexp.MustCompile(`(?s)name="corrected_results_json"[^>]*>([^<]*)</textarea>`).FindStringSubmatch(page.body)
	if corrected == nil {
		t.Fatalf("Results page has no corrected Results JSON: %q", page.body)
	}
	saved := submit("save-results-correction", url.Values{
		"corrected_results_json": {html.UnescapeString(corrected[1])},
		"crew_reason":            {"The recipient name was misspelled."},
		"public_note":            {"Corrected after the Ceremony."},
	})
	if saved.Get("base_publication_revision") != "1" || saved.Get("expected_correction_revision") != "0" {
		t.Fatalf("first correction form = %v", saved)
	}
	submit("review-results-correction", nil)
	submit("publish-results-correction", nil)
	publication := fmt.Sprintf("/results/events/1/prizegiving/%s/revisions/2/results.json", ceremony)
	if published := getFrontendPage(t, authenticatedClient(t), server.publicAddress, publication); published.status != http.StatusOK ||
		!strings.Contains(published.body, "Corrected after the Ceremony.") {
		t.Fatalf("corrected Prizegiving publication = %d %q", published.status, published.body)
	}
	server.stop(t)
}
