package store

import (
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/ent"
	"github.com/dotwaffle/beamers/internal/sessionrules"
)

var ruleStart = time.Date(2026, 8, 21, 10, 0, 0, 0, time.UTC)

func validSessionCreate() SessionDraftCreate {
	return SessionDraftCreate{
		Ref: "talk", Title: "Talk", Type: "Break", AudienceVisibility: "Public",
		PlannedStart: ruleStart, PlannedEnd: ruleStart.Add(time.Hour),
		TimingPolicy: "FixedEnd", MinimumDurationSeconds: 1800,
		StartBoundary: "Soft", EndBoundary: "Soft",
		Lanes: []DraftTarget{{ID: 3}},
	}
}

// prospectRules builds the prospects of the edit over a stored Session 7
// on Lane 3 at Location 4, and returns the first rule that each breaks.
func prospectRules(t *testing.T, params EditDraftParams) []string {
	t.Helper()
	stored := sessionFactsOfCreation(validSessionCreate())
	stored.locationIDs = []int{4}
	prospects, err := sessionDraftProspects(params,
		func(id int) (sessionFacts, error) {
			if id != 7 {
				return sessionFacts{}, ErrDraftReference
			}
			return stored, nil
		},
		func(id int) (int, error) {
			if id != 3 {
				return 0, errors.New("unknown Lane")
			}
			return 4, nil
		})
	if err != nil {
		t.Fatalf("build prospects: %v", err)
	}
	broken := make([]string, 0, len(prospects))
	for _, prospect := range prospects {
		err := prospect.validate()
		var ruleErr *SessionRuleError
		switch {
		case err == nil:
			broken = append(broken, "")
		case errors.As(err, &ruleErr) && errors.Is(err, ErrDraftReference):
			broken = append(broken, ruleErr.Violations[0].Rule)
		default:
			t.Fatalf("validate prospect = %v, want a SessionRuleError", err)
		}
	}
	return broken
}

// TestSessionDraftProspectsApplyTheRules pins the store's own check of
// the Sessions that an edit makes. The domain layer refuses many of these
// inputs first, so the store check is tested without it.
func TestSessionDraftProspectsApplyTheRules(t *testing.T) {
	t.Parallel()
	noLane := validSessionCreate()
	noLane.Lanes = nil
	explicit := validSessionCreate()
	explicit.Locations = []DraftTarget{{ID: 9}}
	tests := []struct {
		name   string
		params EditDraftParams
		want   []string
	}{
		{"creation that infers its Location", EditDraftParams{Sessions: []SessionDraftCreate{validSessionCreate()}}, []string{""}},
		{"creation with an explicit Location", EditDraftParams{Sessions: []SessionDraftCreate{explicit}}, []string{""}},
		{"creation without a Lane", EditDraftParams{Sessions: []SessionDraftCreate{noLane}}, []string{sessionrules.RuleLanes}},
		{"update of the start past the end", EditDraftParams{Sessions: []SessionDraftCreate{
			{ID: 7, PlannedStart: ruleStart.Add(2 * time.Hour), UpdateFields: []string{"planned_start"}},
		}}, []string{sessionrules.RulePlannedTime}},
		{"two updates that move the start and then the end", EditDraftParams{Sessions: []SessionDraftCreate{
			{ID: 7, PlannedStart: ruleStart.Add(2 * time.Hour), UpdateFields: []string{"planned_start"}},
			{ID: 7, PlannedEnd: ruleStart.Add(3 * time.Hour), UpdateFields: []string{"planned_end"}},
		}}, []string{""}},
		{"update that removes the last Location", EditDraftParams{Sessions: []SessionDraftCreate{
			{ID: 7, RemoveLocations: []DraftTarget{{ID: 4}}, UpdateFields: []string{"remove_locations"}},
		}}, []string{sessionrules.RuleLocations}},
		{"update that replaces the Location with a new one", EditDraftParams{
			Locations: []LocationDraftCreate{{Ref: "side", Name: "Side"}},
			Sessions: []SessionDraftCreate{{
				ID: 7, AddLocations: []DraftTarget{{Ref: "side"}}, RemoveLocations: []DraftTarget{{ID: 4}},
				UpdateFields: []string{"add_locations", "remove_locations"},
			}},
		}, []string{""}},
		{"update that removes the new Location again", EditDraftParams{Sessions: []SessionDraftCreate{
			{ID: 7, AddLocations: []DraftTarget{{Ref: "side"}}, RemoveLocations: []DraftTarget{{ID: 4}}, UpdateFields: []string{"add_locations", "remove_locations"}},
			{ID: 7, RemoveLocations: []DraftTarget{{Ref: "side"}}, UpdateFields: []string{"remove_locations"}},
		}}, []string{sessionrules.RuleLocations}},
		{"minimum longer than the new Planned Time", EditDraftParams{Sessions: []SessionDraftCreate{
			{ID: 7, PlannedEnd: ruleStart.Add(10 * time.Minute), UpdateFields: []string{"planned_end"}},
		}}, []string{sessionrules.RuleMinimumDuration}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got := prospectRules(t, test.params)
			if len(got) != len(test.want) {
				t.Fatalf("prospect rules = %q, want %q", got, test.want)
			}
			for index := range got {
				if got[index] != test.want[index] {
					t.Fatalf("prospect rules = %q, want %q", got, test.want)
				}
			}
		})
	}
}

