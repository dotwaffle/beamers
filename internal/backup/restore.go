package backup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/dotwaffle/beamers/internal/localtls"
	"github.com/dotwaffle/beamers/internal/store"
	"github.com/dotwaffle/beamers/internal/systemactor"
)

const restoreJournalVersion = 1

type restorePhase string

const (
	restorePrepared               restorePhase = "prepared"
	restoreDataQuarantined        restorePhase = "data_quarantined"
	restoreAttachmentsQuarantined restorePhase = "attachments_quarantined"
	restoreAttachmentsInstalled   restorePhase = "attachments_installed"
	restoreDataInstalled          restorePhase = "data_installed"
	restoreCommitted              restorePhase = "committed"
)

// RestorePlan is the exact non-overwriting filesystem replacement plan.
type RestorePlan struct {
	JournalPath                         string                    `json:"journal_path"`
	DataDir                             string                    `json:"data_dir"`
	AttachmentsDir                      string                    `json:"attachments_dir"`
	DataQuarantine                      string                    `json:"data_quarantine,omitempty"`
	AttachmentsQuarantine               string                    `json:"attachments_quarantine,omitempty"`
	ReplacesData                        bool                      `json:"replaces_data"`
	ReplacesAttachments                 bool                      `json:"replaces_attachments"`
	ForcedUnsupported                   bool                      `json:"forced_unsupported"`
	ForceReason                         string                    `json:"force_reason,omitempty"`
	UnknownSchemaElements               []string                  `json:"unknown_schema_elements,omitempty"`
	ConfigurationDifferences            []ConfigurationDifference `json:"configuration_differences,omitempty"`
	RequiresConfigurationAcknowledgment bool                      `json:"requires_configuration_acknowledgment"`
	Manifest                            Manifest                  `json:"manifest"`
}

// ApplyOptions carries the repeated safeguard for a forced unsupported Restore.
type ApplyOptions struct {
	AcknowledgeUnsupportedRisks         bool
	AcknowledgeConfigurationDifferences bool
}

type restoreJournal struct {
	Version                   int          `json:"version"`
	Phase                     restorePhase `json:"phase"`
	Plan                      RestorePlan  `json:"plan"`
	StagingRoot               string       `json:"staging_root"`
	StagedData                string       `json:"staged_data"`
	StagedAttachments         string       `json:"staged_attachments"`
	ExternalAttachments       bool         `json:"external_attachments"`
	DataQuarantineRoot        string       `json:"data_quarantine_root,omitempty"`
	AttachmentsQuarantineRoot string       `json:"attachments_quarantine_root,omitempty"`
}

// PrepareRestore verifies and stages a Backup, then persists its exact cutover plan.
func PrepareRestore(ctx context.Context, input RestoreInput) (RestorePlan, error) {
	return prepareRestore(ctx, input, createRestoreJournal)
}

