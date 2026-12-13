package server

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/dotwaffle/beamers/internal/results"
)

// TestProducerRevisesAReadyResultsCorrection proves that the Results page
// lets a Producer save a Ready Results Correction again. The new save
// supersedes the Ready revision, so a publish of that revision is refused,
// and the revised correction is the one that is published.
func TestProducerRevisesAReadyResultsCorrection(t *testing.T) {
	t.Parallel()
	fixture := openBackstageFormFixture(t)
	service := fixture.installation.Results()
	publication, model := fixture.releaseStandaloneResults(t)
	corrected, err := json.Marshal(model)
	if err != nil {
		t.Fatalf("encode the corrected Results: %v", err)
	}
	path := fmt.Sprintf("/backstage/events/%d/results", fixture.eventID)
	competition := strconv.Itoa(fixture.competitionID)
	post := func(action, commandID string, revision int, extra url.Values) int {
		t.Helper()
		values := url.Values{
			"action": {action}, "command_id": {commandID},
			"correction_scope":             {string(results.PublicationScopeStandalone)},
			"correction_scope_session_id":  {competition},
			"expected_correction_revision": {strconv.Itoa(revision)},
		}
		maps.Copy(values, extra)
		status, _ := fixture.postBackstageForm(t, path, values)
		return status
	}
	save := func(commandID string, revision int, note string) {
		t.Helper()
		if status := post("save-results-correction", commandID, revision, url.Values{
			"base_publication_revision": {strconv.Itoa(publication.Revision)},
			"corrected_results_json":    {string(corrected)},
			"crew_reason":               {"Explanation was wrong."},
			"public_note":               {note},
		}); status != http.StatusOK {
			t.Fatalf("save correction %s: status = %d, want %d", commandID, status, http.StatusOK)
		}
	}
	current := func(step string, revision int, status results.CorrectionStatus) {
		t.Helper()
		found, loadErr := service.GetCorrection(
			t.Context(), fixture.administrator, fixture.eventID,
			results.PublicationScopeStandalone, fixture.competitionID,
		)
		if loadErr != nil || found.Revision != revision || found.Status != status {
			t.Fatalf("%s: correction revision %d %s, error %v, want revision %d %s",
				step, found.Revision, found.Status, loadErr, revision, status)
		}
	}

	save("revise-save-1", 0, "First note.")
	if status := post("review-results-correction", "revise-review-1", 1, nil); status != http.StatusOK {
		t.Fatalf("review the first correction: status = %d", status)
	}
	current("first review", 2, results.CorrectionReady)
	page := fixture.getBackstagePage(t, path)
	if !strings.Contains(page, `name="action" value="save-results-correction"`) ||
		!strings.Contains(page, `name="expected_correction_revision" value="2"`) {
		t.Fatalf("Results page offers no save of the Ready correction: %q", page)
	}

	save("revise-save-2", 2, "Revised note.")
	current("revision", 3, results.CorrectionDraft)
	if status := post("publish-results-correction", "revise-stale-publish", 2, nil); status != http.StatusConflict {
		t.Fatalf("publish of the superseded Ready revision: status = %d, want %d", status, http.StatusConflict)
	}
	if status := post("review-results-correction", "revise-review-2", 3, nil); status != http.StatusOK {
		t.Fatalf("review the revised correction: status = %d", status)
	}
	if status := post("publish-results-correction", "revise-publish", 4, nil); status != http.StatusOK {
		t.Fatalf("publish the revised correction: status = %d", status)
	}
	current("publish", 5, results.CorrectionPublished)
	history, err := service.GetCorrectionHistory(
		t.Context(), fixture.administrator, fixture.eventID,
		results.PublicationScopeStandalone, fixture.competitionID,
	)
	if err != nil || len(history.Publications) != 2 {
		t.Fatalf("publication history: %d publications, error %v", len(history.Publications), err)
	}
	for _, found := range history.Publications {
		if found.Revision == 2 && !strings.Contains(found.JSON, "Revised note.") {
			t.Errorf("corrected publication lacks the revised note: %s", found.JSON)
		}
	}
}

// getBackstagePage returns the body of one Backstage page.
func (fixture backstageFormFixture) getBackstagePage(t *testing.T, path string) string {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, fixture.baseURL+path, http.NoBody)
	if err != nil {
		t.Fatalf("build the page request: %v", err)
	}
	response, err := fixture.client.Do(request)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != http.StatusOK {
		t.Fatalf("read %s: status %d, error %v", path, response.StatusCode, err)
	}
	return string(body)
}
