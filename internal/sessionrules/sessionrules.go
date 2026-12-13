// Package sessionrules holds the one rule set that decides whether a
// Session is valid. The Draft edit, Revert, Discard, Live Detail
// Correction, Publish and Activation all ask it.
//
// The package reads only the facts that it receives. Its callers resolve
// references and infer Locations before they count them.
package sessionrules

import (
	"time"
	"unicode"
	"unicode/utf8"
)

// Rule names identify one Session rule. They are stable, because command
// receipts record them.
const (
	RuleTitle              = "title"
	RuleType               = "type"
	RuleAudienceVisibility = "audience_visibility"
	RulePlannedTime        = "planned_time"
	RuleTimingPolicy       = "timing_policy"
	RuleMinimumDuration    = "minimum_duration"
	RuleBoundary           = "boundary"
	RuleCompetitionFacts   = "competition_facts"
	RuleUploadDeadline     = "upload_deadline"
	RuleSubmissionDeadline = "submission_deadline"
	RuleEntryDefault       = "entry_default_disposition"
	RuleSpeaker            = "speaker"
	RulePublicDetails      = "public_details"
	RuleCrewNotes          = "crew_notes"
	RuleLanes              = "lanes"
	RuleLocations          = "locations"
)

// Draft fact keys that the rules name in a Violation.
const (
	FactTitle              = "title"
	FactSpeaker            = "speaker"
	FactType               = "type"
	FactAudienceVisibility = "audience_visibility"
	FactPublicDetails      = "public_details"
	FactCrewNotes          = "crew_notes"
	FactPlannedStart       = "planned_start"
	FactPlannedEnd         = "planned_end"
	FactTimingPolicy       = "timing_policy"
	FactMinimumDuration    = "minimum_duration"
	FactStartBoundary      = "start_boundary"
	FactEndBoundary        = "end_boundary"
	FactUploadDeadline     = "upload_deadline"
	FactSubmissionDeadline = "submission_deadline"
	FactEntryDefault       = "entry_default_disposition"
	FactLanes              = "lanes"
	FactLocations          = "locations"
)

// Text limits in characters.
const (
	MaxTitleCharacters         = 200
	MaxSpeakerCharacters       = 200
	MaxPublicDetailsCharacters = 10000
	MaxCrewNotesCharacters     = 10000
)

// Session types that the rules treat in a special way.
const (
	TypePresentation = "Presentation"
	TypeCompetition  = "Competition"
)

// Session holds every fact that the rules read.
type Session struct {
	Title              string
	Speaker            string
	Type               string
	AudienceVisibility string
	PublicDetails      string
	CrewNotes          string
	PlannedStart       time.Time
	PlannedEnd         time.Time
	TimingPolicy       string
	MinimumDuration    time.Duration
	StartBoundary      string
	EndBoundary        string
	UploadDeadline     time.Time
	SubmissionDeadline time.Time
	EntryDefault       string
	// LaneCount and LocationCount count the distinct memberships after
	// reference resolution and Location inference.
	LaneCount     int
	LocationCount int
}

// Violation is one broken rule.
type Violation struct {
	// Rule is the stable name of the rule.
	Rule string `json:"rule"`
	// Facts are the Draft fact keys that the rule reads. A change of one
	// of them can make the rule hold. The first is the fact that an
	// operator usually changes.
	Facts []string `json:"facts"`
	// Message tells the operator what the first fact must be.
	Message string `json:"message"`
}