// prepareRestore is PrepareRestore with the journal creation as a seam.
func prepareRestore(
	ctx context.Context,
	input RestoreInput,
	createJournal func(string, restoreJournal) (bool, error),
) (_ RestorePlan, returnErr error) {
	// journalPublished disarms every cleanup below: see the journal creation.
	journalPublished := false
	if input.InputPath == "" || input.DataDir == "" {
		return RestorePlan{}, errors.New("Restore input and data directory are required")
	}
	ctx = systemactor.NewContext(ctx, systemactor.Backup)
	input.ForceReason = strings.TrimSpace(input.ForceReason)
	if input.ForceUnsupported &&
		(input.ForceReason == "" || !input.AcknowledgeUnsupportedRisks) {
		return RestorePlan{}, errors.New(
			"forced unsupported Restore requires a reason and acknowledgment that it makes no safety claim",
		)
	}
	absoluteInput, pathErr := filepath.Abs(input.InputPath)
	if pathErr != nil {
		return RestorePlan{}, fmt.Errorf("resolve Restore input: %w", pathErr)
	}
	input.InputPath = absoluteInput
	absoluteDataDir, pathErr := filepath.Abs(input.DataDir)
	if pathErr != nil {
		return RestorePlan{}, fmt.Errorf("resolve Restore data directory: %w", pathErr)
	}
	input.DataDir = absoluteDataDir
	if input.AttachmentsDir == "" {
		input.AttachmentsDir = filepath.Join(input.DataDir, "attachments")
	} else {
		absoluteAttachments, attachmentsPathErr := filepath.Abs(input.AttachmentsDir)
		if attachmentsPathErr != nil {
			return RestorePlan{}, fmt.Errorf(
				"resolve Restore Attachment Store: %w",
				attachmentsPathErr,
			)
		}
		input.AttachmentsDir = absoluteAttachments
	}
	externalAttachments := store.UsesExternalAttachments(input.DataDir, input.AttachmentsDir)
	if externalAttachments && pathsOverlap(input.DataDir, input.AttachmentsDir) {
		return RestorePlan{}, errors.New(
			"Restore data directory and external Attachment Store must not overlap",
		)
	}

	journalPath := input.DataDir + ".beamers-restore.json"
	if journalErr := requireAbsent(journalPath, "Restore journal"); journalErr != nil {
		return RestorePlan{}, journalErr
	}
	replacesData, inspectErr := pathExists(input.DataDir)
	if inspectErr != nil {
		return RestorePlan{}, fmt.Errorf("inspect Restore data directory: %w", inspectErr)
	}
	replacesAttachments := false
	if externalAttachments {
		found, attachmentsInspectErr := pathExists(input.AttachmentsDir)
		if attachmentsInspectErr != nil {
			return RestorePlan{}, fmt.Errorf(
				"inspect Restore Attachment Store: %w",
				attachmentsInspectErr,
			)
		}
		replacesAttachments = found
	}
	if !input.Replace && (replacesData || replacesAttachments) {
		return RestorePlan{}, errors.New("Restore destination already exists; preview replacement first")
	}

	stagingRoot, stagingErr := os.MkdirTemp(
		filepath.Dir(input.DataDir),
		"."+filepath.Base(input.DataDir)+".beamers-restore-*",
	)
	if stagingErr != nil {
		return RestorePlan{}, fmt.Errorf("create Restore staging directory: %w", stagingErr)
	}
	defer func() {
		if returnErr != nil && !journalPublished {
			returnErr = errors.Join(returnErr, os.RemoveAll(stagingRoot))
		}
	}()
	stagedArchive := filepath.Join(stagingRoot, "archive")
	if copyErr := copyFileExclusive(ctx, input.InputPath, stagedArchive); copyErr != nil {
		return RestorePlan{}, copyErr
	}
	manifest, verifyErr := Verify(ctx, stagedArchive)
	if verifyErr != nil {
		return RestorePlan{}, verifyErr
	}
	target, configurationErr := normalizeConfiguration(input.Configuration)
	if configurationErr != nil {
		return RestorePlan{}, configurationErr
	}
	configurationDifferences, requiresConfigurationAcknowledgment :=
		compareConfigurations(manifest.Configuration, target)

	stagedData := filepath.Join(stagingRoot, "data")
	if mkdirErr := os.Mkdir(stagedData, 0o700); mkdirErr != nil {
		return RestorePlan{}, errors.New("create Restore data staging")
	}
	stagedAttachments := filepath.Join(stagedData, "attachments")
	if externalAttachments {
		externalStaging, externalStagingErr := os.MkdirTemp(
			filepath.Dir(input.AttachmentsDir),
			"."+filepath.Base(input.AttachmentsDir)+".beamers-restore-*",
		)
		if externalStagingErr != nil {
			return RestorePlan{}, fmt.Errorf(
				"create Restore Attachment staging: %w",
				externalStagingErr,
			)
		}
		stagedAttachments = externalStaging
		defer func() {
			if returnErr != nil && !journalPublished {
				returnErr = errors.Join(returnErr, os.RemoveAll(stagedAttachments))
			}
		}()
	}
	if extractErr := extractRestore(
		ctx,
		stagedArchive,
		stagedData,
		stagedAttachments,
		manifest,
	); extractErr != nil {
		return RestorePlan{}, extractErr
	}
	compatibilityErr := validateCompatibility(manifest)
	validationErr := store.ValidateSnapshot(
		ctx,
		filepath.Join(stagedData, "beamers.db"),
	)
	// A token is refused apart from every other check, so no other failure
	// and no force option can let an archive with a token through.
	if tokenErr := store.ValidateNoHostSetupTokens(
		ctx,
		filepath.Join(stagedData, "beamers.db"),
	); tokenErr != nil {
		return RestorePlan{}, tokenErr
	}
	if manifest.Mode == Sanitized {
		validationErr = errors.Join(
			validationErr,
			store.ValidateSanitizedSnapshot(
				ctx,
				filepath.Join(stagedData, "beamers.db"),
			),
		)
	}
	var unsupported store.UnsupportedSnapshotInspection
	switch {
	case compatibilityErr == nil && validationErr == nil:
		if input.ForceUnsupported {
			return RestorePlan{}, errors.New("Restore is supported; force option is not permitted")
		}
	case !input.ForceUnsupported:
		return RestorePlan{}, errors.Join(compatibilityErr, validationErr)
	default:
		unsupported, validationErr = store.InspectUnsupportedSnapshot(
			ctx,
			filepath.Join(stagedData, "beamers.db"),
		)
		if validationErr != nil {
			return RestorePlan{}, validationErr
		}
		if unsupported.SchemaVersion != manifest.SchemaVersion {
			return RestorePlan{}, errors.New(
				"backup manifest schema version does not match its database copy",
			)
		}
	}
	if markerErr := createInstallationMarker(stagedData); markerErr != nil {
		return RestorePlan{}, markerErr
	}
	if syncErr := syncTreeDirectories(stagedData); syncErr != nil {
		return RestorePlan{}, syncErr
	}
	if externalAttachments {
		if syncErr := syncTreeDirectories(stagedAttachments); syncErr != nil {
			return RestorePlan{}, syncErr
		}
	}

	var dataQuarantineRoot, attachmentsQuarantineRoot string
	if replacesData {
		reserved, reserveErr := os.MkdirTemp(
			filepath.Dir(input.DataDir),
			"."+filepath.Base(input.DataDir)+".beamers-quarantine-*",
		)
		if reserveErr != nil {
			return RestorePlan{}, fmt.Errorf("reserve Restore data quarantine: %w", reserveErr)
		}
		dataQuarantineRoot = reserved
		defer func() {
			if returnErr != nil && !journalPublished {
				returnErr = errors.Join(returnErr, os.RemoveAll(dataQuarantineRoot))
			}
		}()
	}
	if replacesAttachments {
		reserved, reserveErr := os.MkdirTemp(
			filepath.Dir(input.AttachmentsDir),
			"."+filepath.Base(input.AttachmentsDir)+".beamers-quarantine-*",
		)
		if reserveErr != nil {
			return RestorePlan{}, fmt.Errorf(
				"reserve Restore Attachment quarantine: %w",
				reserveErr,
			)
		}
		attachmentsQuarantineRoot = reserved
		defer func() {
			if returnErr != nil && !journalPublished {
				returnErr = errors.Join(returnErr, os.RemoveAll(attachmentsQuarantineRoot))
			}
		}()
	}
	plan := RestorePlan{
		JournalPath:                         journalPath,
		DataDir:                             input.DataDir,
		AttachmentsDir:                      input.AttachmentsDir,
		ReplacesData:                        replacesData,
		ReplacesAttachments:                 replacesAttachments,
		ForcedUnsupported:                   input.ForceUnsupported,
		ForceReason:                         input.ForceReason,
		UnknownSchemaElements:               unsupported.UnknownSchemaElements,
		ConfigurationDifferences:            configurationDifferences,
		RequiresConfigurationAcknowledgment: requiresConfigurationAcknowledgment,
		Manifest:                            manifest,
	}
	if replacesData {
		plan.DataQuarantine = filepath.Join(dataQuarantineRoot, "original")
	}
	if replacesAttachments {
		plan.AttachmentsQuarantine = filepath.Join(attachmentsQuarantineRoot, "original")
	}
	journal := restoreJournal{
		Version:                   restoreJournalVersion,
		Phase:                     restorePrepared,
		Plan:                      plan,
		StagingRoot:               stagingRoot,
		StagedData:                stagedData,
		StagedAttachments:         stagedAttachments,
		ExternalAttachments:       externalAttachments,
		DataQuarantineRoot:        dataQuarantineRoot,
		AttachmentsQuarantineRoot: attachmentsQuarantineRoot,
	}
	// From the moment the journal has its final name, another process can
	// take exclusive access and act on it. This function holds no lock, so
	// it must not remove what the journal names after that moment.
	published, journalErr := createJournal(journalPath, journal)
	journalPublished = published
	if journalErr != nil && published {
		return RestorePlan{}, fmt.Errorf(
			"%w: %w", ErrRestorePreparedNotDurable, journalErr,
		)
	}
	if journalErr != nil {
		return RestorePlan{}, journalErr
	}
	returnErr = nil
	return plan, nil
}

