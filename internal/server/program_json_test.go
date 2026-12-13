package server

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/auth"
	"github.com/dotwaffle/beamers/internal/command"
	"github.com/dotwaffle/beamers/internal/displays"
	"github.com/dotwaffle/beamers/internal/displayviews"
	"github.com/dotwaffle/beamers/internal/prizegivingvalue"
	"github.com/dotwaffle/beamers/internal/programcontrol"
	"github.com/dotwaffle/beamers/internal/store"
)

func testProgramJSONView() programcontrol.View {
	award := programcontrol.Item{
		Kind: programcontrol.ItemResult, Title: "Best Demo",
		Result: &programcontrol.ResultDetail{
			Ref: store.PrizegivingResultItemRef{
				Kind: prizegivingvalue.ItemEventAward, AwardKey: "best-demo", DisplayOrder: 2,
			},
			RevealSeed: 987654321, Status: prizegivingvalue.StageRevealing,
			Release: prizegivingvalue.ReleaseHeld,
			EventAward: store.EventAward{
				Key: "best-demo", Name: "Secret Recipient Award",
			},
		},
	}
	results := programcontrol.Item{
		Kind: programcontrol.ItemResult, Title: "Final results",
		Result: &programcontrol.ResultDetail{
			Ref: store.PrizegivingResultItemRef{
				Kind: prizegivingvalue.ItemCompetitionResults, CompetitionSessionID: 9, DisplayOrder: 0,
			},
			RevealSeed: 123456789, Status: prizegivingvalue.StagePending,
			Release: prizegivingvalue.ReleaseHeld, Replay: true,
			ScoreBars: []store.ProgramScoreBar{{EntryID: 4, BasisPoints: 9000}},
		},
	}
	entry := programcontrol.Item{Kind: programcontrol.ItemEntry, EntryID: 4, Title: "Aurora"}
	retry := programcontrol.Item{Kind: programcontrol.ItemEntry, EntryID: 4, Title: "Aurora", Retry: true}
	upcoming := programcontrol.Item{Kind: programcontrol.ItemUpcoming, Title: "Final upcoming"}
	return programcontrol.View{
		State: programcontrol.State{
			Channel: programcontrol.Channel{
				EventID: 1, SessionID: 5, Name: "Main Stage", Revision: 3,
				Items:   []programcontrol.Item{upcoming, entry, retry, results, award},
				Current: entry, Next: retry, Output: award,
				TakenAt: time.Date(2026, 8, 21, 12, 0, 0, 0, time.FixedZone("CEST", 7200)),
			},
			ControlRevision:   2,
			Owner:             &programcontrol.Owner{AccountID: 1, Name: "Ada", Connected: true},
			HandoverRequester: &programcontrol.Owner{AccountID: 2, Name: "Grace"},
			Preview:           results,
		},
		Generation:     "generation-1",
		EntryOrder:     &programcontrol.EntryOrder{Revision: 1, Fingerprint: "abc"},
		EntryRevisions: map[int]int{4: 6},
	}
}

func encodeTestProgramChannel(t *testing.T) []byte {
	t.Helper()
	statuses := []displays.Status{
		{ID: 3, Name: "Stage left", ViewKey: displayviews.CompetitionOutput, ProgramChannelID: 5, DeliveryState: displays.DeliveryUnstable},
		{ID: 4, Name: "Other channel", ViewKey: displayviews.CompetitionOutput, ProgramChannelID: 6},
	}
	encoded, err := json.Marshal(testProgramJSONChannel(t, testProgramJSONView(), statuses))
	if err != nil {
		t.Fatalf("encode channel: %v", err)
	}
	return encoded
}

