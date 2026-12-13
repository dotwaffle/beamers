package sessionrules

import (
	"slices"
	"strings"
	"testing"
	"time"
)

var start = time.Date(2026, 8, 21, 10, 0, 0, 0, time.UTC)

// valid returns a Break Session that breaks no rule.
func valid() Session {
	return Session{
		Title: "Talk", Type: "Break", AudienceVisibility: "Public",
		PlannedStart: start, PlannedEnd: start.Add(time.Hour),
		TimingPolicy: "FixedEnd", MinimumDuration: 30 * time.Minute,
		StartBoundary: "Soft", EndBoundary: "Hard",
		LaneCount: 1, LocationCount: 1,
	}
}

func rules(violations []Violation) []string {
	names := make([]string, 0, len(violations))
	for _, violation := range violations {
		names = append(names, violation.Rule)
	}
	return names
}

// TestValidateDecidesEachRule pins both outcomes of each rule: the valid
// Session breaks no rule, and each change breaks only the named rule.
func TestValidateDecidesEachRule(t *testing.T) {
	if got := Validate(valid()); len(got) != 0 {
		t.Fatalf("Validate(valid Session) = %+v, want no violation", got)
	}
	tests := []struct {
		name   string
		change func(*Session)
		rule   string
		facts  []string
	}{
		{"empty title", func(s *Session) { s.Title = "" }, RuleTitle, []string{FactTitle}},
		{"long title", func(s *Session) { s.Title = strings.Repeat("x", 201) }, RuleTitle, []string{FactTitle}},
		{"title with a control character", func(s *Session) { s.Title = "Opening\nTalk" }, RuleTitle, []string{FactTitle}},
		{"title with invalid UTF-8", func(s *Session) { s.Title = "Talk\xff" }, RuleTitle, []string{FactTitle}},
		{"unknown type", func(s *Session) { s.Type = "Lecture" }, RuleType, []string{FactType}},
		{"unknown audience", func(s *Session) { s.AudienceVisibility = "Everyone" }, RuleAudienceVisibility, []string{FactAudienceVisibility}},
		{"start after end", func(s *Session) { s.PlannedStart = start.Add(2 * time.Hour) }, RulePlannedTime, []string{FactPlannedEnd, FactPlannedStart}},
		{"start equal to end", func(s *Session) { s.PlannedEnd = start }, RulePlannedTime, []string{FactPlannedEnd, FactPlannedStart}},
		{"no start", func(s *Session) { s.PlannedStart = time.Time{} }, RulePlannedTime, []string{FactPlannedEnd, FactPlannedStart}},
		{"unknown timing policy", func(s *Session) { s.TimingPolicy = "Elastic" }, RuleTimingPolicy, []string{FactTimingPolicy}},
		{"negative minimum", func(s *Session) { s.MinimumDuration = -time.Second }, RuleMinimumDuration, []string{FactMinimumDuration, FactPlannedStart, FactPlannedEnd}},
		{"minimum longer than Planned Time", func(s *Session) { s.MinimumDuration = time.Hour + time.Second }, RuleMinimumDuration, []string{FactMinimumDuration, FactPlannedStart, FactPlannedEnd}},
		{"unknown start boundary", func(s *Session) { s.StartBoundary = "Firm" }, RuleBoundary, []string{FactStartBoundary, FactEndBoundary}},
		{"unknown end boundary", func(s *Session) { s.EndBoundary = "Firm" }, RuleBoundary, []string{FactStartBoundary, FactEndBoundary}},
		{"Presentation with a submission deadline", func(s *Session) {
			s.Type, s.SubmissionDeadline = TypePresentation, start
		}, RuleCompetitionFacts, []string{FactSubmissionDeadline, FactEntryDefault, FactType}},
		{"Presentation with an Entry default", func(s *Session) {
			s.Type, s.EntryDefault = TypePresentation, "Pending"
		}, RuleCompetitionFacts, []string{FactSubmissionDeadline, FactEntryDefault, FactType}},
		{"Break with a submission deadline", func(s *Session) { s.SubmissionDeadline = start }, RuleCompetitionFacts, []string{FactSubmissionDeadline, FactEntryDefault, FactType}},
		{"Break with an upload deadline", func(s *Session) { s.UploadDeadline = start }, RuleUploadDeadline, []string{FactUploadDeadline, FactType}},
		{"Competition with an upload deadline", func(s *Session) {
			s.Type, s.SubmissionDeadline, s.UploadDeadline = TypeCompetition, start, start
		}, RuleUploadDeadline, []string{FactUploadDeadline, FactType}},
		{"Competition without a submission deadline", func(s *Session) { s.Type = TypeCompetition }, RuleSubmissionDeadline, []string{FactSubmissionDeadline, FactType}},
		{"Competition with a Rejected Entry default", func(s *Session) {
			s.Type, s.SubmissionDeadline, s.EntryDefault = TypeCompetition, start, "Rejected"
		}, RuleEntryDefault, []string{FactEntryDefault}},
		{"long speaker", func(s *Session) { s.Speaker = strings.Repeat("é", 201) }, RuleSpeaker, []string{FactSpeaker}},
		{"long public details", func(s *Session) { s.PublicDetails = strings.Repeat("é", 10001) }, RulePublicDetails, []string{FactPublicDetails}},
		{"long Crew notes", func(s *Session) { s.CrewNotes = strings.Repeat("é", 10001) }, RuleCrewNotes, []string{FactCrewNotes}},
		{"no Lane", func(s *Session) { s.LaneCount = 0 }, RuleLanes, []string{FactLanes}},
		{"no Location", func(s *Session) { s.LocationCount = 0 }, RuleLocations, []string{FactLocations}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			session := valid()
			test.change(&session)
			got := Validate(session)
			if len(got) != 1 || got[0].Rule != test.rule || !slices.Equal(got[0].Facts, test.facts) || got[0].Message == "" {
				t.Fatalf("Validate = %+v, want only rule %q with facts %v", got, test.rule, test.facts)
			}
			if Membership(test.rule) {
				if scalar := ValidateScalars(session); len(scalar) != 0 {
					t.Errorf("ValidateScalars = %+v, want no scalar violation", scalar)
				}
			} else if scalar := ValidateScalars(session); len(scalar) != 1 || scalar[0].Rule != test.rule {
				t.Errorf("ValidateScalars = %+v, want rule %q", scalar, test.rule)
			}
		})
	}
}