// ApplyRestore executes one prepared journal and proves the installed state ready.
func ApplyRestore(ctx context.Context, journalPath string) (Manifest, error) {
	ctx = systemactor.NewContext(ctx, systemactor.Backup)
	return applyRestoreWithOptions(ctx, journalPath, ApplyOptions{}, nil)
}

// ApplyRestoreWithOptions executes a prepared forced Restore with repeated acknowledgment.
func ApplyRestoreWithOptions(
	ctx context.Context,
	journalPath string,
	options ApplyOptions,
) (Manifest, error) {
	ctx = systemactor.NewContext(ctx, systemactor.Backup)
	return applyRestoreWithOptions(ctx, journalPath, options, nil)
}

// InspectPreparedRestore validates and returns an intact prepared Restore.
// The Boolean reports whether a journal exists, including when that journal is invalid.
func InspectPreparedRestore(
	ctx context.Context,
	journalPath string,
) (RestorePlan, bool, error) {
	journal, err := readRestoreJournal(journalPath)
	if errors.Is(err, os.ErrNotExist) {
		return RestorePlan{}, false, nil
	}
	if err != nil {
		return RestorePlan{}, true, err
	}
	if stateErr := validatePreparedRestoreState(journal); stateErr != nil {
		return RestorePlan{}, true, stateErr
	}
	if err = validatePreparedRestore(ctx, journal); err != nil {
		return RestorePlan{}, true, fmt.Errorf("prepared Restore is damaged: %w", err)
	}
	return journal.Plan, true, nil
}

// CancelPreparedRestore abandons one intact plan before cutover starts.
func CancelPreparedRestore(
	ctx context.Context,
	journalPath string,
) (returnErr error) {
	ctx = systemactor.NewContext(ctx, systemactor.Backup)
	return cancelPreparedRestore(ctx, journalPath, restoreJournalHooks{})
}

func cancelPreparedRestore(
	ctx context.Context,
	journalPath string,
	hooks restoreJournalHooks,
) (returnErr error) {
	held, err := holdSeenRestoreJournal(journalPath, hooks)
	if err != nil {
		return err
	}
	defer func() {
		returnErr = errors.Join(returnErr, held.release())
	}()
	journal := held.journal
	if stateErr := validatePreparedRestoreState(journal); stateErr != nil {
		return stateErr
	}
	if err = validatePreparedRestore(ctx, journal); err != nil {
		return fmt.Errorf("prepared Restore is damaged: %w", err)
	}
	return cleanupPreparedRestore(journal)
}

func validatePreparedRestoreState(journal restoreJournal) error {
	if journal.Phase != restorePrepared {
		return errors.New("Restore cutover already started")
	}
	if err := validatePreparedRestoreOwnership(journal); err != nil {
		return err
	}
	started, err := restoreCutoverStarted(journal)
	if err != nil {
		return err
	}
	if started {
		return errors.New("Restore cutover already started")
	}
	return validateReservedRestoreRoots(journal)
}

func validatePreparedRestoreOwnership(journal restoreJournal) error {
	dataParent := filepath.Dir(journal.Plan.DataDir)
	if journal.Plan.JournalPath != journal.Plan.DataDir+".beamers-restore.json" ||
		!ownedRestoreRoot(
			journal.StagingRoot,
			dataParent,
			"."+filepath.Base(journal.Plan.DataDir)+".beamers-restore-",
		) ||
		journal.StagedData != filepath.Join(journal.StagingRoot, "data") {
		return errors.New("Restore journal contains invalid owned paths")
	}
	if journal.ExternalAttachments {
		if !ownedRestoreRoot(
			journal.StagedAttachments,
			filepath.Dir(journal.Plan.AttachmentsDir),
			"."+filepath.Base(journal.Plan.AttachmentsDir)+".beamers-restore-",
		) {
			return errors.New("Restore journal contains invalid owned paths")
		}
	} else if journal.StagedAttachments != filepath.Join(journal.StagedData, "attachments") {
		return errors.New("Restore journal contains invalid owned paths")
	}
	for _, owned := range []struct {
		root, target string
		replaces     bool
	}{
		{journal.DataQuarantineRoot, journal.Plan.DataDir, journal.Plan.ReplacesData},
		{
			journal.AttachmentsQuarantineRoot,
			journal.Plan.AttachmentsDir,
			journal.Plan.ReplacesAttachments,
		},
	} {
		if !owned.replaces {
			if owned.root != "" ||
				owned.target == journal.Plan.DataDir &&
					journal.Plan.DataQuarantine != "" ||
				owned.target == journal.Plan.AttachmentsDir &&
					journal.Plan.AttachmentsQuarantine != "" {
				return errors.New("Restore journal contains invalid owned paths")
			}
			continue
		}
		if !ownedRestoreRoot(
			owned.root,
			filepath.Dir(owned.target),
			"."+filepath.Base(owned.target)+".beamers-quarantine-",
		) {
			return errors.New("Restore journal contains invalid owned paths")
		}
	}
	if journal.Plan.ReplacesData &&
		journal.Plan.DataQuarantine != filepath.Join(journal.DataQuarantineRoot, "original") ||
		journal.Plan.ReplacesAttachments &&
			journal.Plan.AttachmentsQuarantine !=
				filepath.Join(journal.AttachmentsQuarantineRoot, "original") {
		return errors.New("Restore journal contains invalid owned paths")
	}
	return nil
}

func ownedRestoreRoot(path, parent, prefix string) bool {
	return path != "" &&
		filepath.Dir(path) == parent &&
		strings.HasPrefix(filepath.Base(path), prefix)
}

