package server

import (
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/auth"
	"github.com/dotwaffle/beamers/internal/overrides"
	"github.com/dotwaffle/beamers/internal/store"
	"github.com/dotwaffle/beamers/internal/store/storetest"
)

// TestControlPageShowsARecoveryNotice accepts a degraded Emergency Alert
// whose command ID a durable command already used. Recovery records the
// conflict, so the alert never persists. The control page then names the
// alert in its recovery notice.
func TestControlPageShowsARecoveryNotice(t *testing.T) {
	t.Parallel()
	fixture := newLaneLocationFixture(t)
	service := fixture.installation.Overrides()
	usedCommandID := "recovery-notice-used"
	if _, err := service.ActivateUrgentNotice(t.Context(), fixture.producer, overrides.PriorityInput{
		EventID: fixture.eventID, Target: overrides.Target{Type: store.DisplayOverrideTargetEvent},
		Text: "Banner", Presentation: string(store.DisplayOverrideOverlay), DurationSeconds: 60,
		CommandID: usedCommandID,
	}); err != nil {
		t.Fatalf("activate the Urgent Notice: %v", err)
	}
	if _, err := service.ProjectDisplaySnapshot("recovery-notice-display", store.DisplaySnapshotState{
		Display:       store.Display{ID: fixture.displayIDs["Annex"], Name: "Annex Display"},
		ActiveEventID: fixture.eventID, LocationID: 1, ViewKey: "location-signage",
	}, nil, time.Now()); err != nil {
		t.Fatalf("cache the Display: %v", err)
	}
	if err := storetest.FailCommandEvidence(t.Context(), fixture.database); err != nil {
		t.Fatalf("install the evidence fault: %v", err)
	}
	if err := service.PrepareEmergencyStorage(t.Context()); err == nil || !service.Degraded() {
		t.Fatalf("prepare Emergency storage = %v, degraded %t; want degraded", err, service.Degraded())
	}
	input := overrides.PriorityInput{
		EventID: fixture.eventID, Target: overrides.Target{Type: store.DisplayOverrideTargetEvent},
		Text: "Leave the Annex", Confirmed: true, ConfirmationMethod: "Keyboard", CommandID: usedCommandID,
	}
	preview, err := service.PreviewEmergencyAlert(t.Context(), fixture.producer, input)
	if err != nil {
		t.Fatalf("preview the degraded Emergency Alert: %v", err)
	}
	input.PreviewFingerprint = preview.ConfirmationFingerprint
	lost, err := service.ActivateEmergencyAlert(t.Context(), fixture.producer, input)
	if err != nil {
		t.Fatalf("activate the degraded Emergency Alert: %v", err)
	}
	if err = storetest.AllowCommandEvidence(t.Context(), fixture.database); err != nil {
		t.Fatalf("remove the evidence fault: %v", err)
	}
	if recovered, recoverErr := fixture.installation.Recover(t.Context()); recoverErr != nil || !recovered {
		t.Fatalf("recover = %t, %v", recovered, recoverErr)
	}

	const password = "recovery producer correct horse battery staple"
	account, err := fixture.installation.Authentication().Accounts().CreateAccountWithDisplayName(
		t.Context(), fixture.producer, "recovery-producer", "Recovery Producer", password,
		"recovery-notice-create-producer",
	)
	if err != nil {
		t.Fatalf("create Producer: %v", err)
	}
	if _, err = fixture.installation.Events().GrantEventAccess(
		t.Context(), fixture.producer, fixture.eventID, account.ID, "Producer", "recovery-notice-grant-producer",
	); err != nil {
		t.Fatalf("grant Producer: %v", err)
	}
	session, err := fixture.installation.Authentication().Sessions().SignIn(
		t.Context(), account.Handle, password, auth.CrewSession,
	)
	if err != nil {
		t.Fatalf("sign in Producer: %v", err)
	}
	beamers := httptestServer(t, fixture.application)
	client := submissionBrowserClient(t, beamers.URL, session.Token)
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet,
		beamers.URL+controlPath(fixture.eventID), http.NoBody)
	if err != nil {
		t.Fatalf("create control page request: %v", err)
	}
	status, text := readResponse(t, client, request)
	want := "Storage did not record Emergency Alert " + strconv.Itoa(lost.ID) + " (Leave the Annex)"
	if status != http.StatusOK || !strings.Contains(text, want) {
		t.Fatalf("control page = %d, want %d and %q in:\n%s", status, http.StatusOK, want, text)
	}
}
