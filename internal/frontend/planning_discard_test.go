package frontend

import (
	"bytes"
	"html"
	"regexp"
	"strings"
	"testing"

	"github.com/dotwaffle/beamers/internal/events"
	"github.com/dotwaffle/beamers/internal/rundown"
)

// renderedForm returns the rendered form that posts the action.
func renderedForm(t *testing.T, page PlanningPage, action string) string {
	t.Helper()
	var output bytes.Buffer
	if err := Planning(page).Render(t.Context(), &output); err != nil {
		t.Fatalf("render the Planning page: %v", err)
	}
	for _, form := range regexp.MustCompile(`(?s)<form\b.*?</form>`).FindAllString(output.String(), -1) {
		if strings.Contains(form, `name="action" value="`+action+`"`) {
			return form
		}
	}
	return ""
}

// TestDiscardListsEveryEffectiveChange pins that the Discard form offers
// every reversible Effective change of the Draft history, also when the
// Publish preview stops before it or selects nothing.
func TestDiscardListsEveryEffectiveChange(t *testing.T) {
	t.Parallel()

	scheduled := rundown.DraftChange{
		ID: 10, Kind: "UpdateSession", TargetType: "Session", TargetID: 2, FactKey: "title", Status: "Effective",
		PreviousValueJSON: `"Scheduled Talk"`, CurrentValueJSON: `"Scheduled Talk Draft"`,
	}
	live := rundown.DraftChange{
		ID: 11, Kind: "UpdateSession", TargetType: "Session", TargetID: 1, FactKey: "title", Status: "Effective",
		PreviousValueJSON: `"Live Talk"`, CurrentValueJSON: `"Live Talk Draft"`,
	}
	history := rundown.DraftHistory{DraftRevision: 7, Changes: []rundown.DraftHistoryEntry{
		{Change: live, Reversible: true, Revertible: true},
		{Change: scheduled, Reversible: true, Revertible: true},
	}}
	for name, preview := range map[string]rundown.PublishPreview{
		// The preview lists the changes before the Live target and stops.
		"preview stops at a Live target": {
			DraftRevision: 7, ChangeIDs: []int{10, 11}, Changes: []rundown.DraftChange{scheduled},
			ValidationFailures: []string{"ordinary Publish cannot alter a currently Live Session"},
		},
		"preview selects nothing": {
			DraftRevision:      7,
			ValidationFailures: []string{"draft fact conflicts with a live detail correction and requires review"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			page := PlanningPage{
				Event:          events.Event{ID: 1, EventLocale: "en"},
				CurrentPreview: preview,
				DraftHistory:   history,
			}
			var output bytes.Buffer
			if err := Planning(page).Render(t.Context(), &output); err != nil {
				t.Fatalf("render the Planning page: %v", err)
			}
			if strings.Contains(output.String(), "No effective Draft changes.") {
				t.Error("Planning page says there are no effective Draft changes above a Discard list")
			}
			form := renderedForm(t, page, "discard-draft-changes")
			if form == "" {
				t.Fatal("Planning page has no Draft discard form")
			}
			for _, want := range []string{
				`name="change_id" value="10"`, `name="change_id" value="11"`,
				`name="expected_draft_revision" value="7"`,
			} {
				if !strings.Contains(form, want) {
					t.Errorf("Draft discard form lacks %s", want)
				}
			}
		})
	}
}

// TestPlanningControlsPostToThePlanningPath pins that the Delete, Discard
// and Revert forms name the canonical Planning path as their action, so a
// page opened with a query string does not post that query.
func TestPlanningControlsPostToThePlanningPath(t *testing.T) {
	t.Parallel()

	change := rundown.DraftChange{
		ID: 10, Kind: "UpdateSession", TargetType: "Session", TargetID: 2, FactKey: "title", Status: "Effective",
		PreviousValueJSON: `"Workshop"`, CurrentValueJSON: `"Draft Workshop"`,
	}
	page := PlanningPage{
		Event:        events.Event{ID: 3, EventLocale: "en"},
		Draft:        rundown.DraftRundown{Sessions: []rundown.CrewSession{{ID: 2, Title: "Draft Workshop"}}},
		DraftHistory: rundown.DraftHistory{Changes: []rundown.DraftHistoryEntry{{Change: change, Reversible: true, Revertible: true}}},
	}
	for _, action := range []string{"delete-draft-session", "discard-draft-changes", "revert-draft-change"} {
		form := renderedForm(t, page, action)
		opening, _, _ := strings.Cut(form, ">")
		if !strings.Contains(opening, `action="/backstage/events/3/planning"`) {
			t.Errorf("%s form opens with %q, want the Planning path as its action", action, opening)
		}
	}
}

// TestDraftChangeLabelsNameTheirTarget pins that the Discard and Revert
// labels of two Sessions with the same title name different targets.
func TestDraftChangeLabelsNameTheirTarget(t *testing.T) {
	t.Parallel()

	change := func(id, sessionID int) rundown.DraftChange {
		return rundown.DraftChange{
			ID: id, Kind: "UpdateSession", TargetType: "Session", TargetID: sessionID, FactKey: "speaker",
			Status: "Effective", PreviousValueJSON: `"Ada"`, CurrentValueJSON: `"Grace"`,
		}
	}
	page := PlanningPage{
		Event: events.Event{ID: 1, EventLocale: "en"},
		Draft: rundown.DraftRundown{Sessions: []rundown.CrewSession{
			{ID: 4, Title: "Workshop"}, {ID: 5, Title: "Workshop"},
		}},
		DraftHistory: rundown.DraftHistory{Changes: []rundown.DraftHistoryEntry{
			{Change: change(21, 5), Reversible: true, Revertible: true},
			{Change: change(20, 4), Reversible: true, Revertible: true},
		}},
	}
	var output bytes.Buffer
	if err := Planning(page).Render(t.Context(), &output); err != nil {
		t.Fatalf("render the Planning page: %v", err)
	}
	discard := renderedForm(t, page, "discard-draft-changes")
	discardLabels := map[string]string{}
	for _, match := range regexp.MustCompile(`name="change_id" value="(\d+)"[^>]*>\s*([^<]*)`).FindAllStringSubmatch(discard, -1) {
		discardLabels[match[1]] = html.UnescapeString(strings.TrimSpace(match[2]))
	}
	revertLabels := map[string]string{}
	for _, match := range regexp.MustCompile(`(?s)<li data-draft-change="(\d+)"[^>]*>.*?</span>\s*([^<]*)`).FindAllStringSubmatch(output.String(), -1) {
		revertLabels[match[1]] = html.UnescapeString(strings.TrimSpace(match[2]))
	}
	for kind, labels := range map[string]map[string]string{"Discard": discardLabels, "Revert": revertLabels} {
		if labels["20"] == labels["21"] {
			t.Errorf("%s labels of changes 20 and 21 are both %q", kind, labels["20"])
		}
		if !strings.Contains(labels["20"], "Session #4") || !strings.Contains(labels["21"], "Session #5") {
			t.Errorf("%s labels = %q, want each to name its Session number", kind, labels)
		}
	}
}