func validateReservedRestoreRoots(journal restoreJournal) error {
	for _, root := range []string{
		journal.DataQuarantineRoot,
		journal.AttachmentsQuarantineRoot,
	} {
		if root == "" {
			continue
		}
		info, err := os.Lstat(root)
		if err != nil || !info.IsDir() {
			return errors.Join(err, errors.New("prepared Restore quarantine is damaged"))
		}
		entries, err := os.ReadDir(root)
		if err != nil || len(entries) != 0 {
			return errors.Join(err, errors.New("prepared Restore quarantine is damaged"))
		}
	}
	return nil
}

func cleanupPreparedRestore(journal restoreJournal) error {
	var cleanupErr error
	for _, path := range []string{
		journal.StagingRoot,
		journal.StagedAttachments,
		journal.DataQuarantineRoot,
		journal.AttachmentsQuarantineRoot,
	} {
		if path == "" ||
			path == journal.StagedAttachments && !journal.ExternalAttachments {
			continue
		}
		cleanupErr = errors.Join(cleanupErr, removeRestoreRoot(path))
	}
	if cleanupErr != nil {
		return cleanupErr
	}
	return removeJournal(journal.Plan.JournalPath)
}

func removeRestoreRoot(path string) error {
	if err := os.RemoveAll(path); err != nil {
		return err
	}
	return syncDirectory(filepath.Dir(path))
}

func applyRestore(
	ctx context.Context,
	journalPath string,
	afterPhase func(restorePhase) error,
) (Manifest, error) {
	return applyRestoreWithOptions(ctx, journalPath, ApplyOptions{}, afterPhase)
}

// ErrRestoreJournalChanged reports that another process replaced or advanced
// the Restore journal while this command waited for exclusive access.
var ErrRestoreJournalChanged = errors.New(
	"Restore journal changed while this command waited; inspect the Restore again",
)

// restoreJournalAttempts limits how often holdRestoreJournal starts again
// when the journal names other roots after the wait.
const restoreJournalAttempts = 3

type heldRestoreJournal struct {
	// journal is the journal as it is under exclusive access.
	journal restoreJournal
	// unchanged reports that the journal equals the first one this command read.
	unchanged bool
	release   func() error
}

// restoreJournalHooks are test seams of holdRestoreJournal.
type restoreJournalHooks struct {
	// beforeAccess runs after a read that selects roots, before the lock.
	beforeAccess func()
	// underAccess runs with the lock held, before the read that counts.
	underAccess func()
}

// restoreJournalAbsentError marks that no journal existed when the command
// started. It keeps the text and the cause of the read error.
type restoreJournalAbsentError struct{ err error }

func (absent restoreJournalAbsentError) Error() string { return absent.err.Error() }
func (absent restoreJournalAbsentError) Unwrap() error { return absent.err }

// errRestoreJournalRemoved reports that the journal existed when the command
// started and that another process removed it during the wait.
var errRestoreJournalRemoved = errors.New("Restore journal was removed during the wait")

func restoreAccessRoots(journal restoreJournal) []string {
	roots := []string{journal.Plan.DataDir}
	if journal.ExternalAttachments {
		roots = append(roots, journal.Plan.AttachmentsDir)
	}
	return roots
}

// holdRestoreJournal takes exclusive access to the roots that the journal
// names and then reads the journal again. Only that read is safe to act on:
// another process can apply, cancel, or replace the plan during the wait.
// Earlier reads only select the roots. When the journal names other roots
// under the lock, the helper releases the lock and locks those roots instead.
// unchanged always compares with the first read, so a retry cannot adopt a
// plan that the command never saw.
//
// Only a journal read reports absence. A lock that cannot be taken is an
// error, also when its cause is a missing directory.
func holdRestoreJournal(
	journalPath string,
	hooks restoreJournalHooks,
) (heldRestoreJournal, error) {
	first, err := readRestoreJournal(journalPath)
	if errors.Is(err, os.ErrNotExist) {
		return heldRestoreJournal{}, restoreJournalAbsentError{err: err}
	}
	if err != nil {
		return heldRestoreJournal{}, err
	}
	seen := first
	for range restoreJournalAttempts {
		if hooks.beforeAccess != nil {
			hooks.beforeAccess()
		}
		release, lockErr := store.HoldExclusiveAccess(restoreAccessRoots(seen)...)
		if lockErr != nil {
			return heldRestoreJournal{}, lockErr
		}
		if hooks.underAccess != nil {
			hooks.underAccess()
		}
		current, readErr := readRestoreJournal(journalPath)
		if errors.Is(readErr, os.ErrNotExist) {
			if releaseErr := release(); releaseErr != nil {
				return heldRestoreJournal{}, releaseErr
			}
			return heldRestoreJournal{}, errRestoreJournalRemoved
		}
		if readErr != nil {
			return heldRestoreJournal{}, errors.Join(readErr, release())
		}
		if slices.Equal(restoreAccessRoots(current), restoreAccessRoots(seen)) {
			return heldRestoreJournal{
				journal:   current,
				unchanged: reflect.DeepEqual(current, first),
				release:   release,
			}, nil
		}
		if releaseErr := release(); releaseErr != nil {
			return heldRestoreJournal{}, releaseErr
		}
		seen = current
	}
	return heldRestoreJournal{}, ErrRestoreJournalChanged
}

// sameRestorePlan compares two plans as the journal stores them. A plan that
// went through the journal has nil where the prepared plan can have an empty
// list, so a comparison of the values in memory would refuse the plan of the
// command itself.
func sameRestorePlan(first, second RestorePlan) bool {
	firstContent, firstErr := json.Marshal(first)
	secondContent, secondErr := json.Marshal(second)
	return firstErr == nil && secondErr == nil && bytes.Equal(firstContent, secondContent)
}

// holdSeenRestoreJournal is holdRestoreJournal for a command that acts on one
// plan: the journal under the lock must be the one that the command first saw.
func holdSeenRestoreJournal(
	journalPath string,
	hooks restoreJournalHooks,
) (heldRestoreJournal, error) {
	held, err := holdRestoreJournal(journalPath, hooks)
	if errors.Is(err, errRestoreJournalRemoved) {
		return heldRestoreJournal{}, ErrRestoreJournalChanged
	}
	if err != nil {
		return heldRestoreJournal{}, err
	}
	if !held.unchanged {
		return heldRestoreJournal{}, errors.Join(ErrRestoreJournalChanged, held.release())
	}
	return held, nil
}

