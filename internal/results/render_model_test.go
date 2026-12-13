package results

import (
	"errors"
	"strconv"
	"testing"
	"time"
)

func TestBuildPublicResultsModelAppliesVisibilityAndPublicationOrder(t *testing.T) {
	t.Parallel()
	model, err := BuildPublicResultsModel(PublicResultsSource{
		EventID:         41,
		EventSlug:       "demo",
		EventName:       "Demo",
		EventLocale:     "de-DE",
		ContentLanguage: "fr",
		Revision:        4,
		Status:          ResultsPublicationPartial,
		PublishedAt:     time.Date(2026, 8, 21, 14, 0, 0, 0, time.UTC),
		Items: []PublicResultsSourceItem{
			{
				Ref: ResultItemRef{
					Kind:                 ResultItemNoPublicResults,
					CompetitionSessionID: 12,
					DisplayOrder:         1,
				},
				CompetitionTitle: "Private Final",
			},
			{
				Ref: ResultItemRef{
					Kind:                 ResultItemCompetition,
					CompetitionSessionID: 11,
					DisplayOrder:         2,
				},
				CompetitionTitle: "Open Final",
				Score: ScorePolicy{
					Type: Decimal, Visibility: ScoreCrewOnly, Unit: "pts",
					Precision: 2,
				},
				Entries: []PublicResultsSourceEntry{
					{
						Name: "Aurora", ResultDisposition: "Eligible",
						Standing: Placed, Placement: 1, DisplayOrder: 1,
						DecimalScore: "12.50",
					},
					{
						Name: "Borealis", ResultDisposition: "Eligible",
						Standing: Unplaced, LockedOrder: 2, DecimalScore: "11.00",
					},
					{
						Name: "Cygnus", ResultDisposition: "Disqualified",
						LockedOrder: 3, PublicDisqualificationMessage: "Missed checkpoint",
					},
					{Name: "Hidden", ResultDisposition: "Withheld", LockedOrder: 4},
				},
				Awards: []PublicResultsSourceAward{{
					Name: "Audience Choice", Recipients: []string{"Aurora"},
				}},
			},
		},
	})
	if err != nil {
		t.Fatalf("build public Results model: %v", err)
	}
	if len(model.Items) != 2 ||
		model.Event.EventLocale != "de-DE" ||
		model.Event.ContentLanguage != "fr" ||
		model.Event.Language != "fr" ||
		model.Items[0].NoPublicResults == nil ||
		model.Items[0].NoPublicResults.Explanation != "No results published." ||
		model.Items[1].Competition == nil {
		t.Fatalf("ordered public Results model = %+v", model)
	}
	competition := model.Items[1].Competition
	if len(competition.Placed) != 1 ||
		competition.Placed[0].Score != "" ||
		len(competition.Unplaced) != 1 ||
		len(competition.Disqualified) != 1 ||
		competition.Disqualified[0].Message != "Missed checkpoint" ||
		len(competition.Awards) != 1 {
		t.Fatalf("public Competition model = %+v", competition)
	}
}

func TestBuildPublicResultsModelFormatsPublicScoresAndIndependentAwards(t *testing.T) {
	t.Parallel()
	duration := 90*time.Second + 250*time.Millisecond
	model, err := BuildPublicResultsModel(PublicResultsSource{
		EventID: 41, EventSlug: "demo",
		EventName: "Demo", Revision: 2, Status: ResultsPublicationFinal,
		Items: []PublicResultsSourceItem{
			{
				Ref: ResultItemRef{
					Kind:                 ResultItemCompetition,
					CompetitionSessionID: 11,
					DisplayOrder:         1,
				},
				CompetitionTitle: "Timed Final",
				Score: ScorePolicy{
					Type: Duration, Visibility: ScorePublic,
					Unit: "s", Precision: 3,
				},
				Entries: []PublicResultsSourceEntry{{
					Name: "Aurora", ResultDisposition: "Eligible",
					Standing: Placed, Placement: 1, DisplayOrder: 1,
					DurationScore: &duration,
				}},
			},
			{
				Ref: ResultItemRef{
					Kind: ResultItemEventAward, AwardKey: "community",
					DisplayOrder: 2,
				},
				Award: &PublicResultsSourceAward{
					Name: "Community Award", Recipients: []string{"Borealis"},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("build scored public Results model: %v", err)
	}
	if got := model.Items[0].Competition.Placed[0].Score; got != "90.250 s" {
		t.Fatalf("public Duration score = %q", got)
	}
	if model.Items[1].Award == nil ||
		model.Items[1].Award.Name != "Community Award" {
		t.Fatalf("independent Award = %+v", model.Items[1])
	}
}

func TestBuildPublicResultsModelRequiresIncreasingPositions(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		orders  []int
		wantErr bool
	}{
		{name: "gaps", orders: []int{2, 4}},
		{name: "equal", orders: []int{2, 2}, wantErr: true},
		{name: "decreasing", orders: []int{3, 2}, wantErr: true},
		{name: "zero", orders: []int{0}, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			source := PublicResultsSource{
				EventID: 41, EventSlug: "demo", EventName: "Demo",
				Revision: 1, Status: ResultsPublicationPartial,
			}
			for index, order := range test.orders {
				key := "award-" + strconv.Itoa(index)
				source.Items = append(source.Items, PublicResultsSourceItem{
					Ref: ResultItemRef{
						Kind: ResultItemEventAward, AwardKey: key,
						DisplayOrder: order,
					},
					Award: &PublicResultsSourceAward{
						Key: key, Name: "Award", Recipients: []string{"Aurora"},
					},
				})
			}
			model, err := BuildPublicResultsModel(source)
			if test.wantErr {
				if !errors.Is(err, ErrResultsRendering) {
					t.Fatalf("public Results model error = %v", err)
				}
				return
			}
			if err != nil || len(model.Items) != len(test.orders) {
				t.Fatalf("public Results model = %+v, %v", model, err)
			}
		})
	}
}