// TestValidateAcceptsEachValidConfiguration pins the valid edge of the
// rules that a Session type and its limits allow.
func TestValidateAcceptsEachValidConfiguration(t *testing.T) {
	tests := map[string]func(*Session){
		"Presentation with an upload deadline": func(s *Session) { s.Type, s.UploadDeadline = TypePresentation, start },
		"Competition with a deadline":          func(s *Session) { s.Type, s.SubmissionDeadline = TypeCompetition, start },
		"Competition with an Included default": func(s *Session) {
			s.Type, s.SubmissionDeadline, s.EntryDefault = TypeCompetition, start, "Included"
		},
		"minimum equal to Planned Time": func(s *Session) { s.MinimumDuration = time.Hour },
		"200 character title":           func(s *Session) { s.Title = strings.Repeat("é", 200) },
		"200 character speaker":         func(s *Session) { s.Speaker = strings.Repeat("é", 200) },
		"10000 character details": func(s *Session) {
			s.PublicDetails, s.CrewNotes = strings.Repeat("é", 10000), strings.Repeat("é", 10000)
		},
		"CrewOnly ManualEnd": func(s *Session) { s.AudienceVisibility, s.TimingPolicy = "CrewOnly", "ManualEnd" },
	}
	for name, change := range tests {
		t.Run(name, func(t *testing.T) {
			session := valid()
			change(&session)
			if got := Validate(session); len(got) != 0 {
				t.Fatalf("Validate = %+v, want no violation", got)
			}
		})
	}
}

// TestValidateReturnsEveryViolationInOrder pins the fixed order of a
// Session that breaks many rules. The first violation is the answer that
// a single-field caller gives.
func TestValidateReturnsEveryViolationInOrder(t *testing.T) {
	session := Session{
		Title: "", Type: "Break", AudienceVisibility: "Nobody",
		PlannedStart: start, PlannedEnd: start.Add(-time.Hour),
		TimingPolicy: "Elastic", MinimumDuration: -time.Second,
		StartBoundary: "Firm", EndBoundary: "Soft",
		UploadDeadline: start, SubmissionDeadline: start,
		Speaker: strings.Repeat("x", 201), PublicDetails: strings.Repeat("x", 10001),
		CrewNotes: strings.Repeat("x", 10001),
	}
	want := []string{
		RuleTitle, RuleAudienceVisibility, RulePlannedTime, RuleTimingPolicy, RuleMinimumDuration,
		RuleBoundary, RuleUploadDeadline, RuleCompetitionFacts, RuleSpeaker, RulePublicDetails,
		RuleCrewNotes, RuleLanes, RuleLocations,
	}
	if got := rules(Validate(session)); !slices.Equal(got, want) {
		t.Fatalf("Validate rules = %v, want %v", got, want)
	}
	if got := rules(ValidateScalars(session)); !slices.Equal(got, want[:len(want)-2]) {
		t.Fatalf("ValidateScalars rules = %v, want %v", got, want[:len(want)-2])
	}
}

// TestPlannedTimeHidesTheMinimumComparison pins that an invalid Planned
// Time reports one rule, not also the minimum duration that it makes
// negative.
func TestPlannedTimeHidesTheMinimumComparison(t *testing.T) {
	session := valid()
	session.PlannedStart = start.Add(2 * time.Hour)
	if got := rules(Validate(session)); !slices.Equal(got, []string{RulePlannedTime}) {
		t.Fatalf("Validate rules = %v, want only %s", got, RulePlannedTime)
	}
}