func applyRestoreWithOptions(
	ctx context.Context,
	journalPath string,
	options ApplyOptions,
	afterPhase func(restorePhase) error,
) (Manifest, error) {
	return applyHeldRestore(ctx, journalPath, heldApply{options: options, afterPhase: afterPhase})
}

// heldApply holds what applyHeldRestore needs besides the journal path.
type heldApply struct {
	options ApplyOptions
	// expected, when set, is the plan that the caller prepared itself. The
	// apply stops when the journal under the lock holds another plan.
	expected   *RestorePlan
	afterPhase func(restorePhase) error
	hooks      restoreJournalHooks
}

func applyHeldRestore(
	ctx context.Context,
	journalPath string,
	input heldApply,
) (_ Manifest, returnErr error) {
	options, afterPhase := input.options, input.afterPhase
	held, err := holdSeenRestoreJournal(journalPath, input.hooks)
	if err != nil {
		return Manifest{}, err
	}
	defer func() {
		returnErr = errors.Join(returnErr, held.release())
	}()
	journal := held.journal
	if input.expected != nil && !sameRestorePlan(journal.Plan, *input.expected) {
		return Manifest{}, ErrRestoreJournalChanged
	}
	if journal.Phase != restorePrepared {
		return Manifest{}, errors.New("Restore journal contains an interrupted cutover; recover it first")
	}
	if journal.Plan.ForcedUnsupported && !options.AcknowledgeUnsupportedRisks {
		return Manifest{}, errors.New(
			"forced unsupported Restore requires repeated acknowledgment that it makes no safety claim",
		)
	}
	if journal.Plan.RequiresConfigurationAcknowledgment &&
		!options.AcknowledgeConfigurationDifferences {
		return Manifest{}, errors.New(
			"Restore configuration differences require repeated acknowledgment",
		)
	}
	if preparedErr := validatePreparedRestore(ctx, journal); preparedErr != nil {
		return Manifest{}, preparedErr
	}
	fail := func(cause error) error {
		return errors.Join(cause, rollbackRestore(journal))
	}
	advance := func(phase restorePhase) error {
		journal.Phase = phase
		if updateErr := updateRestoreJournal(journalPath, journal); updateErr != nil {
			return updateErr
		}
		if afterPhase != nil {
			return afterPhase(phase)
		}
		return nil
	}

	// Nothing has moved yet, so a failure here needs no rollback. The
	// journal stays prepared, and a second apply copies again. A Restore
	// that replaces nothing also runs this, so the staged data never
	// brings an authority of its own.
	if keepErr := keepHostAuthority(journal.Plan.DataDir, journal.StagedData); keepErr != nil {
		return Manifest{}, keepErr
	}
	if journal.Plan.ReplacesData {
		if err = renameAndSync(journal.Plan.DataDir, journal.Plan.DataQuarantine); err != nil {
			return Manifest{}, fail(fmt.Errorf("quarantine current installation: %w", err))
		}
	}
	if advanceErr := advance(restoreDataQuarantined); advanceErr != nil {
		return Manifest{}, advanceErr
	}
	if journal.Plan.ReplacesAttachments {
		if err = renameAndSync(
			journal.Plan.AttachmentsDir,
			journal.Plan.AttachmentsQuarantine,
		); err != nil {
			return Manifest{}, fail(fmt.Errorf("quarantine current Attachment Store: %w", err))
		}
	}
	if advanceErr := advance(restoreAttachmentsQuarantined); advanceErr != nil {
		return Manifest{}, advanceErr
	}
	if journal.ExternalAttachments {
		if err = renameAndSync(journal.StagedAttachments, journal.Plan.AttachmentsDir); err != nil {
			return Manifest{}, fail(fmt.Errorf("install restored Attachment Store: %w", err))
		}
	}
	if advanceErr := advance(restoreAttachmentsInstalled); advanceErr != nil {
		return Manifest{}, advanceErr
	}
	if err = renameAndSync(journal.StagedData, journal.Plan.DataDir); err != nil {
		return Manifest{}, fail(fmt.Errorf("install restored data directory: %w", err))
	}
	if advanceErr := advance(restoreDataInstalled); advanceErr != nil {
		return Manifest{}, advanceErr
	}

	if journal.Plan.ForcedUnsupported {
		inspection, inspectErr := store.InspectUnsupportedSnapshot(
			ctx,
			filepath.Join(journal.Plan.DataDir, "beamers.db"),
		)
		if inspectErr != nil || inspection.SchemaVersion != journal.Plan.Manifest.SchemaVersion {
			return Manifest{}, fail(errors.Join(
				inspectErr,
				errors.New("installed unsupported Restore copy changed during cutover"),
			))
		}
	} else {
		if readyErr := store.ValidateSnapshot(
			ctx,
			filepath.Join(journal.Plan.DataDir, "beamers.db"),
		); readyErr != nil {
			return Manifest{}, fail(readyErr)
		}
	}
	if err = advance(restoreCommitted); err != nil {
		return Manifest{}, fail(err)
	}
	if err := cleanupCommittedRestore(journal); err != nil {
		return Manifest{}, err
	}
	return journal.Plan.Manifest, nil
}

func validatePreparedRestore(ctx context.Context, journal restoreJournal) error {
	manifest, err := Verify(ctx, filepath.Join(journal.StagingRoot, "archive"))
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(manifest, journal.Plan.Manifest) {
		return errors.New("staged Restore archive no longer matches its preview")
	}
	databasePath := filepath.Join(journal.StagedData, "beamers.db")
	databaseHash, err := fileSHA256(ctx, databasePath)
	if err != nil || databaseHash != manifest.DatabaseSHA256 {
		return errors.Join(err, errors.New("staged Restore database integrity check failed"))
	}
	if attachmentsErr := validateStagedAttachments(
		ctx,
		journal.StagedAttachments,
		manifest.Attachments,
	); attachmentsErr != nil {
		return attachmentsErr
	}
	if manifest.Mode == Sanitized {
		if sanitizedErr := store.ValidateSanitizedSnapshot(
			ctx,
			databasePath,
		); sanitizedErr != nil {
			return sanitizedErr
		}
	}
	if tokenErr := store.ValidateNoHostSetupTokens(ctx, databasePath); tokenErr != nil {
		return tokenErr
	}
	if journal.Plan.ForcedUnsupported {
		inspection, inspectErr := store.InspectUnsupportedSnapshot(ctx, databasePath)
		if inspectErr != nil ||
			inspection.SchemaVersion != manifest.SchemaVersion ||
			!slices.Equal(
				inspection.UnknownSchemaElements,
				journal.Plan.UnknownSchemaElements,
			) {
			return errors.Join(
				inspectErr,
				errors.New("staged unsupported Restore no longer matches its preview"),
			)
		}
		return nil
	}
	return errors.Join(validateCompatibility(manifest), store.ValidateSnapshot(ctx, databasePath))
}