// TestProgramJSONChannelHasTheDocumentedShape pins the member set of the
// channel read and that it never carries the reveal seed or Result data.
func TestProgramJSONChannelHasTheDocumentedShape(t *testing.T) {
	t.Parallel()
	encoded := encodeTestProgramChannel(t)
	for _, forbidden := range []string{
		"987654321", "123456789", "reveal_seed", "event_award", "score_bars",
		"competition_results", "basis_points", "reveal_method", "Secret Recipient Award",
	} {
		if strings.Contains(string(encoded), forbidden) {
			t.Fatalf("channel contains %q: %s", forbidden, encoded)
		}
	}
	var members map[string]jsontext.Value
	if err := json.Unmarshal(encoded, &members); err != nil {
		t.Fatalf("decode channel: %v", err)
	}
	want := []string{
		"event_id", "session_id", "name", "viewer_account_id", "control_generation",
		"live_state_revision", "control_state_revision", "taken_at", "current", "next",
		"preview", "program_output", "preview_unavailable", "items", "control_owner",
		"handover_requester", "consuming_displays", "entry_order",
	}
	if len(members) != len(want) {
		t.Fatalf("channel members = %d, want %d: %s", len(members), len(want), encoded)
	}
	for _, name := range want {
		if _, ok := members[name]; !ok {
			t.Fatalf("channel lacks %q: %s", name, encoded)
		}
	}
	var channel struct {
		TakenAt           string `json:"taken_at"`
		ConsumingDisplays []struct {
			DisplayID     int    `json:"display_id"`
			DeliveryState string `json:"delivery_state"`
		} `json:"consuming_displays"`
		Items []struct {
			EntryRevision *int `json:"entry_revision"`
			Result        *struct {
				Status  string `json:"status"`
				Release string `json:"release"`
				Replay  bool   `json:"replay"`
			} `json:"result"`
		} `json:"items"`
	}
	if err := json.Unmarshal(encoded, &channel); err != nil {
		t.Fatalf("decode channel: %v", err)
	}
	if channel.TakenAt != "2026-08-21T10:00:00.000Z" {
		t.Fatalf("taken_at = %q", channel.TakenAt)
	}
	if len(channel.ConsumingDisplays) != 1 || channel.ConsumingDisplays[0].DisplayID != 3 ||
		channel.ConsumingDisplays[0].DeliveryState != displays.DeliveryLagging {
		t.Fatalf("consuming displays = %+v", channel.ConsumingDisplays)
	}
	if channel.Items[1].EntryRevision == nil || *channel.Items[1].EntryRevision != 6 ||
		channel.Items[0].EntryRevision != nil {
		t.Fatalf("entry revisions = %+v", channel.Items)
	}
	if result := channel.Items[3].Result; result == nil || result.Status != "Pending" || !result.Replay {
		t.Fatalf("Result state = %+v", channel.Items[3])
	}
	var preview struct {
		Preview struct {
			Ref struct {
				Kind   string `json:"kind"`
				Result struct {
					Kind string `json:"kind"`
				} `json:"result"`
			} `json:"ref"`
		} `json:"preview"`
		PreviewUnavailable bool `json:"preview_unavailable"`
	}
	if err := json.Unmarshal(encoded, &preview); err != nil {
		t.Fatalf("decode Preview: %v", err)
	}
	if preview.Preview.Ref.Kind != "Result" || preview.Preview.Ref.Result.Kind != "CompetitionResults" ||
		preview.PreviewUnavailable {
		t.Fatalf("Preview = %+v", preview)
	}

	unavailable := testProgramJSONView()
	unavailable.Preview, unavailable.PreviewUnavailable = programcontrol.Item{}, true
	encoded, err := json.Marshal(testProgramJSONChannel(t, unavailable, nil))
	if err != nil {
		t.Fatalf("encode channel: %v", err)
	}
	members = nil
	if err = json.Unmarshal(encoded, &members); err != nil {
		t.Fatalf("decode channel: %v", err)
	}
	if _, present := members["preview"]; present || string(members["preview_unavailable"]) != "true" ||
		string(members["consuming_displays"]) != "[]" {
		t.Fatalf("channel with an unavailable Preview = %s", encoded)
	}
}

// TestProgramJSONItemRefsRoundTrip pins that every item reference of the
// channel read decodes through the strict command decoder and names the
// same Program Item, so the client can echo it unchanged.
func TestProgramJSONItemRefsRoundTrip(t *testing.T) {
	t.Parallel()
	encoded := encodeTestProgramChannel(t)
	var channel struct {
		Items []struct {
			Ref jsontext.Value `json:"ref"`
		} `json:"items"`
	}
	if err := json.Unmarshal(encoded, &channel); err != nil {
		t.Fatalf("decode channel: %v", err)
	}
	source := testProgramJSONView().Channel.Items
	if len(channel.Items) != len(source) {
		t.Fatalf("items = %d, want %d", len(channel.Items), len(source))
	}
	for index, item := range channel.Items {
		var ref programJSONItemRef
		if err := json.Unmarshal(item.Ref, &ref, json.RejectUnknownMembers(true)); err != nil {
			t.Fatalf("strict decode of %s: %v", item.Ref, err)
		}
		if failure := validateProgramJSONItemRef("item", &ref); failure != nil {
			t.Fatalf("validate %s: %+v", item.Ref, failure.body)
		}
		decoded := programItemFromJSON(&ref)
		want := source[index]
		same := store.ProgramItem{
			Kind: store.ProgramItemKind(decoded.Kind), EntryID: decoded.EntryID,
			Retry: decoded.Retry, Result: decoded.Result,
		}.SameIdentity(store.ProgramItem{
			Kind: store.ProgramItemKind(want.Kind), EntryID: want.EntryID,
			Retry: want.Retry, Result: want.Result,
		})
		if !same {
			t.Fatalf("ref %s names %+v, want %+v", item.Ref, decoded, want)
		}
	}
}

