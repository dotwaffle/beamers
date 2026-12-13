package activation_test

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/activation"
	"github.com/dotwaffle/beamers/internal/displays"
	"github.com/dotwaffle/beamers/internal/displayviews"
	"github.com/dotwaffle/beamers/internal/rundown"
)

// TestActivationPreflightFollowsDisplayRouting pins that the Preflight
// warns about a claimed Display with no Assignment for the Event and names
// it, and that a later change of an Assignment makes the confirmation of
// an earlier Preflight stale.
func TestActivationPreflightFollowsDisplayRouting(t *testing.T) {
	storage, administrator, eventID := openActivationTest(t)
	publishMinimalRundown(t, storage, administrator, eventID, "main")
	service := newActivationService(t, storage)
	displayService, err := displays.New(storage, displays.Config{
		Now: time.Now, Random: bytes.NewReader(make([]byte, 128)), EnrollmentTTL: 10 * time.Minute,
	})
	if err != nil {
		t.Fatalf("create Display service: %v", err)
	}
	enrollment, err := displayService.EnrollmentForBrowser(t.Context(), "", "")
	if err != nil {
		t.Fatalf("create Display Enrollment: %v", err)
	}
	display, err := displayService.ClaimEnrollment(t.Context(), administrator, displays.ClaimInput{
		Code: enrollment.Code, Name: "Lobby Display", CommandID: "claim-lobby-display",
	})
	if err != nil {
		t.Fatalf("claim Display: %v", err)
	}

	preflight, err := service.Preflight(t.Context(), administrator, eventID)
	if err != nil {
		t.Fatalf("Preflight with an unassigned Display: %v", err)
	}
	if !slices.ContainsFunc(preflight.Warnings, func(finding activation.Finding) bool {
		return finding.Code == "unassigned_display" && strings.Contains(finding.Message, "Lobby Display")
	}) {
		t.Errorf("Preflight warnings = %+v, want the unassigned Lobby Display", preflight.Warnings)
	}

	queries, err := rundown.NewQueries(storage, nil)
	if err != nil {
		t.Fatalf("create Rundown queries: %v", err)
	}
	crew, err := queries.CrewRundown(t.Context(), administrator, eventID)
	if err != nil || len(crew.Locations) == 0 {
		t.Fatalf("read the Published Locations = %+v, %v", crew.Locations, err)
	}
	assign := func(viewKey, commandID string) {
		t.Helper()
		if _, assignErr := displayService.Assign(t.Context(), administrator, displays.AssignInput{
			DisplayID: display.ID, EventID: eventID, LocationID: crew.Locations[0].ID,
			ViewKey: viewKey, CommandID: commandID,
		}); assignErr != nil {
			t.Fatalf("assign the Display to %s: %v", viewKey, assignErr)
		}
	}
	assign(displayviews.EventOverview, "assign-lobby-display")
	assigned, err := service.Preflight(t.Context(), administrator, eventID)
	if err != nil {
		t.Fatalf("Preflight with an assigned Display: %v", err)
	}
	if slices.ContainsFunc(assigned.Warnings, func(finding activation.Finding) bool {
		return finding.Code == "unassigned_display"
	}) {
		t.Errorf("Preflight warnings = %+v, want no unassigned Display", assigned.Warnings)
	}

	assign(displayviews.LocationSignage, "reassign-lobby-display")
	if _, err = service.Activate(t.Context(), administrator, activation.ActivateInput{
		EventID: eventID, CommandID: "activate-stale-routing", Confirmation: assigned.Confirmation,
	}); !errors.Is(err, activation.ErrStalePreflight) {
		t.Fatalf("activation after a Display reassignment error = %v, want %v", err, activation.ErrStalePreflight)
	}
}