func validateStagedAttachments(
	ctx context.Context,
	root string,
	attachments []Attachment,
) error {
	expected := make(map[string]Attachment, len(attachments))
	for _, attachment := range attachments {
		expected[filepath.Clean(attachment.StorageKey)] = attachment
		if err := verifyAttachment(ctx, root, attachment); err != nil {
			return err
		}
	}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if contextErr := ctx.Err(); contextErr != nil {
			return contextErr
		}
		if walkErr != nil {
			if errors.Is(walkErr, os.ErrNotExist) && len(expected) == 0 {
				return fs.SkipAll
			}
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		relative, relativeErr := filepath.Rel(root, path)
		if relativeErr != nil || !entry.Type().IsRegular() {
			return errors.New("staged Restore contains an invalid Attachment")
		}
		if _, ok := expected[relative]; !ok {
			return errors.New("staged Restore contains an unreferenced Attachment")
		}
		delete(expected, relative)
		return nil
	})
	if err != nil {
		return err
	}
	if len(expected) != 0 {
		return errors.New("staged Restore is missing an Attachment")
	}
	return nil
}

// RestoreJournalPath returns the path of the Restore journal for an absolute
// data directory. The journal exists while a Restore is prepared or applied.
func RestoreJournalPath(absoluteDataDir string) string {
	return absoluteDataDir + ".beamers-restore.json"
}

// RecoverRestore rolls back an interrupted cutover before an installation opens.
func RecoverRestore(dataDir string) error {
	absoluteDataDir, err := filepath.Abs(dataDir)
	if err != nil {
		return fmt.Errorf("resolve Restore recovery path: %w", err)
	}
	return recoverRestore(RestoreJournalPath(absoluteDataDir), restoreJournalHooks{})
}

func recoverRestore(journalPath string, hooks restoreJournalHooks) (returnErr error) {
	// Recovery acts on the journal as it is under exclusive access. No
	// journal, or a journal that another process finished and removed during
	// the wait, needs nothing. A lock failure is never read as absence.
	held, err := holdRestoreJournal(journalPath, hooks)
	if _, absent := errors.AsType[restoreJournalAbsentError](err); absent ||
		errors.Is(err, errRestoreJournalRemoved) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() {
		returnErr = errors.Join(returnErr, held.release())
	}()
	journal := held.journal
	if journal.Phase == restoreCommitted {
		return cleanupCommittedRestore(journal)
	}
	started, err := restoreCutoverStarted(journal)
	if err != nil {
		return err
	}
	if !started {
		return nil
	}
	return rollbackRestore(journal)
}

// QuarantineDamagedRestoreJournal preserves an unreadable journal outside its active path.
func QuarantineDamagedRestoreJournal(dataDir string) (_ string, returnErr error) {
	absoluteDataDir, err := filepath.Abs(dataDir)
	if err != nil {
		return "", fmt.Errorf("resolve Restore recovery path: %w", err)
	}
	releaseAccess, err := store.HoldExclusiveAccess(absoluteDataDir)
	if err != nil {
		return "", err
	}
	defer func() {
		returnErr = errors.Join(returnErr, releaseAccess())
	}()
	journalPath := absoluteDataDir + ".beamers-restore.json"
	if _, err = readRestoreJournal(journalPath); err == nil {
		return "", errors.New("Restore journal is valid; resume or recover it instead")
	} else if errors.Is(err, os.ErrNotExist) {
		return "", errors.New("Restore journal does not exist")
	}
	quarantine, err := os.MkdirTemp(
		filepath.Dir(absoluteDataDir),
		"."+filepath.Base(absoluteDataDir)+".beamers-damaged-journal-*",
	)
	if err != nil {
		return "", fmt.Errorf("reserve damaged Restore journal quarantine: %w", err)
	}
	preservedPath := filepath.Join(quarantine, "journal")
	if err = renameAndSync(journalPath, preservedPath); err != nil {
		return "", errors.Join(err, os.Remove(quarantine))
	}
	return preservedPath, nil
}

func validateCompatibility(manifest Manifest) error {
	current, err := store.CurrentSchemaVersion()
	if err != nil {
		return err
	}
	if current < manifest.MinimumReaderSchemaVersion ||
		current < manifest.MinimumWriterSchemaVersion ||
		current != manifest.SchemaVersion {
		return fmt.Errorf(
			"Restore schema %d requires reader %d and writer %d; executable supports schema %d",
			manifest.SchemaVersion,
			manifest.MinimumReaderSchemaVersion,
			manifest.MinimumWriterSchemaVersion,
			current,
		)
	}
	return nil
}

func rollbackRestore(journal restoreJournal) error {
	var rollbackErr error
	if err := restoreOriginal(
		journal.Plan.DataDir,
		journal.StagedData,
		journal.Plan.DataQuarantine,
		journal.Plan.ReplacesData,
	); err != nil {
		rollbackErr = errors.Join(rollbackErr, fmt.Errorf("roll back installation: %w", err))
	}
	if journal.ExternalAttachments {
		if err := restoreOriginal(
			journal.Plan.AttachmentsDir,
			journal.StagedAttachments,
			journal.Plan.AttachmentsQuarantine,
			journal.Plan.ReplacesAttachments,
		); err != nil {
			rollbackErr = errors.Join(
				rollbackErr,
				fmt.Errorf("roll back Attachment Store: %w", err),
			)
		}
	}
	if rollbackErr != nil {
		return rollbackErr
	}
	return cleanupRolledBackRestore(journal)
}

