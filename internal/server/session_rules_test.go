package server

import (
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/rundown"
	"github.com/dotwaffle/beamers/internal/sessioncontrol"
	"github.com/dotwaffle/beamers/internal/sessionrules"
)

// TestPlanningFormErrorsTargetTheRefusedSession pins that a Session rule
// refusal names the field of the Session that it refuses, also when the
// form posts only change IDs, as Discard and Revert do.
func TestPlanningFormErrorsTargetTheRefusedSession(t *testing.T) {
	t.Parallel()
	_, formErrors := planningFormErrors(&rundown.ValidationError{
		Field: "sessions.planned_end", Message: "must be after planned_start", SessionID: 42, Rule: "planned_time",
	}, url.Values{"change_id": {"7"}})
	if len(formErrors) != 1 || formErrors[0].FieldID != "session-42-planned-end" ||
		formErrors[0].Message != "must be after planned_start" {
		t.Fatalf("errors = %#v, want the planned end of Session 42", formErrors)
	}
}

// TestPlanningShowsEverySessionRuleOnAField pins that each field that a
// Session rule refusal can name has a Planning field.
func TestPlanningShowsEverySessionRuleOnAField(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 8, 21, 10, 0, 0, 0, time.UTC)
	long := strings.Repeat("x", 10001)
	broken := []sessionrules.Session{
		{Speaker: long, PublicDetails: long, CrewNotes: long, MinimumDuration: -1},
		{Type: sessionrules.TypePresentation, SubmissionDeadline: start},
		{Type: sessionrules.TypeCompetition, UploadDeadline: start, EntryDefault: "Unknown"},
		{Type: "Break", PlannedStart: start, PlannedEnd: start.Add(time.Hour), MinimumDuration: 2 * time.Hour},
	}
	seen := make(map[string]bool)
	for _, session := range broken {
		for _, violation := range sessionrules.Validate(session) {
			seen[violation.Rule] = true
			field := rundown.ViolationField(violation)
			if mapped, _ := planningValidationField(field); mapped == "" {
				t.Errorf("rule %s names field %q, which the Planning page does not show", violation.Rule, field)
			}
		}
	}
	for _, rule := range []string{
		sessionrules.RuleTitle, sessionrules.RuleType, sessionrules.RuleAudienceVisibility, sessionrules.RulePlannedTime,
		sessionrules.RuleTimingPolicy, sessionrules.RuleMinimumDuration, sessionrules.RuleBoundary,
		sessionrules.RuleCompetitionFacts, sessionrules.RuleUploadDeadline, sessionrules.RuleSubmissionDeadline,
		sessionrules.RuleEntryDefault, sessionrules.RuleSpeaker, sessionrules.RulePublicDetails,
		sessionrules.RuleCrewNotes, sessionrules.RuleLanes, sessionrules.RuleLocations,
	} {
		if !seen[rule] {
			t.Errorf("no fixture breaks rule %s", rule)
		}
	}
}

// TestOperationsShowALiveCorrectionRuleRefusal pins that a Live Detail
// Correction refused by a Session rule tells the operator the rule and
// where to fix it.
func TestOperationsShowALiveCorrectionRuleRefusal(t *testing.T) {
	t.Parallel()
	formErrors := operationFormErrors(&sessioncontrol.LiveDetailRuleError{
		SessionID: 7, Rule: "minimum_duration", Facts: []string{"minimum_duration"}, Message: "must fit within Planned Time",
	}, "correct-live-details", 7, url.Values{}, "Check the Session operation details and try again.")
	if len(formErrors) != 1 || !strings.Contains(formErrors[0].Message, "minimum_duration must fit within Planned Time") ||
		!strings.Contains(formErrors[0].Message, "Planning page") {
		t.Fatalf("errors = %#v, want the rule and the Planning advice", formErrors)
	}
	// A corrected value that breaks a rule names the rule, without
	// Planning advice.
	formErrors = operationFormErrors(&sessioncontrol.LiveDetailRuleError{
		SessionID: 7, Rule: "title", Facts: []string{"title"}, Corrected: true,
		Message: "must be 1 to 200 characters without control characters",
	}, "correct-live-details", 7, url.Values{}, "Check the Session operation details and try again.")
	if len(formErrors) != 1 ||
		formErrors[0].Message != "The corrected title must be 1 to 200 characters without control characters." {
		t.Fatalf("errors = %#v, want the title rule of the corrected value", formErrors)
	}
}
