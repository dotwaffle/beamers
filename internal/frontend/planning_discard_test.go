package frontend

import (
	"bytes"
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

			form := renderedForm(t, PlanningPage{
				Event:          events.Event{ID: 1, EventLocale: "en"},
				CurrentPreview: preview,
				DraftHistory:   history,
			}, "discard-draft-changes")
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