func restoreOriginal(destination, staging, quarantine string, replaced bool) error {
	quarantined, err := pathExists(quarantine)
	if err != nil {
		return err
	}
	destinationExists, err := pathExists(destination)
	if err != nil {
		return err
	}
	stagingExists, err := pathExists(staging)
	if err != nil {
		return err
	}
	if quarantined {
		if destinationExists {
			if stagingExists {
				return errors.New("both restored destination and staging exist")
			}
			if err := renameAndSync(destination, staging); err != nil {
				return err
			}
		}
		return renameAndSync(quarantine, destination)
	}
	if !replaced && destinationExists && !stagingExists {
		return renameAndSync(destination, staging)
	}
	return nil
}

func restoreCutoverStarted(journal restoreJournal) (bool, error) {
	if journal.Phase != restorePrepared {
		return true, nil
	}
	for _, path := range []string{
		journal.Plan.DataQuarantine,
		journal.Plan.AttachmentsQuarantine,
	} {
		exists, err := pathExists(path)
		if err != nil {
			return false, err
		}
		if exists {
			return true, nil
		}
	}
	stagedDataExists, err := pathExists(journal.StagedData)
	if err != nil {
		return false, err
	}
	if !stagedDataExists {
		return true, nil
	}
	if journal.ExternalAttachments {
		stagedAttachmentsExist, err := pathExists(journal.StagedAttachments)
		if err != nil {
			return false, err
		}
		if !stagedAttachmentsExist {
			return true, nil
		}
	}
	return false, nil
}

func cleanupCommittedRestore(journal restoreJournal) error {
	cleanupErr := os.RemoveAll(journal.StagingRoot)
	if journal.ExternalAttachments {
		cleanupErr = errors.Join(cleanupErr, os.RemoveAll(journal.StagedAttachments))
	}
	if cleanupErr != nil {
		return cleanupErr
	}
	return removeJournal(journal.Plan.JournalPath)
}

func cleanupRolledBackRestore(journal restoreJournal) error {
	cleanupErr := os.RemoveAll(journal.StagingRoot)
	if journal.ExternalAttachments {
		cleanupErr = errors.Join(cleanupErr, os.RemoveAll(journal.StagedAttachments))
	}
	if journal.DataQuarantineRoot != "" {
		cleanupErr = errors.Join(cleanupErr, os.RemoveAll(journal.DataQuarantineRoot))
	}
	if journal.AttachmentsQuarantineRoot != "" {
		cleanupErr = errors.Join(cleanupErr, os.RemoveAll(journal.AttachmentsQuarantineRoot))
	}
	if cleanupErr != nil {
		return cleanupErr
	}
	return removeJournal(journal.Plan.JournalPath)
}

// ErrRestorePreparedNotDurable reports that the Restore journal is in place
// and that a later step failed. The plan exists and is not removed, because
// another process can already act on it. Inspect the Restore, then apply or
// cancel it.
var ErrRestorePreparedNotDurable = errors.New(
	"Restore is prepared, but its journal is not confirmed on disk; inspect it, then apply or cancel it",
)

// createRestoreJournal publishes a complete, synced journal under its final
// name and never replaces an existing one. A reader therefore sees no journal
// or a whole one, and never one that is still being written. The Boolean
// reports that the journal has its final name, also when a later step failed.
func createRestoreJournal(path string, journal restoreJournal) (bool, error) {
	return publishRestoreJournal(path, journal, nil, syncDirectory)
}

// publishRestoreJournal is createRestoreJournal with its seams: beforePublish
// runs when the content is complete and the final name does not exist yet.
func publishRestoreJournal(
	path string,
	journal restoreJournal,
	beforePublish func(),
	syncParent func(string) error,
) (published bool, returnErr error) {
	temporary, err := os.CreateTemp(filepath.Dir(path), ".beamers-restore-journal-*")
	if err != nil {
		return false, fmt.Errorf("create Restore journal: %w", err)
	}
	temporaryPath := temporary.Name()
	defer func() {
		if published {
			return
		}
		if removeErr := os.Remove(temporaryPath); removeErr != nil {
			returnErr = errors.Join(returnErr, removeErr)
		}
	}()
	if err = json.NewEncoder(temporary).Encode(journal); err != nil {
		_ = temporary.Close()
		return false, fmt.Errorf("encode Restore journal: %w", err)
	}
	if err = temporary.Sync(); err != nil {
		_ = temporary.Close()
		return false, fmt.Errorf("sync Restore journal: %w", err)
	}
	if err = temporary.Close(); err != nil {
		return false, fmt.Errorf("close Restore journal: %w", err)
	}
	if beforePublish != nil {
		beforePublish()
	}
	if err = os.Link(temporaryPath, path); err != nil {
		return false, fmt.Errorf("create Restore journal: %w", err)
	}
	// The temporary name goes before the directory sync, so that one sync
	// makes both the journal and the removal durable.
	if err = os.Remove(temporaryPath); err != nil {
		return true, fmt.Errorf("remove Restore journal temporary file: %w", err)
	}
	if err = syncParent(filepath.Dir(path)); err != nil {
		return true, fmt.Errorf("sync Restore journal directory: %w", err)
	}
	return true, nil
}

func updateRestoreJournal(path string, journal restoreJournal) (returnErr error) {
	temporary, err := os.CreateTemp(filepath.Dir(path), ".beamers-restore-journal-*")
	if err != nil {
		return fmt.Errorf("create Restore journal update: %w", err)
	}
	temporaryPath := temporary.Name()
	defer func() {
		if removeErr := os.Remove(temporaryPath); removeErr != nil &&
			!errors.Is(removeErr, os.ErrNotExist) {
			returnErr = errors.Join(returnErr, removeErr)
		}
	}()
	if err = temporary.Chmod(0o600); err != nil {
		_ = temporary.Close()
		return fmt.Errorf("secure Restore journal update: %w", err)
	}
	if err = json.NewEncoder(temporary).Encode(journal); err != nil {
		_ = temporary.Close()
		return fmt.Errorf("encode Restore journal update: %w", err)
	}
	if err = temporary.Sync(); err != nil {
		_ = temporary.Close()
		return fmt.Errorf("sync Restore journal update: %w", err)
	}
	if err = temporary.Close(); err != nil {
		return fmt.Errorf("close Restore journal update: %w", err)
	}
	if err = os.Rename(temporaryPath, path); err != nil {
		return fmt.Errorf("install Restore journal update: %w", err)
	}
	return syncDirectory(filepath.Dir(path))
}