// TestProgramJSONCompetitionAwardRefNamesItsResult pins that a command
// reference to a Competition Award maps each member to the stored Result
// Item reference. The channel fixture has no Competition Award.
func TestProgramJSONCompetitionAwardRefNamesItsResult(t *testing.T) {
	t.Parallel()
	encoded := `{"kind":"Result","result":{"kind":"CompetitionAward",` +
		`"competition_session_id":17,"award_key":"jury","display_order":2}}`
	var ref programJSONItemRef
	if err := json.Unmarshal([]byte(encoded), &ref, json.RejectUnknownMembers(true)); err != nil {
		t.Fatalf("strict decode of %s: %v", encoded, err)
	}
	if failure := validateProgramJSONItemRef("item", &ref); failure != nil {
		t.Fatalf("validate %s: %+v", encoded, failure.body)
	}
	item := programItemFromJSON(&ref)
	want := store.PrizegivingResultItemRef{
		Kind: prizegivingvalue.ItemCompetitionAward, CompetitionSessionID: 17,
		AwardKey: "jury", DisplayOrder: 2,
	}
	if item.Kind != programcontrol.ItemResult || item.Result == nil || item.Result.Ref != want {
		t.Fatalf("Competition Award ref names %+v, want a Result with %+v", item, want)
	}
}

// testProgramJSONChannel projects a View that the test knows to be valid,
// for the viewer Account 1.
func testProgramJSONChannel(
	t *testing.T,
	view programcontrol.View,
	statuses []displays.Status,
) programJSONChannel {
	t.Helper()
	channel, err := programJSONChannelFrom(view, 1, statuses)
	if err != nil {
		t.Fatalf("project the Program Channel: %v", err)
	}
	return channel
}

func decodeTestProgramTake(t *testing.T, body string) *jsonFailure {
	t.Helper()
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/crew/program/5/take", strings.NewReader(body))
	request.SetPathValue("sessionID", "5")
	var decoded programJSONCommand[programJSONTake]
	failure := decodeProgramJSONCommand(validateProgramJSONTake)(request, &decoded)
	if failure == nil && decoded.sessionID != 5 {
		t.Fatalf("decoded session = %d", decoded.sessionID)
	}
	return failure
}

func TestProgramJSONCommandsDecodeStrictly(t *testing.T) {
	t.Parallel()
	const valid = `{"event_id":1,"command_id":"program-take-1","expected_account_id":1,` +
		`"expected_control_state_revision":2,"control_generation":"g","expected_live_state_revision":3,` +
		`"expected_entry_order_revision":0,"entry_order_fingerprint":"f",` +
		`"preview":{"kind":"Entry","entry_id":4}}`
	if failure := decodeTestProgramTake(t, valid); failure != nil {
		t.Fatalf("valid Take = %+v", failure.body)
	}
	// Only an Entry Take carries the Entry Order guard.
	standby := strings.Replace(
		strings.Replace(valid, `"expected_entry_order_revision":0,"entry_order_fingerprint":"f",`, ``, 1),
		`{"kind":"Entry","entry_id":4}`, `{"kind":"Standby"}`, 1,
	)
	if failure := decodeTestProgramTake(t, standby); failure != nil {
		t.Fatalf("valid Standby Take = %+v", failure.body)
	}
	negativeStandby := strings.Replace(standby, `"preview"`, `"expected_entry_order_revision":-1,"preview"`, 1)
	if failure := decodeTestProgramTake(t, negativeStandby); failure == nil ||
		failure.body.Message != "expected_entry_order_revision is invalid" {
		t.Fatalf("Standby Take with a negative Entry Order revision = %+v", failure)
	}
	replace := func(old, replacement string) string {
		if !strings.Contains(valid, old) {
			t.Fatalf("test body lacks %q", old)
		}
		return strings.Replace(valid, old, replacement, 1)
	}
	cases := map[string]struct {
		body    string
		message string
	}{
		"missing generation":         {replace(`"control_generation":"g",`, ``), "control_generation is required"},
		"missing Account":            {replace(`"expected_account_id":1,`, ``), "expected_account_id is required"},
		"zero Account":               {replace(`"expected_account_id":1`, `"expected_account_id":0`), "expected_account_id is invalid"},
		"empty generation":           {replace(`"control_generation":"g"`, `"control_generation":""`), "control_generation is invalid"},
		"missing live revision":      {replace(`"expected_live_state_revision":3,`, ``), "expected_live_state_revision is required"},
		"missing order revision":     {replace(`"expected_entry_order_revision":0,`, ``), "expected_entry_order_revision is required"},
		"negative order revision":    {replace(`"expected_entry_order_revision":0`, `"expected_entry_order_revision":-1`), "expected_entry_order_revision is invalid"},
		"missing fingerprint":        {replace(`"entry_order_fingerprint":"f",`, ``), "entry_order_fingerprint is required"},
		"empty fingerprint":          {replace(`"entry_order_fingerprint":"f"`, `"entry_order_fingerprint":""`), "entry_order_fingerprint is required"},
		"negative control revision":  {replace(`"expected_control_state_revision":2`, `"expected_control_state_revision":-1`), "expected_control_state_revision is invalid"},
		"missing event":              {replace(`"event_id":1,`, ``), "event_id is required"},
		"zero event":                 {replace(`"event_id":1`, `"event_id":0`), "event_id is invalid"},
		"bad command ID":             {replace(`"program-take-1"`, `""`), "command_id is invalid"},
		"missing Preview":            {replace(`,"preview":{"kind":"Entry","entry_id":4}`, ``), "preview is required"},
		"item for Preview":           {replace(`"preview"`, `"item"`), "invalid request body"},
		"unknown kind":               {replace(`"kind":"Entry"`, `"kind":"PROGRAM_ITEM_KIND_ENTRY"`), "preview.kind is invalid"},
		"Result without a reference": {replace(`"kind":"Entry"`, `"kind":"Result"`), "preview.result is invalid"},
		"Entry with a Result":        {replace(`"entry_id":4}`, `"entry_id":4,"result":{"kind":"EventAward","display_order":1}}`), "preview.result is invalid"},
		"unknown member in item":     {replace(`"entry_id":4}`, `"entry_id":4,"title":"x"}`), "invalid request body"},
		"camelCase member":           {replace(`"command_id"`, `"commandId"`), "invalid request body"},
		"revision as a string":       {replace(`"expected_live_state_revision":3`, `"expected_live_state_revision":"3"`), "invalid request body"},
	}
	for name, testCase := range cases {
		failure := decodeTestProgramTake(t, testCase.body)
		if failure == nil || failure.status != http.StatusBadRequest ||
			failure.body.Code != jsonCodeInvalidArgument || failure.body.Message != testCase.message {
			t.Errorf("%s: failure = %+v, want message %q", name, failure, testCase.message)
		}
	}

	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/crew/program/x/take", strings.NewReader(valid))
	request.SetPathValue("sessionID", "x")
	var decoded programJSONCommand[programJSONTake]
	if failure := decodeProgramJSONCommand(validateProgramJSONTake)(request, &decoded); failure == nil ||
		failure.status != http.StatusNotFound {
		t.Fatalf("bad session path = %+v, want 404", failure)
	}
}