// ValidateScalars returns every scalar rule that the Session breaks, in a
// fixed order.
func ValidateScalars(session Session) []Violation {
	var violations []Violation
	add := func(rule, message string, facts ...string) {
		violations = append(violations, Violation{Rule: rule, Facts: facts, Message: message})
	}
	if !ValidTitle(session.Title) {
		add(RuleTitle, "must be 1 to 200 characters without control characters", FactTitle)
	}
	if !ValidType(session.Type) {
		add(RuleType, "must be a supported version-one Session type", FactType)
	}
	if !ValidAudienceVisibility(session.AudienceVisibility) {
		add(RuleAudienceVisibility, "must be Public or CrewOnly", FactAudienceVisibility)
	}
	plannedTime := ValidPlannedTime(session.PlannedStart, session.PlannedEnd)
	if !plannedTime {
		add(RulePlannedTime, "must be after planned_start", FactPlannedEnd, FactPlannedStart)
	}
	if !ValidTimingPolicy(session.TimingPolicy) {
		add(RuleTimingPolicy, "must be FixedEnd, FixedDuration, or ManualEnd", FactTimingPolicy)
	}
	// A minimum duration is compared with Planned Time only when Planned
	// Time is valid, so one bad start reports one rule.
	if session.MinimumDuration < 0 ||
		(plannedTime && session.MinimumDuration > session.PlannedEnd.Sub(session.PlannedStart)) {
		add(RuleMinimumDuration, "must fit within Planned Time", FactMinimumDuration, FactPlannedStart, FactPlannedEnd)
	}
	if !ValidBoundary(session.StartBoundary) || !ValidBoundary(session.EndBoundary) {
		add(RuleBoundary, "must be Hard or Soft", FactStartBoundary, FactEndBoundary)
	}
	competitionFacts := !session.SubmissionDeadline.IsZero() || session.EntryDefault != ""
	switch session.Type {
	case TypePresentation:
		if competitionFacts {
			add(RuleCompetitionFacts, "is only valid for a Competition", FactSubmissionDeadline, FactEntryDefault, FactType)
		}
	case TypeCompetition:
		if !session.UploadDeadline.IsZero() {
			add(RuleUploadDeadline, "is only valid for a Presentation", FactUploadDeadline, FactType)
		}
		if session.SubmissionDeadline.IsZero() {
			add(RuleSubmissionDeadline, "is required for a Competition", FactSubmissionDeadline, FactType)
		}
		if session.EntryDefault != "" && !ValidEntryDefault(session.EntryDefault) {
			add(RuleEntryDefault, "must be Pending or Included", FactEntryDefault)
		}
	default:
		if !session.UploadDeadline.IsZero() {
			add(RuleUploadDeadline, "is only valid for a Presentation", FactUploadDeadline, FactType)
		}
		if competitionFacts {
			add(RuleCompetitionFacts, "is only valid for a Competition", FactSubmissionDeadline, FactEntryDefault, FactType)
		}
	}
	if !ValidSpeaker(session.Speaker) {
		add(RuleSpeaker, "must not exceed 200 characters", FactSpeaker)
	}
	if !ValidPublicDetails(session.PublicDetails) {
		add(RulePublicDetails, "must not exceed 10000 characters", FactPublicDetails)
	}
	if !ValidCrewNotes(session.CrewNotes) {
		add(RuleCrewNotes, "must not exceed 10000 characters", FactCrewNotes)
	}
	return violations
}

// Validate returns every rule that the Session breaks, in a fixed order:
// the scalar rules, then the membership rules.
func Validate(session Session) []Violation {
	violations := ValidateScalars(session)
	if session.LaneCount < 1 {
		violations = append(violations, Violation{
			Rule: RuleLanes, Facts: []string{FactLanes}, Message: "must include at least one Lane",
		})
	}
	if session.LocationCount < 1 {
		violations = append(violations, Violation{
			Rule: RuleLocations, Facts: []string{FactLocations}, Message: "must include at least one Location",
		})
	}
	return violations
}

// Membership reports whether the rule counts memberships.
func Membership(rule string) bool {
	return rule == RuleLanes || rule == RuleLocations
}

// ValidTitle reports whether a title has 1 to 200 characters, is valid
// UTF-8 and has no control characters.
func ValidTitle(value string) bool {
	if value == "" || utf8.RuneCountInString(value) > MaxTitleCharacters || !utf8.ValidString(value) {
		return false
	}
	for _, character := range value {
		if unicode.IsControl(character) {
			return false
		}
	}
	return true
}

// ValidSpeaker reports whether a speaker has at most 200 characters.
func ValidSpeaker(value string) bool {
	return utf8.RuneCountInString(value) <= MaxSpeakerCharacters
}

// ValidPublicDetails reports whether public details have at most 10,000
// characters.
func ValidPublicDetails(value string) bool {
	return utf8.RuneCountInString(value) <= MaxPublicDetailsCharacters
}

// ValidCrewNotes reports whether Crew notes have at most 10,000
// characters.
func ValidCrewNotes(value string) bool {
	return utf8.RuneCountInString(value) <= MaxCrewNotesCharacters
}

// ValidType reports whether the value is a version-one Session type.
func ValidType(value string) bool {
	switch value {
	case TypePresentation, TypeCompetition, "Break", "Activity", "Ceremony", "Performance", "Hold":
		return true
	default:
		return false
	}
}

// ValidAudienceVisibility reports whether the value is Public or
// CrewOnly.
func ValidAudienceVisibility(value string) bool {
	return value == "Public" || value == "CrewOnly"
}

// ValidPlannedTime reports whether Planned Time has a start and ends
// after it.
func ValidPlannedTime(start, end time.Time) bool {
	return !start.IsZero() && end.After(start)
}

// ValidTimingPolicy reports whether the value is a supported timing
// policy.
func ValidTimingPolicy(value string) bool {
	return value == "FixedEnd" || value == "FixedDuration" || value == "ManualEnd"
}

// ValidBoundary reports whether the value is Hard or Soft.
func ValidBoundary(value string) bool {
	return value == "Hard" || value == "Soft"
}

// ValidEntryDefault reports whether the value is an Entry default that a
// Competition can have.
func ValidEntryDefault(value string) bool {
	return value == "Pending" || value == "Included"
}
