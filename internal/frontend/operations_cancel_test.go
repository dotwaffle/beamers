package frontend

import (
	"bytes"
	"strconv"
	"strings"
	"testing"

	"github.com/dotwaffle/beamers/internal/rundown"
	"github.com/dotwaffle/beamers/internal/sessionrules"
)

// TestCancelSessionFieldsAllowUTF16Units pins the maxlength of the Cancel
// Session text fields. A browser counts UTF-16 code units, so each field
// allows twice the character limit that the server enforces.
func TestCancelSessionFieldsAllowUTF16Units(t *testing.T) {
	var output bytes.Buffer
	if err := cancelSessionForm(OperationsPage{}, rundown.CrewSession{ID: 1}).Render(t.Context(), &output); err != nil {
		t.Fatalf("render cancel session form: %v", err)
	}
	html := output.String()
	for name, limit := range map[string]int{
		"public_cancellation_message": sessionrules.MaxPublicDetailsCharacters,
		"crew_notes":                  sessionrules.MaxCrewNotesCharacters,
	} {
		_, rest, found := strings.Cut(html, `name="`+name+`"`)
		if !found {
			t.Fatalf("cancel session form has no field %q", name)
		}
		field, _, _ := strings.Cut(rest, ">")
		want := `maxlength="` + strconv.Itoa(2*limit) + `"`
		if !strings.Contains(field, want) {
			t.Errorf("field %q = %q, want %s (twice the limit of %d)", name, field, want, limit)
		}
	}
}
