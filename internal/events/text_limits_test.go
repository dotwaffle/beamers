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

// TestCreateEventLimitsLanguageTags proves that the Event locale and the
// content language accept a tag of 100 characters, and that a tag of one
// character more is refused as a validation error of its field, not as an
// internal error.
func TestCreateEventLimitsLanguageTags(t *testing.T) {
	storage, administrator := openNotificationTest(t)
	service, err := events.New(storage, time.Now, nil, nil)
	if err != nil {
		t.Fatalf("create Event service: %v", err)
	}
	// A private use tag keeps its form, so its length is the stored length.
	atLimit := "en-x-" + strings.Repeat("a-", 47) + "a"
	overLimit := atLimit + "b"
	if len(atLimit) != events.MaxLanguageTagLength {
		t.Fatalf("test tag has %d characters, want %d", len(atLimit), events.MaxLanguageTagLength)
	}
	input := func(commandID, locale, contentLanguage string) events.CreateInput {
		return events.CreateInput{
			Name: "Language " + commandID, PlannedStartDate: "2099-08-21", PlannedEndDate: "2099-08-23",
			Timezone: "Europe/Berlin", EventLocale: locale, ContentLanguage: contentLanguage,
			CommandID: commandID,
		}
	}
	for _, refusal := range []struct {
		field string
		input events.CreateInput
	}{
		{field: "event_locale", input: input("refuse-long-locale", overLimit, "de")},
		{field: "content_language", input: input("refuse-long-content-language", "de-DE", overLimit)},
	} {
		_, err = service.Create(t.Context(), administrator, refusal.input)
		var validation *events.ValidationError
		if !errors.As(err, &validation) || validation.Field != refusal.field {
			t.Errorf("%s of %d characters: error = %v, want a %s ValidationError",
				refusal.field, len(overLimit), err, refusal.field)
		}
	}
	created, err := service.Create(t.Context(), administrator, input("create-event-at-tag-limits", atLimit, atLimit))
	if err != nil {
		t.Fatalf("create Event with language tags of 100 characters: %v", err)
	}
	if created.EventLocale != atLimit || created.ContentLanguage != atLimit {
		t.Errorf("created Event locale %q and content language %q, want %q for both",
			created.EventLocale, created.ContentLanguage, atLimit)
	}
}