func TestProgramJSONResultReferencesNeedTheirMembers(t *testing.T) {
	t.Parallel()
	kind := func(value string) *string { return &value }
	order := 1
	for name, ref := range map[string]*programJSONItemRef{
		"missing result kind":   {Kind: kind("Result"), Result: &programJSONResultItemRef{DisplayOrder: &order}},
		"missing display order": {Kind: kind("Result"), Result: &programJSONResultItemRef{Kind: kind("EventAward")}},
		"unknown result kind":   {Kind: kind("Result"), Result: &programJSONResultItemRef{Kind: kind("Award"), DisplayOrder: &order}},
		"missing kind":          {},
		"negative Entry":        {Kind: kind("Entry"), EntryID: -1},
	} {
		if failure := validateProgramJSONItemRef("item", ref); failure == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// TestProgramJSONCommandRefusalsNeedARecord pins that every handler
// refusal of a Program command is answered with its code only when a
// Command Receipt records it. The Account mismatch is the one exception:
// the handler raises it before the service runs.
func TestProgramJSONCommandRefusalsNeedARecord(t *testing.T) {
	t.Parallel()
	route := accountJSONRoute[struct{}, struct{}]{errors: programJSONCommandErrors}
	for _, rule := range programJSONCommandErrors {
		if errors.Is(rule.err, errProgramAccountMismatch) ||
			errors.Is(rule.err, programcontrol.ErrTimedRevealSettlement) {
			continue
		}
		if failure := route.failure(rule.err); failure.body.Code != jsonCodeInternal || failure.body.Recorded {
			t.Errorf("unrecorded %v = %+v, want internal", rule.err, failure.body)
		}
		failure := route.failure(&command.RecordedError{Err: rule.err})
		if failure.body.Code != rule.code || failure.status != rule.status || !failure.body.Recorded {
			t.Errorf("recorded %v = %d %+v, want %d %s", rule.err, failure.status, failure.body, rule.status, rule.code)
		}
		if strings.Contains(failure.body.Message, rule.err.Error()) {
			t.Errorf("message of %v repeats the error text", rule.err)
		}
	}
	failure := route.failure(errProgramAccountMismatch)
	if failure.status != http.StatusConflict || failure.body.Code != jsonCodeAccountMismatch || failure.body.Recorded {
		t.Fatalf("Account mismatch = %d %+v", failure.status, failure.body)
	}
}

// TestHostConflictIsNotARecordedCrewRefusal pins the answer to a Result
// action that the host could not settle: no receipt records it, so the
// answer is unavailable with no recorded member, and the console keeps the
// command to send again.
func TestHostConflictIsNotARecordedCrewRefusal(t *testing.T) {
	t.Parallel()
	route := accountJSONRoute[struct{}, struct{}]{errors: programJSONCommandErrors}
	failure := route.failure(programcontrol.ErrTimedRevealSettlement)
	if failure.status != http.StatusServiceUnavailable || failure.body.Code != jsonCodeUnavailable || failure.body.Recorded {
		t.Fatalf("settlement failure = %d %+v, want 503 unavailable unrecorded", failure.status, failure.body)
	}
}

// TestProgramJSONRoutesNeverAnswerStaleCodesUnrecorded pins, for each
// table of the Program routes, that aborted, failed_precondition and
// control_generation_stale are answered only with recorded, even when a
// rule omits recordedOnly.
func TestProgramJSONRoutesNeverAnswerStaleCodesUnrecorded(t *testing.T) {
	t.Parallel()
	for name, table := range map[string][]jsonErrorRule{
		"channel": programJSONReadErrors, "commands": programJSONCommandErrors,
	} {
		for _, rule := range table {
			loose := rule
			loose.recordedOnly = false
			route := accountJSONRoute[struct{}, struct{}]{errors: []jsonErrorRule{loose}}
			failure := route.failure(rule.err)
			switch failure.body.Code {
			case jsonCodeAborted, jsonCodeFailedPrecondition, jsonCodeControlGenerationStale:
				t.Errorf("%s: unrecorded %v answers %s", name, rule.err, failure.body.Code)
			}
		}
	}
}

// TestProgramJSONCommandsCheckTheAccountFirst pins that a command naming
// another Account is refused before the service runs: the handlers have
// no service here, so any call into it would panic.
func TestProgramJSONCommandsCheckTheAccountFirst(t *testing.T) {
	t.Parallel()
	handlers := programJSONHandlers{}
	actor := auth.Account{ID: 1}
	other, generation, commandID, revision, eventID := 2, "g", "program-x", 0, 1
	common := programJSONCommon{
		EventID: &eventID, CommandID: &commandID, ExpectedAccountID: &other,
		ExpectedControlStateRevision: &revision, ControlGeneration: &generation,
	}
	calls := map[string]func() error{
		"control": func() error {
			_, err := handlers.control(t.Context(), actor, nil,
				programJSONCommand[programJSONControl]{body: programJSONControl{programJSONCommon: common}})
			return err
		},
		"select-preview": func() error {
			_, err := handlers.selectPreview(t.Context(), actor, nil,
				programJSONCommand[programJSONSelectPreview]{body: programJSONSelectPreview{programJSONCommon: common}})
			return err
		},
		"take": func() error {
			_, err := handlers.take(t.Context(), actor, nil,
				programJSONCommand[programJSONTake]{body: programJSONTake{programJSONCommon: common}})
			return err
		},
		"defer-entry": func() error {
			_, err := handlers.deferEntry(t.Context(), actor, nil,
				programJSONCommand[programJSONDeferEntry]{body: programJSONDeferEntry{programJSONCommon: common}})
			return err
		},
		"result-action": func() error {
			_, err := handlers.resultAction(t.Context(), actor, nil,
				programJSONCommand[programJSONResultAction]{body: programJSONResultAction{programJSONCommon: common}})
			return err
		},
	}
	for name, call := range calls {
		if err := call(); !errors.Is(err, errProgramAccountMismatch) {
			t.Errorf("%s with another Account = %v", name, err)
		}
	}
}

// TestProgramJSONChannelAnswerIsWrapped pins the outer member of the
// channel read.
func TestProgramJSONChannelAnswerIsWrapped(t *testing.T) {
	t.Parallel()
	encoded, err := json.Marshal(programJSONChannelAnswer{
		Channel: testProgramJSONChannel(t, testProgramJSONView(), nil),
	})
	if err != nil {
		t.Fatalf("encode answer: %v", err)
	}
	var members map[string]jsontext.Value
	if err = json.Unmarshal(encoded, &members); err != nil {
		t.Fatalf("decode answer: %v", err)
	}
	if len(members) != 1 || members["channel"] == nil {
		t.Fatalf("channel answer = %s", encoded)
	}
}

// TestProgramJSONRouteContracts pins the contracts of the Program routes:
// no route commits on a read, so a drain serves the channel read, and every
// route answers in the JSON error form.
func TestProgramJSONRouteContracts(t *testing.T) {
	t.Parallel()
	mux := newRouteMux()
	registerProgramJSONRoutes(mux, jsonDependencies{}, programJSONHandlers{})
	// Each route maps to whether it is a command.
	routes := map[string]bool{
		"/crew/program/{sessionID}/channel":        false,
		"/crew/program/{sessionID}/control":        true,
		"/crew/program/{sessionID}/select-preview": true,
		"/crew/program/{sessionID}/take":           true,
		"/crew/program/{sessionID}/defer-entry":    true,
		"/crew/program/{sessionID}/result-action":  true,
	}
	if len(mux.contracts) != len(routes) {
		t.Fatalf("Program JSON routes = %d, want %d", len(mux.contracts), len(routes))
	}
	for pattern, isCommand := range routes {
		contract, ok := mux.contracts[pattern]
		if !ok || contract.kind != crewInterface || !contract.jsonErrors || contract.mutatesOnRead {
			t.Errorf("%s contract = %+v", pattern, contract)
		}
		if isCommand && contract.maxBodyBytes != maxProgramCommandBodyBytes {
			t.Errorf("%s body limit = %d", pattern, contract.maxBodyBytes)
		}
	}
}

// TestProgramJSONReadRefusals pins the answers of the channel read: it
// records nothing, so no answer carries recorded.
func TestProgramJSONReadRefusals(t *testing.T) {
	t.Parallel()
	route := accountJSONRoute[struct{}, struct{}]{errors: programJSONReadErrors}
	for err, want := range map[error]struct {
		status int
		code   string
	}{
		programcontrol.ErrOperatorRequired: {http.StatusForbidden, jsonCodePermissionDenied},
		programcontrol.ErrProgramItem:      {http.StatusNotFound, jsonCodeNotFound},
		errors.New("store failed"):         {http.StatusInternalServerError, jsonCodeInternal},
	} {
		failure := route.failure(err)
		if failure.status != want.status || failure.body.Code != want.code || failure.body.Recorded {
			t.Errorf("read %v = %d %+v", err, failure.status, failure.body)
		}
	}
}

// The console fixtures pin the JSON that control.js reads and sends to the
// Go projection and decoders. control_test.js reads the same files.
const (
	consoleChannelFixture       = "../programview/testdata/channel.json"
	consoleResultChannelFixture = "../programview/testdata/result-channel.json"
	consoleCommandsFixture      = "../programview/testdata/commands.json"
)

func consoleFixtureView() programcontrol.View {
	item := func(kind programcontrol.ItemKind, entryID int, title string) programcontrol.Item {
		return programcontrol.Item{Kind: kind, EntryID: entryID, Title: title}
	}
	upcoming := item(programcontrol.ItemUpcoming, 0, "Final upcoming")
	starting := item(programcontrol.ItemStarting, 0, "Final starting")
	aurora := item(programcontrol.ItemEntry, 4, "Aurora")
	beacon := item(programcontrol.ItemEntry, 5, "Beacon")
	return programcontrol.View{
		State: programcontrol.State{
			Channel: programcontrol.Channel{
				EventID: 1, SessionID: 2, Name: "Final", Revision: 7,
				Items: []programcontrol.Item{
					upcoming, starting, aurora, beacon,
					item(programcontrol.ItemEnding, 0, "Final ending"),
					item(programcontrol.ItemStandby, 0, "Standby"),
				},
				Previous: upcoming, Current: starting, Next: aurora, Output: starting,
				TakenAt: time.Date(2026, 8, 21, 12, 0, 0, 0, time.UTC),
			},
			ControlRevision: 3,
			Owner:           &programcontrol.Owner{AccountID: 1, Name: "Ada Admin", Connected: true},
			Preview:         aurora,
		},
		Generation:     "generation-fixture",
		EntryOrder:     &programcontrol.EntryOrder{Revision: 2, Fingerprint: "fingerprint-fixture"},
		EntryRevisions: map[int]int{4: 6, 5: 1},
	}
}

// consoleResultFixtureView is a Prizegiving channel: a Taken Result on
// Program Output, and a Pending Result with the same title as Next and
// Preview.
func consoleResultFixtureView() programcontrol.View {
	result := func(
		ref store.PrizegivingResultItemRef,
		status prizegivingvalue.StageStatus,
	) programcontrol.Item {
		return programcontrol.Item{
			Kind: programcontrol.ItemResult, Title: "Best",
			Result: &programcontrol.ResultDetail{
				Ref: ref, Status: status, Release: prizegivingvalue.ReleaseHeld,
			},
		}
	}
	onStage := result(store.PrizegivingResultItemRef{
		Kind: prizegivingvalue.ItemCompetitionResults, CompetitionSessionID: 3, DisplayOrder: 1,
	}, prizegivingvalue.StageTaken)
	next := result(store.PrizegivingResultItemRef{
		Kind: prizegivingvalue.ItemEventAward, AwardKey: "best", DisplayOrder: 2,
	}, prizegivingvalue.StagePending)
	return programcontrol.View{
		State: programcontrol.State{
			Channel: programcontrol.Channel{
				EventID: 1, SessionID: 2, Name: "Prizegiving", Revision: 9,
				Items:   []programcontrol.Item{onStage, next},
				Current: onStage, Next: next, Output: onStage,
				TakenAt: time.Date(2026, 8, 21, 14, 0, 0, 0, time.UTC),
			},
			ControlRevision: 4,
			Owner:           &programcontrol.Owner{AccountID: 1, Name: "Ada Admin", Connected: true},
			Preview:         next,
		},
		Generation: "generation-fixture",
	}
}

func TestProgramJSONMatchesTheConsoleFixtures(t *testing.T) {
	t.Parallel()
	for path, view := range map[string]programcontrol.View{
		consoleChannelFixture:       consoleFixtureView(),
		consoleResultChannelFixture: consoleResultFixtureView(),
	} {
		encoded, err := json.Marshal(programJSONChannelAnswer{
			Channel: testProgramJSONChannel(t, view, nil),
		})
		if err != nil {
			t.Fatalf("encode console channel: %v", err)
		}
		if os.Getenv("UPDATE_CONSOLE_FIXTURES") != "" {
			if err = os.WriteFile(path, append(encoded, '\n'), 0o600); err != nil {
				t.Fatalf("write console channel fixture: %v", err)
			}
		}
		fixture, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read console channel fixture: %v", err)
		}
		if string(fixture) != string(encoded)+"\n" {
			t.Fatalf("console channel fixture %s differs from the projection:\n%s\n%s", path, fixture, encoded)
		}
	}

	raw, err := os.ReadFile(consoleCommandsFixture)
	if err != nil {
		t.Fatalf("read console commands fixture: %v", err)
	}
	var commands []struct {
		Route string `json:"route"`
		Body  string `json:"body"`
	}
	if err = json.Unmarshal(raw, &commands); err != nil {
		t.Fatalf("decode console commands fixture: %v", err)
	}
	decoders := map[string]func(*http.Request) *jsonFailure{
		"control": func(request *http.Request) *jsonFailure {
			var decoded programJSONCommand[programJSONControl]
			return decodeProgramJSONCommand(validateProgramJSONControl)(request, &decoded)
		},
		"select-preview": func(request *http.Request) *jsonFailure {
			var decoded programJSONCommand[programJSONSelectPreview]
			return decodeProgramJSONCommand(validateProgramJSONSelectPreview)(request, &decoded)
		},
		"take": func(request *http.Request) *jsonFailure {
			var decoded programJSONCommand[programJSONTake]
			return decodeProgramJSONCommand(validateProgramJSONTake)(request, &decoded)
		},
		"defer-entry": func(request *http.Request) *jsonFailure {
			var decoded programJSONCommand[programJSONDeferEntry]
			return decodeProgramJSONCommand(validateProgramJSONDeferEntry)(request, &decoded)
		},
		"result-action": func(request *http.Request) *jsonFailure {
			var decoded programJSONCommand[programJSONResultAction]
			return decodeProgramJSONCommand(validateProgramJSONResultAction)(request, &decoded)
		},
	}
	seen := map[string]bool{}
	for _, sent := range commands {
		decode, known := decoders[sent.Route]
		if !known {
			t.Fatalf("console sends to unknown route %q", sent.Route)
		}
		request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader(sent.Body))
		request.SetPathValue("sessionID", "2")
		if failure := decode(request); failure != nil {
			t.Fatalf("console %s body %s refused: %+v", sent.Route, sent.Body, failure.body)
		}
		seen[sent.Route] = true
	}
	if len(seen) != len(decoders) {
		t.Fatalf("console fixture covers %v, want every route of the console", seen)
	}
}