func readRestoreJournal(path string) (restoreJournal, error) {
	file, err := os.Open(path) //nolint:gosec // Host-authorized adjacent journal path.
	if err != nil {
		return restoreJournal{}, err
	}
	defer func() {
		_ = file.Close()
	}()
	var journal restoreJournal
	decoder := json.NewDecoder(file)
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(&journal); err != nil {
		return restoreJournal{}, fmt.Errorf("decode Restore journal: %w", err)
	}
	if trailingErr := decoder.Decode(&struct{}{}); !errors.Is(trailingErr, io.EOF) {
		return restoreJournal{}, errors.New("Restore journal contains trailing content")
	}
	if journal.Version != restoreJournalVersion ||
		journal.Plan.JournalPath != path ||
		journal.Plan.DataDir == "" ||
		journal.StagingRoot == "" ||
		journal.StagedData == "" {
		return restoreJournal{}, errors.New("Restore journal is invalid")
	}
	return journal, nil
}

func removeJournal(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove Restore journal: %w", err)
	}
	return syncDirectory(filepath.Dir(path))
}

func renameAndSync(source, destination string) error {
	if err := os.Rename(source, destination); err != nil {
		return err
	}
	if err := syncDirectory(filepath.Dir(source)); err != nil {
		return err
	}
	if filepath.Dir(destination) != filepath.Dir(source) {
		return syncDirectory(filepath.Dir(destination))
	}
	return nil
}

func createInstallationMarker(dataDir string) error {
	marker, err := os.OpenFile( //nolint:gosec // Process-owned staged installation path.
		filepath.Join(dataDir, ".beamers.lock"),
		os.O_CREATE|os.O_EXCL|os.O_WRONLY,
		0o600,
	)
	if err != nil {
		return errors.New("create restored installation marker")
	}
	if err = marker.Sync(); err != nil {
		_ = marker.Close()
		return errors.New("sync restored installation marker")
	}
	if err = marker.Close(); err != nil {
		return errors.New("close restored installation marker")
	}
	return nil
}

func syncTreeDirectories(root string) error {
	directories := make([]string, 0)
	if err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			directories = append(directories, path)
		}
		return nil
	}); err != nil {
		return fmt.Errorf("inspect Restore staging: %w", err)
	}
	slices.Reverse(directories)
	for _, directory := range directories {
		if err := syncDirectory(directory); err != nil {
			return err
		}
	}
	return nil
}

func syncDirectory(path string) error {
	directory, err := os.Open(path) //nolint:gosec // Process-owned Restore path.
	if err != nil {
		return fmt.Errorf("open Restore directory for sync: %w", err)
	}
	return errors.Join(directory.Sync(), directory.Close())
}

func pathExists(path string) (bool, error) {
	if path == "" {
		return false, nil
	}
	_, err := os.Stat(path)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}

func pathsOverlap(first, second string) bool {
	for _, pair := range [][2]string{{first, second}, {second, first}} {
		relative, err := filepath.Rel(pair[0], pair[1])
		if err == nil && relative != "." &&
			relative != ".." &&
			!strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			return true
		}
		if err == nil && relative == "." {
			return true
		}
	}
	return false
}

// keepHostAuthority copies the local certificate authority of this host into
// the staged data directory (ADR 0065). The authority belongs to the host and
// a Backup does not contain it, so a Restore keeps it: each device that
// trusts the authority keeps its trust. It copies and does not move, so a
// rollback finds the current installation complete.
func keepHostAuthority(dataDir, stagedData string) error {
	source := filepath.Join(dataDir, localtls.DirectoryName)
	destination := filepath.Join(stagedData, localtls.DirectoryName)
	// An earlier apply that stopped here can leave a partial copy.
	if err := os.RemoveAll(destination); err != nil {
		return fmt.Errorf("clear staged local certificate authority: %w", err)
	}
	info, err := os.Lstat(source)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect local certificate authority: %w", err)
	}
	if !info.IsDir() {
		return errors.New("local certificate authority path is not a directory")
	}
	// A directory with neither file holds no authority, as a missing
	// directory does. The next start makes one.
	_, certificateErr := os.Lstat(filepath.Join(source, localtls.AuthorityCertificateFile))
	_, keyErr := os.Lstat(filepath.Join(source, localtls.AuthorityKeyFile))
	if errors.Is(certificateErr, os.ErrNotExist) && errors.Is(keyErr, os.ErrNotExist) {
		return nil
	}
	if err = os.Mkdir(destination, 0o700); err != nil {
		return fmt.Errorf("create staged local certificate authority: %w", err)
	}
	// The key is private whatever mode its source has.
	for name, mode := range map[string]os.FileMode{
		localtls.AuthorityCertificateFile: 0o644,
		localtls.AuthorityKeyFile:         0o600,
	} {
		path := filepath.Join(source, name)
		found, statErr := os.Lstat(path)
		// One file without the other shows that the host lost a part of
		// its authority. A copy would hide that.
		if errors.Is(statErr, os.ErrNotExist) {
			return fmt.Errorf(
				"%w: this host has no %s; put the missing files back, "+
					"or delete the %s directory to get a new authority",
				localtls.ErrAuthorityIncomplete, name, localtls.DirectoryName,
			)
		}
		// The service writes only regular files there. Do not follow a link.
		if statErr != nil || !found.Mode().IsRegular() {
			return errors.Join(statErr, fmt.Errorf("local certificate authority file %s is not a regular file", name))
		}
		if err = copyPrivateFile(path, filepath.Join(destination, name), mode); err != nil {
			return fmt.Errorf("keep local certificate authority file %s: %w", name, err)
		}
	}
	if err = syncDirectory(destination); err != nil {
		return fmt.Errorf("sync staged local certificate authority: %w", err)
	}
	return syncDirectory(stagedData)
}

// copyPrivateFile copies a small file. The copy has no permission bit that
// is outside limit or that the source does not have.
func copyPrivateFile(source, destination string, limit os.FileMode) error {
	content, err := os.ReadFile(source) //nolint:gosec // A file of the data directory that this process owns.
	if err != nil {
		return err
	}
	info, err := os.Stat(source)
	if err != nil {
		return err
	}
	mode := info.Mode().Perm() & limit
	//nolint:gosec // The staged path is reserved by this Restore.
	file, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err = file.Write(content); err == nil {
		err = file.Chmod(mode)
	}
	if err == nil {
		err = file.Sync()
	}
	return errors.Join(err, file.Close())
}
