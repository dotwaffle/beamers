package server

import (
	"bytes"
	"errors"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/auth"
	"github.com/dotwaffle/beamers/internal/displays"
	"github.com/dotwaffle/beamers/internal/rundown"
	"github.com/dotwaffle/beamers/internal/store"
	"github.com/dotwaffle/beamers/internal/systemactor"
)

// TestEnrollDisplayCountsNameCharacters proves that a Display name of 200
// four-byte letters reaches storage through the Display enrollment
// operation, and that one character more is refused as a form validation
// error, not as an internal error.
func TestEnrollDisplayCountsNameCharacters(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()
	systemContext := systemactor.NewContext(t.Context(), systemactor.HostMaintenance)
	if err := store.Initialize(systemContext, dataDir); err != nil {
		t.Fatalf("initialize Display storage: %v", err)
	}
	storage, err := store.Open(systemContext, dataDir)
	if err != nil {
		t.Fatalf("open Display storage: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := storage.Close(); closeErr != nil {
			t.Errorf("close Display storage: %v", closeErr)
		}
	})
	now := time.Date(2026, 8, 20, 9, 0, 0, 0, time.UTC)
	bootstrapHash := strings.Repeat("b", 64)
	if err = storage.IssueBootstrap(systemContext, bootstrapHash, now, now.Add(time.Hour)); err != nil {
		t.Fatalf("issue Display bootstrap: %v", err)
	}
	created, err := storage.BootstrapAdministrator(systemContext, store.BootstrapAdministratorParams{
		BootstrapHash: bootstrapHash, Name: "Administrator", NormalizedName: "administrator",
		PasswordHash: "password-hash", SessionHash: strings.Repeat("s", 64),
		Now: now, SessionExpiry: now.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("bootstrap Display Administrator: %v", err)
	}
	administrator := auth.Account{ID: created.ID, Name: created.Name, Administrator: true}
	service, err := displays.New(storage, displays.Config{
		Now: time.Now, Random: bytes.NewReader(make([]byte, 128)), EnrollmentTTL: 10 * time.Minute,
	})
	if err != nil {
		t.Fatalf("create Display service: %v", err)
	}
	enrollment, err := service.EnrollmentForBrowser(t.Context(), "", "")
	if err != nil {
		t.Fatalf("create Display Enrollment: %v", err)
	}
	handlers := operationHandlers{displays: service}
	enroll := func(commandID string, nameLength int) error {
		request := httptest.NewRequestWithContext(t.Context(), "POST", "/operations", nil)
		request.Form = url.Values{
			"code": {enrollment.Code}, "command_id": {commandID},
			"name": {strings.Repeat("\U00020000", nameLength)},
		}
		return handlers.enrollDisplay(request, administrator)
	}

	var validation *rundown.ValidationError
	if err = enroll("refuse-long-display-name", 201); !errors.As(err, &validation) || validation.Field != "name" {
		t.Fatalf("Display name of 201 characters: error = %v, want a name ValidationError", err)
	}
	if _, err = service.ClaimEnrollment(t.Context(), administrator, displays.ClaimInput{
		Code: enrollment.Code, Name: strings.Repeat("\U00020000", 201), CommandID: "refuse-long-display-name-in-service",
	}); !errors.Is(err, displays.ErrInvalidDisplay) {
		t.Fatalf("Display Enrollment claim with a 201-character name: error = %v, want %v", err, displays.ErrInvalidDisplay)
	}
	if err = enroll("enroll-display-at-name-limit", 200); err != nil {
		t.Fatalf("enroll a Display with a 200-character name: %v", err)
	}
}
