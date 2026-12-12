package scheduledbackup

import (
	"encoding/hex"
	"strings"
	"time"
)

const (
	ownerFileName  = ".beamers-backup-owner"
	recordFileName = ".beamers-scheduled-backup.json"
	stampLayout    = "20060102T150405Z"
	archivePrefix  = "beamers-"
	archiveSuffix  = ".beamers-backup"
	partialPrefix  = ".beamers-"
	partialSuffix  = ".partial"
	ownerHexLength = 32
)

// stampOf is the stamp of a Backup that started at created: UTC, whole
// seconds. It is also the created_at of the Manifest.
func stampOf(created time.Time) time.Time {
	return created.UTC().Truncate(time.Second)
}

func formatStamp(stamp time.Time) string {
	return stamp.UTC().Format(stampLayout)
}

// parseStamp accepts only a valid calendar time in the stamp layout.
func parseStamp(text string) (time.Time, bool) {
	stamp, err := time.Parse(stampLayout, text)
	if err != nil || stamp.Format(stampLayout) != text {
		return time.Time{}, false
	}
	return stamp, true
}

func validOwner(owner string) bool {
	if len(owner) != ownerHexLength || strings.ToLower(owner) != owner {
		return false
	}
	_, err := hex.DecodeString(owner)
	return err == nil
}

// archiveName is the final name of a published archive.
func archiveName(owner string, stamp time.Time) string {
	return archivePrefix + owner + "-" + formatStamp(stamp) + archiveSuffix
}

// partialName is the name that a run writes before it publishes.
func partialName(owner string, stamp time.Time) string {
	return partialPrefix + owner + "-" + formatStamp(stamp) + partialSuffix
}

// stagingName is the directory of the staged snapshot of a run.
func stagingName(owner string, stamp time.Time) string {
	return owner + "-" + formatStamp(stamp)
}

// ownedStamp parses <owner>-<stamp> after prefix and before suffix. The
// whole name must match.
func ownedStamp(name, prefix, owner, suffix string) (time.Time, bool) {
	rest, found := strings.CutPrefix(name, prefix+owner+"-")
	if !found {
		return time.Time{}, false
	}
	text, found := strings.CutSuffix(rest, suffix)
	if !found {
		return time.Time{}, false
	}
	return parseStamp(text)
}

// parseArchiveName returns the stamp of a final archive name of owner.
func parseArchiveName(name, owner string) (time.Time, bool) {
	return ownedStamp(name, archivePrefix, owner, archiveSuffix)
}

func isPartialName(name, owner string) bool {
	_, found := ownedStamp(name, partialPrefix, owner, partialSuffix)
	return found
}

func isStagingName(name, owner string) bool {
	_, found := ownedStamp(name, "", owner, "")
	return found
}