// TestCreationProspectInfersTheLocationThatTheEditGivesItsLane pins that
// the creation check infers a Location exactly as createSessionDraft does:
// from the Location that the same edit gives the Lane, else the stored
// one.
func TestCreationProspectInfersTheLocationThatTheEditGivesItsLane(t *testing.T) {
	t.Parallel()
	stored := func(int) (int, error) { return 4, nil }
	created := validSessionCreate()
	created.Lanes = []DraftTarget{{ID: 3}, {Ref: "new"}}
	moved := map[DraftTarget]DraftTarget{{ID: 3}: {Ref: "side"}, {Ref: "new"}: {Ref: "side"}}
	prospect, err := creationProspect(created, moved, stored)
	if err != nil {
		t.Fatalf("build the creation prospect: %v", err)
	}
	if len(prospect.locations) != 1 {
		t.Fatalf("inferred Locations = %v, want only the moved Location", prospect.locations)
	}
	if _, found := prospect.locations[DraftTarget{Ref: "side"}]; !found {
		t.Fatalf("inferred Locations = %v, want the Location that the edit gives the Lane", prospect.locations)
	}
	prospect, err = creationProspect(created, map[DraftTarget]DraftTarget{{Ref: "new"}: {ID: 4}}, stored)
	if err != nil || len(prospect.locations) != 1 {
		t.Fatalf("inferred Locations = %v, %v, want Location 4 once", prospect.locations, err)
	}
	prospect, err = creationProspect(created, map[DraftTarget]DraftTarget{{ID: 3}: {Ref: "side"}, {Ref: "new"}: {ID: 9}}, stored)
	if err != nil || len(prospect.locations) != 2 {
		t.Fatalf("inferred Locations = %v, %v, want the Location of each Lane", prospect.locations, err)
	}
}

func historyChange(id int, factKey, before string) *ent.DraftChange {
	return &ent.DraftChange{
		ID: id, TargetType: draftTargetSession, TargetID: 7, FactKey: factKey,
		PayloadJSON: `{"before":` + before + `,"after":null}`,
	}
}

// TestHistoryProspectsRestoreEachChangeInOrder pins that the history check
// restores every selected change in ID order, as the writes do, including
// one membership and a whole membership list.
func TestHistoryProspectsRestoreEachChangeInOrder(t *testing.T) {
	t.Parallel()
	// Each call builds its own facts, so cases share no slice.
	load := func(id int) (sessionFacts, error) {
		if id != 7 {
			return sessionFacts{}, ErrDraftReference
		}
		stored := sessionFactsOfCreation(validSessionCreate())
		stored.locationIDs = []int{4}
		return stored, nil
	}
	late := strconv.Quote(ruleStart.Add(2 * time.Hour).Format(time.RFC3339))
	tests := []struct {
		name    string
		changes []*ent.DraftChange
		want    string
	}{
		{"restore a start after the end", []*ent.DraftChange{historyChange(1, "planned_start", late)}, sessionrules.RulePlannedTime},
		{"restore the end too", []*ent.DraftChange{
			historyChange(1, "planned_start", late),
			historyChange(2, "planned_end", strconv.Quote(ruleStart.Add(3*time.Hour).Format(time.RFC3339))),
		}, ""},
		{"remove the only Location", []*ent.DraftChange{historyChange(1, "locations:4", "false")}, sessionrules.RuleLocations},
		{"restore an empty Lane list", []*ent.DraftChange{historyChange(1, "lanes", "[]")}, sessionrules.RuleLanes},
		{"replace the Lane list", []*ent.DraftChange{historyChange(1, "lanes", "[]"), historyChange(2, "lanes:5", "true")}, ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			prospects, err := historySessionProspects(test.changes, load)
			if err != nil || len(prospects) != 1 {
				t.Fatalf("history prospects = %v, %v, want one Session", prospects, err)
			}
			got := ""
			if violations := sessionrules.Validate(prospects[0].facts.rules()); len(violations) > 0 {
				got = violations[0].Rule
			}
			if got != test.want {
				t.Errorf("first broken rule = %q, want %q", got, test.want)
			}
		})
	}
	if _, err := historySessionProspects([]*ent.DraftChange{historyChange(1, "title", "null")}, load); !errors.Is(err, ErrDraftChangeIrreversible) {
		t.Errorf("prospect of a change without a prior value = %v, want %v", err, ErrDraftChangeIrreversible)
	}
}

// TestCorrectedSessionFactsApplyEachSelectedDetail pins that the Live
// Detail Correction check reads the corrected value of each selected
// detail and keeps the others.
func TestCorrectedSessionFactsApplyEachSelectedDetail(t *testing.T) {
	t.Parallel()
	stored := sessionFactsOfCreation(validSessionCreate())
	stored.locationIDs = []int{4}
	after := SessionDetails{Title: "Bad\x07title", Speaker: strings.Repeat("s", 201), PublicDetails: strings.Repeat("p", 10001)}
	for _, test := range []struct {
		field, rule string
	}{
		{draftFactTitle, sessionrules.RuleTitle},
		{draftFactSpeaker, sessionrules.RuleSpeaker},
		{draftFactPublicDetails, sessionrules.RulePublicDetails},
	} {
		corrected := correctedSessionFacts(stored, []string{test.field}, after)
		violations := sessionrules.Validate(corrected.rules())
		if len(violations) != 1 || violations[0].Rule != test.rule {
			t.Errorf("correction of %s breaks %+v, want only %s", test.field, violations, test.rule)
		}
	}
	unchanged := correctedSessionFacts(stored, nil, after)
	if violations := sessionrules.Validate(unchanged.rules()); len(violations) != 0 {
		t.Errorf("correction without fields breaks %+v, want none", violations)
	}
}