// TestProgramJSONChannelSendsEntryOrderRevisionZero pins that the channel
// sends an Entry Order at revision 0. The console copies the revision into
// an Entry Take, which needs it.
func TestProgramJSONChannelSendsEntryOrderRevisionZero(t *testing.T) {
	t.Parallel()
	view := testProgramJSONView()
	view.EntryOrder = &programcontrol.EntryOrder{Revision: 0, Fingerprint: "abc"}
	encoded, err := json.Marshal(testProgramJSONChannel(t, view, nil))
	if err != nil {
		t.Fatalf("encode channel: %v", err)
	}
	if !strings.Contains(string(encoded), `"entry_order":{"revision":0,"fingerprint":"abc"}`) {
		t.Fatalf("channel at Entry Order revision 0 = %s", encoded)
	}
}

// TestProgramJSONNarrowsConsumingDeliveryStates pins that the Program
// Channel reports only the delivery states that an Operator acts on. Each
// other state, and a missing state, reads as Lagging.
func TestProgramJSONNarrowsConsumingDeliveryStates(t *testing.T) {
	t.Parallel()
	for state, want := range map[string]string{
		displays.DeliveryApplied:           displays.DeliveryApplied,
		displays.DeliveryOffline:           displays.DeliveryOffline,
		displays.DeliveryLagging:           displays.DeliveryLagging,
		displays.DeliveryUnstable:          displays.DeliveryLagging,
		displays.DeliveryExcessivelySkewed: displays.DeliveryLagging,
		"":                                 displays.DeliveryLagging,
	} {
		if got := consumingDeliveryState(state); got != want {
			t.Errorf("consumingDeliveryState(%q) = %q, want %q", state, got, want)
		}
	}
}

