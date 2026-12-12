package scheduledbackup

import (
	"slices"
	"time"
)

// retentionInput is a published archive and the confirmed archives that
// retention can keep or delete.
type retentionInput struct {
	confirmed []confirmedArchive
	published string
	protected string
	keepLast  int
	keepDays  int
}

// pruneSelection returns the confirmed archives to delete, oldest first. It
// keeps the newest keepLast archives, the newest archive of each of the
// last keepDays UTC days counted from the stamp of the published archive,
// the published archive and the protected archive.
func pruneSelection(input retentionInput) []string {
	candidates := slices.Clone(input.confirmed)
	slices.SortFunc(candidates, func(first, second confirmedArchive) int {
		return second.Stamp.Compare(first.Stamp)
	})
	keep := map[string]bool{input.published: true}
	if input.protected != "" {
		keep[input.protected] = true
	}
	for index, candidate := range candidates {
		if index < input.keepLast {
			keep[candidate.Name] = true
		}
	}
	var publishedStamp time.Time
	for _, candidate := range candidates {
		if candidate.Name == input.published {
			publishedStamp = candidate.Stamp
		}
	}
	if input.keepDays > 0 && !publishedStamp.IsZero() {
		lastDay := utcDay(publishedStamp)
		firstDay := lastDay.AddDate(0, 0, -(input.keepDays - 1))
		kept := make(map[time.Time]bool)
		// Newest first, so the first archive of a day is its newest.
		for _, candidate := range candidates {
			day := utcDay(candidate.Stamp)
			if day.Before(firstDay) || day.After(lastDay) || kept[day] {
				continue
			}
			kept[day] = true
			keep[candidate.Name] = true
		}
	}
	var prune []string
	for _, candidate := range slices.Backward(candidates) {
		if !keep[candidate.Name] {
			prune = append(prune, candidate.Name)
		}
	}
	return prune
}

func utcDay(stamp time.Time) time.Time {
	year, month, day := stamp.UTC().Date()
	return time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
}
