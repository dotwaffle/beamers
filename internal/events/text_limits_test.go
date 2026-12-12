package events_test

import (
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/dotwaffle/beamers/internal/events"
)

// TestCreateEventCountsNameCharacters proves that an Event name of 200
// four-byte letters reaches storage together with the Event Slug derived
// from it, and that one character more is refused as a validation error.
// The letter is not dropped by slug derivation, so the slug also has 200
// characters.
func TestCreateEventCountsNameCharacters(t *testing.T) {
	storage, administrator := openNotificationTest(t)
	service, err := events.New(storage, time.Now, nil, nil)
	if err != nil {
		t.Fatalf("create Event service: %v", err)
	}
	input := func(commandID string, nameLength int) events.CreateInput {
		return events.CreateInput{
			Name:             strings.Repeat("\U00020000", nameLength),
			PlannedStartDate: "2099-08-21", PlannedEndDate: "2099-08-23",
			Timezone: "Europe/Berlin", EventLocale: "de-DE", CommandID: commandID,
		}
	}
	_, err = service.Create(t.Context(), administrator, input("refuse-long-event-name", 201))
	var validation *events.ValidationError
	if !errors.As(err, &validation) || validation.Field != "name" {
		t.Fatalf("Event name of 201 characters: error = %v, want a name ValidationError", err)
	}
	created, err := service.Create(t.Context(), administrator, input("create-event-at-name-limit", 200))
	if err != nil {
		t.Fatalf("create Event with a 200-character name: %v", err)
	}
	if utf8.RuneCountInString(created.Name) != 200 || utf8.RuneCountInString(created.PublicSlug) != 200 {
		t.Errorf("created Event name and slug have %d and %d characters, want 200 each",
			utf8.RuneCountInString(created.Name), utf8.RuneCountInString(created.PublicSlug))
	}
}