// TestProgramJSONDeferEntryNeedsAnEntry pins that a Defer command without
// a positive entry_id is refused before the service runs.
func TestProgramJSONDeferEntryNeedsAnEntry(t *testing.T) {
	t.Parallel()
	const valid = `{"event_id":1,"command_id":"program-defer-1","expected_account_id":1,` +
		`"expected_control_state_revision":2,"control_generation":"g",` +
		`"entry_id":4,"expected_entry_revision":1,"expected_program_revision":3}`
	decode := func(body string) *jsonFailure {
		request := httptest.NewRequestWithContext(
			t.Context(), http.MethodPost, "/crew/program/5/defer-entry", strings.NewReader(body),
		)
		request.SetPathValue("sessionID", "5")
		var decoded programJSONCommand[programJSONDeferEntry]
		return decodeProgramJSONCommand(validateProgramJSONDeferEntry)(request, &decoded)
	}
	if failure := decode(valid); failure != nil {
		t.Fatalf("valid Defer = %+v", failure.body)
	}
	for name, testCase := range map[string]struct{ old, replacement, message string }{
		"missing Entry":  {`"entry_id":4,`, ``, "entry_id is required"},
		"zero Entry":     {`"entry_id":4`, `"entry_id":0`, "entry_id is invalid"},
		"negative Entry": {`"entry_id":4`, `"entry_id":-4`, "entry_id is invalid"},
	} {
		if !strings.Contains(valid, testCase.old) {
			t.Fatalf("%s: test body lacks %q", name, testCase.old)
		}
		failure := decode(strings.Replace(valid, testCase.old, testCase.replacement, 1))
		if failure == nil || failure.status != http.StatusBadRequest ||
			failure.body.Code != jsonCodeInvalidArgument || failure.body.Message != testCase.message {
			t.Errorf("%s: failure = %+v, want message %q", name, failure, testCase.message)
		}
	}
}

