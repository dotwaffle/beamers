package server

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"testing"

	"github.com/dotwaffle/beamers/internal/results"
)

// TestResultsFormsRefuseOutOfScopeTargets proves that the Results page
// answers a target outside the Competition, the Event Awards paths, or the
// Ceremonies of the Event as a refusal of the form, not as a server
// failure.
func TestResultsFormsRefuseOutOfScopeTargets(t *testing.T) {
	t.Parallel()
	fixture := openBackstageFormFixture(t)
	path := fmt.Sprintf("/backstage/events/%d/results", fixture.eventID)
	competition := strconv.Itoa(fixture.competitionID)
	const unknownEntry = "999999"
	if _, err := fixture.installation.Results().SaveEventAwards(
		t.Context(), fixture.administrator, results.SaveEventAwardsInput{
			EventID: fixture.eventID, CommandID: "refusal-save-event-awards",
			Awards: []results.EventAward{{
				Award: results.Award{
					Key: "spirit", Name: "Spirit Award", DisplayOrder: 1,
					Recipients: []results.AwardRecipient{{DisplayName: "Everyone"}},
				},
				ReleasePath: results.AwardReleasePath{Kind: results.StandaloneRelease},
			}},
		},
	); err != nil {
		t.Fatalf("save Event Awards: %v", err)
	}
	for name, values := range map[string]url.Values{
		"Standing for an Entry outside the Competition": {
			"action": {"save-results-draft"}, "command_id": {"refusal-standing"},
			"competition_session_id": {competition}, "expected_revision": {"0"},
			"disposition": {"Publish"}, "score_type": {"None"}, "score_precision": {"0"},
			"standing_entry_id": {unknownEntry}, "standing": {"Unplaced"},
			"placement": {""}, "display_order": {"1"}, "score": {""},
		},
		"Award for an Entry outside the Competition": {
			"action": {"save-competition-awards"}, "command_id": {"refusal-award"},
			"competition_session_id": {competition}, "expected_revision": {"0"},
			"award_key": {"best"}, "award_name": {"Best"}, "award_recipient_names": {""},
			"award_promoted": {"false"}, "award_display_order": {"1"},
			"award_recipient_entry_ids_0": {unknownEntry},
		},
		"Ready mark for an Event Awards path that has no Awards": {
			"action": {"mark-event-awards-ready"}, "command_id": {"refusal-event-award-path"},
			"expected_revision": {"1"}, "expected_path_revision": {"1"},
			"event_award_path_kind":                   {string(results.PrizegivingRelease)},
			"event_award_path_prizegiving_session_id": {strconv.Itoa(fixture.presentationID)},
		},
		"Prizegiving for a Session that is not a Ceremony": {
			"action": {"designate-prizegiving"}, "command_id": {"refusal-designate"},
			"ceremony_session_id": {strconv.Itoa(fixture.presentationID)},
		},
	} {
		status, _ := fixture.postBackstageForm(t, path, values)
		if status != http.StatusUnprocessableEntity {
			t.Errorf("%s: status = %d, want %d", name, status, http.StatusUnprocessableEntity)
		}
	}
}
