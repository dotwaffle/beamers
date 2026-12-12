package scheduledbackup

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"time"
)

const recordVersion = 1

// maxRecordBytes bounds the state record that the scheduler reads.
const maxRecordBytes = 4 << 20

// record is the state of the scheduled Backup in the data directory.
type record struct {
	Version int    `json:"version"`
	Owner   string `json:"owner"`
	// Last is the newest confirmed archive.
	Last *lastArchive `json:"last,omitempty"`
	// Protected is the newest confirmed archive with an authority entry.
	// Pruning never deletes it.
	Protected string `json:"protected,omitempty"`
	// Confirmed are the final names that reconcile or a run confirmed.
	// Only these are retention candidates.
	Confirmed []confirmedArchive `json:"confirmed"`
	// Unresolved are final names that are published but not confirmed.
	// Beamers never deletes them.
	Unresolved []string `json:"unresolved"`
}

type lastArchive struct {
	Name        string    `json:"name"`
	SnapshotAt  time.Time `json:"snapshot_at"`
	PublishedAt time.Time `json:"published_at,omitzero"`
}

type confirmedArchive struct {
	Name      string    `json:"name"`
	Stamp     time.Time `json:"stamp"`
	Authority bool      `json:"authority"`
}

// readRecord reads the state record. A missing record is not an error. A
// record that cannot be decoded is returned as damaged, and the caller
// reconciles every name.
func readRecord(dataDir string) (record, bool, error) {
	content, err := readSmallFile(filepath.Join(dataDir, recordFileName), maxRecordBytes)
	if errors.Is(err, fs.ErrNotExist) {
		return record{}, false, nil
	}
	if err != nil {
		return record{}, false, fmt.Errorf("read the scheduled Backup state: %w", err)
	}
	var found record
	if err = json.Unmarshal(content, &found); err != nil || found.Version != recordVersion {
		return record{}, false, errors.New("the scheduled Backup state is damaged")
	}
	return found, true, nil
}

func writeRecord(dataDir string, state record) error {
	state.Version = recordVersion
	content, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("encode the scheduled Backup state: %w", err)
	}
	return writeFileAtomically(dataDir, recordFileName, append(content, '\n'))
}

// finished returns the record sorted, with Last and Protected set from the
// confirmed names. publishedAt is kept for the name that it belongs to.
func (state record) finished() record {
	state.Confirmed = slices.Clone(state.Confirmed)
	state.Unresolved = slices.Clone(state.Unresolved)
	slices.SortFunc(state.Confirmed, func(first, second confirmedArchive) int {
		return first.Stamp.Compare(second.Stamp)
	})
	slices.Sort(state.Unresolved)
	state.Unresolved = slices.Compact(state.Unresolved)
	state.Protected = ""
	for _, archive := range slices.Backward(state.Confirmed) {
		if archive.Authority {
			state.Protected = archive.Name
			break
		}
	}
	if len(state.Confirmed) == 0 {
		state.Last = nil
		return state
	}
	newest := state.Confirmed[len(state.Confirmed)-1]
	if state.Last != nil && state.Last.Name == newest.Name {
		return state
	}
	state.Last = &lastArchive{Name: newest.Name, SnapshotAt: newest.Stamp}
	return state
}

// newestStamp is the stamp of the newest confirmed archive.
func (state record) newestStamp() (time.Time, bool) {
	if len(state.Confirmed) == 0 {
		return time.Time{}, false
	}
	newest := state.Confirmed[0].Stamp
	for _, archive := range state.Confirmed[1:] {
		if archive.Stamp.After(newest) {
			newest = archive.Stamp
		}
	}
	return newest, true
}

func (state record) confirmedNames() map[string]confirmedArchive {
	names := make(map[string]confirmedArchive, len(state.Confirmed))
	for _, archive := range state.Confirmed {
		names[archive.Name] = archive
	}
	return names
}