// TestProgramJSONAnswersRecordedRefusals pins, from a table that does not
// come from the route rules, the answer to each refusal that a store check
// records and to a second Reveal of one Result.
func TestProgramJSONAnswersRecordedRefusals(t *testing.T) {
	t.Parallel()
	route := accountJSONRoute[struct{}, struct{}]{errors: programJSONCommandErrors}
	for _, testCase := range []struct {
		err    error
		status int
		code   string
	}{
		{programcontrol.ErrEventNotActive, http.StatusConflict, "failed_precondition"},
		{programcontrol.ErrPrizegivingNotLive, http.StatusConflict, "failed_precondition"},
		{programcontrol.ErrEntryOrderLocked, http.StatusConflict, "failed_precondition"},
		{programcontrol.ErrEntryOrderInvalid, http.StatusBadRequest, "invalid_argument"},
		{programcontrol.ErrEntryNotFound, http.StatusNotFound, "not_found"},
		{programcontrol.ErrSessionNotFound, http.StatusNotFound, "not_found"},
		{programcontrol.ErrResultTransition, http.StatusConflict, "failed_precondition"},
	} {
		failure := route.failure(&command.RecordedError{Err: testCase.err})
		if failure.status != testCase.status || failure.body.Code != testCase.code || !failure.body.Recorded {
			t.Errorf("recorded %v = %d %+v, want %d %s recorded",
				testCase.err, failure.status, failure.body, testCase.status, testCase.code)
		}
	}
}

