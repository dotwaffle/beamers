package server

import (
	"errors"
	"slices"
	"testing"

	"github.com/dotwaffle/beamers/internal/rundown"
)

func TestCSVFormMappingsKeepEveryColumnName(t *testing.T) {
	t.Parallel()
	valid := []struct {
		name  string
		value string
		want  []rundown.CSVFieldMapping
	}{
		{
			name:  "last equals sign splits",
			value: "id=vendor=external_key\r\ntitle=title\r\n",
			want: []rundown.CSVFieldMapping{
				{SourceColumn: "id=vendor", TargetField: "external_key"},
				{SourceColumn: "title", TargetField: "title"},
			},
		},
		{
			name:  "quoted source keeps a line break",
			value: "\"session\r\ntitle\" = title\r\nkind=record_type",
			want: []rundown.CSVFieldMapping{
				{SourceColumn: "session\ntitle", TargetField: "title"},
				{SourceColumn: "kind", TargetField: "record_type"},
			},
		},
		{
			name:  "doubled quote is one quote",
			value: `"say ""hi""=x"=title`,
			want:  []rundown.CSVFieldMapping{{SourceColumn: `say "hi"=x`, TargetField: "title"}},
		},
	}
	for _, test := range valid {
		got, err := csvFormMappings(test.value)
		if err != nil || !slices.Equal(got, test.want) {
			t.Errorf("%s: csvFormMappings(%q) = %#v, %v; want %#v", test.name, test.value, got, err, test.want)
		}
	}
	for _, value := range []string{
		"not-a-mapping",
		`"unterminated=title`,
		`"quoted" title`,
		`"quoted"=`,
		"   \r\n",
	} {
		var validation *rundown.ValidationError
		if _, err := csvFormMappings(value); !errors.As(err, &validation) || validation.Field != "csv_mappings" {
			t.Errorf("csvFormMappings(%q) error = %v, want a form validation error", value, err)
		}
	}
}

func TestICalendarFormChoicesKeepTheExactUID(t *testing.T) {
	t.Parallel()
	got, err := icalendarFormChoices(" a,b ,DTSTART , Earlier\r\n\r\nc,DTEND,Later")
	want := []rundown.ICalendarOccurrenceChoice{
		{UID: " a,b ", Property: "DTSTART", Occurrence: "Earlier"},
		{UID: "c", Property: "DTEND", Occurrence: "Later"},
	}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("icalendarFormChoices = %#v, %v; want %#v", got, err, want)
	}
}