// TestProgramJSONChannelRefusesAnUnknownResultState pins that the channel
// projection fails when a Result Item has a Status or a Release that the
// documented shape does not name. It checks each place that holds an Item.
func TestProgramJSONChannelRefusesAnUnknownResultState(t *testing.T) {
	t.Parallel()
	unknown := func(status prizegivingvalue.StageStatus, release prizegivingvalue.ReleaseState) programcontrol.Item {
		item := testProgramJSONView().Channel.Output
		detail := *item.Result
		detail.Status, detail.Release = status, release
		item.Result = &detail
		return item
	}
	for name, change := range map[string]func(*programcontrol.View){
		"Status of Current": func(view *programcontrol.View) {
			view.Channel.Current = unknown("mystery", prizegivingvalue.ReleaseHeld)
		},
		"Release of Current": func(view *programcontrol.View) {
			view.Channel.Current = unknown(prizegivingvalue.StageRevealing, "mystery")
		},
		"empty Release of Previous": func(view *programcontrol.View) {
			view.Channel.Previous = unknown(prizegivingvalue.StageRevealed, "")
		},
		"Status of Next": func(view *programcontrol.View) {
			view.Channel.Next = unknown("", prizegivingvalue.ReleaseReady)
		},
		"Status of Preview": func(view *programcontrol.View) {
			view.Preview = unknown("mystery", prizegivingvalue.ReleaseHeld)
		},
		"Status of Program Output": func(view *programcontrol.View) {
			view.Channel.Output = unknown("mystery", prizegivingvalue.ReleaseHeld)
		},
		"Release of a listed Item": func(view *programcontrol.View) {
			view.Channel.Items = append(view.Channel.Items, unknown(prizegivingvalue.StagePending, "mystery"))
		},
	} {
		view := testProgramJSONView()
		change(&view)
		if _, err := programJSONChannelFrom(view, 1, nil); !errors.Is(err, errProgramJSONResultState) {
			t.Errorf("%s: projection error = %v, want errProgramJSONResultState", name, err)
		}
	}
	route := accountJSONRoute[struct{}, struct{}]{errors: programJSONReadErrors}
	if failure := route.failure(errProgramJSONResultState); failure.status != http.StatusInternalServerError ||
		failure.body.Code != jsonCodeInternal {
		t.Errorf("channel read with an unknown Result state = %d %+v, want 500 internal", failure.status, failure.body)
	}
}
