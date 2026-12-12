package backup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dotwaffle/beamers/internal/store"
	"github.com/dotwaffle/beamers/internal/systemactor"
)

// preparedRestoreFixture is a target installation with an old Attachment and
// the input that prepares a replacing Restore onto it.
type preparedRestoreFixture struct {
	input         RestoreInput
	oldAttachment string
}

func newPreparedRestoreFixture(ctx context.Context, t *testing.T) preparedRestoreFixture {
	t.Helper()
	sourceDataDir := filepath.Join(t.TempDir(), "source")
	if err := store.Initialize(ctx, sourceDataDir); err != nil {
		t.Fatalf("initialize source installation: %v", err)
	}
	sourceAttachmentsDir := filepath.Join(t.TempDir(), "source-attachments")
	if err := os.Mkdir(sourceAttachmentsDir, 0o700); err != nil {
		t.Fatalf("create source Attachment Store: %v", err)
	}
	archivePath := filepath.Join(t.TempDir(), "backup.zip")
	if _, _, err := Create(ctx, CreateInput{
		DataDir:        sourceDataDir,
		AttachmentsDir: sourceAttachmentsDir,
		OutputPath:     archivePath,
		Mode:           Sanitized,
		Configuration:  testConfiguration(t, sourceDataDir, sourceAttachmentsDir),
	}); err != nil {
		t.Fatalf("create Backup: %v", err)
	}
	targetDataDir := filepath.Join(t.TempDir(), "target")
	if err := store.Initialize(ctx, targetDataDir); err != nil {
		t.Fatalf("initialize target installation: %v", err)
	}
	targetAttachmentsDir := filepath.Join(t.TempDir(), "target-attachments")
	if err := os.Mkdir(targetAttachmentsDir, 0o700); err != nil {
		t.Fatalf("create target Attachment Store: %v", err)
	}
	oldAttachment := filepath.Join(targetAttachmentsDir, "old")
	if err := os.WriteFile(oldAttachment, []byte("old attachment"), 0o600); err != nil {
		t.Fatalf("write old Attachment: %v", err)
	}
	return preparedRestoreFixture{
		input: RestoreInput{
			InputPath:      archivePath,
			DataDir:        targetDataDir,
			AttachmentsDir: targetAttachmentsDir,
			Replace:        true,
			Configuration:  testConfiguration(t, targetDataDir, targetAttachmentsDir),
		},
		oldAttachment: oldAttachment,
	}
}

func (fixture preparedRestoreFixture) prepare(ctx context.Context, t *testing.T) RestorePlan {
	t.Helper()
	plan, err := PrepareRestore(ctx, fixture.input)
	if err != nil {
		t.Fatalf("prepare Restore: %v", err)
	}
	return plan
}

// replacePlanWithOtherRoots is replacePlan with a second plan that names
// another Attachment Store, so the journal names other roots to lock.
func (fixture preparedRestoreFixture) replacePlanWithOtherRoots(
	ctx context.Context,
	t *testing.T,
	plan RestorePlan,
) RestorePlan {
	t.Helper()
	if err := CancelPreparedRestore(ctx, plan.JournalPath); err != nil {
		t.Fatalf("cancel first plan: %v", err)
	}
	otherAttachmentsDir := filepath.Join(t.TempDir(), "other-attachments")
	if err := os.Mkdir(otherAttachmentsDir, 0o700); err != nil {
		t.Fatalf("create other Attachment Store: %v", err)
	}
	input := fixture.input
	input.AttachmentsDir = otherAttachmentsDir
	input.Configuration = testConfiguration(t, input.DataDir, otherAttachmentsDir)
	second, err := PrepareRestore(ctx, input)
	if err != nil {
		t.Fatalf("prepare Restore with other roots: %v", err)
	}
	return second
}

// once returns a hook that runs action the first time only. The helper under
// test calls its hook again when it starts over.
func once(action func()) func() {
	done := false
	return func() {
		if done {
			return
		}
		done = true
		action()
	}
}

// replacePlan cancels the prepared plan and prepares another at the same
// journal path, as a second process can do while the first one waits.
func (fixture preparedRestoreFixture) replacePlan(
	ctx context.Context,
	t *testing.T,
	plan RestorePlan,
) RestorePlan {
	t.Helper()
	if err := CancelPreparedRestore(ctx, plan.JournalPath); err != nil {
		t.Fatalf("cancel first plan: %v", err)
	}
	return fixture.prepare(ctx, t)
}

func requirePreparedPlan(ctx context.Context, t *testing.T, want RestorePlan) {
	t.Helper()
	// A refused command must not keep its locks.
	release, holdErr := store.HoldExclusiveAccess(want.DataDir, want.AttachmentsDir)
	if holdErr != nil {
		t.Fatalf("roots stay locked after the command: %v", holdErr)
	}
	if releaseErr := release(); releaseErr != nil {
		t.Fatalf("release roots: %v", releaseErr)
	}
	journal, err := readRestoreJournal(want.JournalPath)
	if err != nil {
		t.Fatalf("read Restore journal: %v", err)
	}
	if journal.Phase != restorePrepared || journal.Plan.DataQuarantine != want.DataQuarantine {
		t.Fatalf("journal = phase %q, quarantine %q; want the second prepared plan",
			journal.Phase, journal.Plan.DataQuarantine)
	}
	if _, present, err := InspectPreparedRestore(ctx, want.JournalPath); err != nil || !present {
		t.Fatalf("second plan is not intact: present %t, %v", present, err)
	}
}

func TestRecoveryKeepsARestoreCommittedDuringItsWait(t *testing.T) {
	ctx := systemactor.NewContext(t.Context(), systemactor.HostMaintenance)
	fixture := newPreparedRestoreFixture(ctx, t)
	plan := fixture.prepare(ctx, t)

	// While recovery waits for access, another process applies the plan,
	// records the commit, and stops before it cleans up.
	commitElsewhere := func() {
		stopped := errors.New("stopped before cleanup")
		if _, err := applyRestore(ctx, plan.JournalPath, func(phase restorePhase) error {
			if phase == restoreDataInstalled {
				return stopped
			}
			return nil
		}); !errors.Is(err, stopped) {
			t.Fatalf("apply elsewhere: %v", err)
		}
		journal, err := readRestoreJournal(plan.JournalPath)
		if err != nil {
			t.Fatalf("read journal after apply: %v", err)
		}
		journal.Phase = restoreCommitted
		if err = updateRestoreJournal(plan.JournalPath, journal); err != nil {
			t.Fatalf("record commit: %v", err)
		}
	}
	if err := recoverRestore(plan.JournalPath, restoreJournalHooks{beforeAccess: commitElsewhere}); err != nil {
		t.Fatalf("recover Restore: %v", err)
	}
	if _, err := os.Stat(fixture.oldAttachment); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("recovery rolled back a committed Restore: old Attachment stat = %v", err)
	}
	if _, err := os.Stat(plan.JournalPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("committed journal remains: %v", err)
	}
	if _, err := os.Stat(plan.DataQuarantine); err != nil {
		t.Fatalf("set-aside installation of the committed Restore is gone: %v", err)
	}
}

func TestRecoveryLeavesAPlanPreparedDuringItsWait(t *testing.T) {
	ctx := systemactor.NewContext(t.Context(), systemactor.HostMaintenance)
	fixture := newPreparedRestoreFixture(ctx, t)
	plan := fixture.prepare(ctx, t)
	var second RestorePlan
	if err := recoverRestore(plan.JournalPath, restoreJournalHooks{beforeAccess: func() {
		second = fixture.replacePlan(ctx, t, plan)
	}}); err != nil {
		t.Fatalf("recover Restore: %v", err)
	}
	requirePreparedPlan(ctx, t, second)
	if _, err := os.Stat(fixture.oldAttachment); err != nil {
		t.Fatalf("recovery changed the installation: %v", err)
	}
}

func TestRecoveryAcceptsAJournalRemovedDuringItsWait(t *testing.T) {
	ctx := systemactor.NewContext(t.Context(), systemactor.HostMaintenance)
	fixture := newPreparedRestoreFixture(ctx, t)
	plan := fixture.prepare(ctx, t)
	if err := recoverRestore(plan.JournalPath, restoreJournalHooks{beforeAccess: func() {
		if err := CancelPreparedRestore(ctx, plan.JournalPath); err != nil {
			t.Fatalf("cancel plan: %v", err)
		}
	}}); err != nil {
		t.Fatalf("recover Restore: %v", err)
	}
}

func TestCancelRefusesAPlanReplacedDuringItsWait(t *testing.T) {
	ctx := systemactor.NewContext(t.Context(), systemactor.HostMaintenance)
	fixture := newPreparedRestoreFixture(ctx, t)
	plan := fixture.prepare(ctx, t)
	var second RestorePlan
	err := cancelPreparedRestore(ctx, plan.JournalPath, restoreJournalHooks{beforeAccess: func() {
		second = fixture.replacePlan(ctx, t, plan)
	}})
	if !errors.Is(err, ErrRestoreJournalChanged) {
		t.Fatalf("cancel error = %v, want ErrRestoreJournalChanged", err)
	}
	requirePreparedPlan(ctx, t, second)
}

func TestApplyRefusesAPlanReplacedDuringItsWait(t *testing.T) {
	ctx := systemactor.NewContext(t.Context(), systemactor.HostMaintenance)
	fixture := newPreparedRestoreFixture(ctx, t)
	plan := fixture.prepare(ctx, t)
	var second RestorePlan
	_, err := applyHeldRestore(ctx, plan.JournalPath, heldApply{
		hooks: restoreJournalHooks{beforeAccess: func() {
			second = fixture.replacePlan(ctx, t, plan)
		}},
	})
	if !errors.Is(err, ErrRestoreJournalChanged) {
		t.Fatalf("apply error = %v, want ErrRestoreJournalChanged", err)
	}
	requirePreparedPlan(ctx, t, second)
	if _, statErr := os.Stat(fixture.oldAttachment); statErr != nil {
		t.Fatalf("refused apply changed the installation: %v", statErr)
	}
}

func TestApplyRefusesACutoverStartedDuringItsWait(t *testing.T) {
	ctx := systemactor.NewContext(t.Context(), systemactor.HostMaintenance)
	fixture := newPreparedRestoreFixture(ctx, t)
	plan := fixture.prepare(ctx, t)
	stopped := errors.New("stopped mid cutover")
	_, err := applyHeldRestore(ctx, plan.JournalPath, heldApply{hooks: restoreJournalHooks{beforeAccess: func() {
		if _, applyErr := applyRestore(ctx, plan.JournalPath, func(phase restorePhase) error {
			if phase == restoreDataQuarantined {
				return stopped
			}
			return nil
		}); !errors.Is(applyErr, stopped) {
			t.Fatalf("apply elsewhere: %v", applyErr)
		}
	}}})
	if !errors.Is(err, ErrRestoreJournalChanged) {
		t.Fatalf("apply error = %v, want ErrRestoreJournalChanged", err)
	}
	journal, readErr := readRestoreJournal(plan.JournalPath)
	if readErr != nil || journal.Phase != restoreDataQuarantined {
		t.Fatalf("journal after refused apply = %q, %v", journal.Phase, readErr)
	}
}

func TestCommandsRefuseAPlanReplacedWithOtherRootsDuringTheirWait(t *testing.T) {
	ctx := systemactor.NewContext(t.Context(), systemactor.HostMaintenance)
	for name, run := range map[string]func(string, restoreJournalHooks) error{
		"apply": func(journalPath string, hooks restoreJournalHooks) error {
			_, err := applyHeldRestore(ctx, journalPath, heldApply{hooks: hooks})
			return err
		},
		"cancel": func(journalPath string, hooks restoreJournalHooks) error {
			return cancelPreparedRestore(ctx, journalPath, hooks)
		},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newPreparedRestoreFixture(ctx, t)
			plan := fixture.prepare(ctx, t)
			var second RestorePlan
			err := run(plan.JournalPath, restoreJournalHooks{beforeAccess: once(func() {
				second = fixture.replacePlanWithOtherRoots(ctx, t, plan)
			})})
			if !errors.Is(err, ErrRestoreJournalChanged) {
				t.Fatalf("error = %v, want ErrRestoreJournalChanged", err)
			}
			requirePreparedPlan(ctx, t, second)
			if _, statErr := os.Stat(fixture.oldAttachment); statErr != nil {
				t.Fatalf("refused command changed the installation: %v", statErr)
			}
		})
	}
}

func TestRecoveryLocksTheRootsOfAPlanPreparedDuringItsWait(t *testing.T) {
	ctx := systemactor.NewContext(t.Context(), systemactor.HostMaintenance)
	fixture := newPreparedRestoreFixture(ctx, t)
	plan := fixture.prepare(ctx, t)
	var second RestorePlan
	var releaseOther func() error
	err := recoverRestore(plan.JournalPath, restoreJournalHooks{beforeAccess: once(func() {
		second = fixture.replacePlanWithOtherRoots(ctx, t, plan)
		// Another process uses the Attachment Store that only the second
		// plan names. Recovery must find that root in use.
		var holdErr error
		releaseOther, holdErr = store.HoldExclusiveAccess(second.AttachmentsDir)
		if holdErr != nil {
			t.Fatalf("hold other Attachment Store: %v", holdErr)
		}
	})})
	if !errors.Is(err, store.ErrInstallationInUse) {
		t.Fatalf("recovery error = %v, want ErrInstallationInUse for the new root", err)
	}
	if err = releaseOther(); err != nil {
		t.Fatalf("release other Attachment Store: %v", err)
	}
	if err = recoverRestore(plan.JournalPath, restoreJournalHooks{}); err != nil {
		t.Fatalf("recover Restore: %v", err)
	}
	requirePreparedPlan(ctx, t, second)
}

func TestCommandsReportAJournalRemovedDuringTheirWait(t *testing.T) {
	ctx := systemactor.NewContext(t.Context(), systemactor.HostMaintenance)
	for name, run := range map[string]func(string, restoreJournalHooks) error{
		"apply": func(journalPath string, hooks restoreJournalHooks) error {
			_, err := applyHeldRestore(ctx, journalPath, heldApply{hooks: hooks})
			return err
		},
		"cancel": func(journalPath string, hooks restoreJournalHooks) error {
			return cancelPreparedRestore(ctx, journalPath, hooks)
		},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newPreparedRestoreFixture(ctx, t)
			plan := fixture.prepare(ctx, t)
			err := run(plan.JournalPath, restoreJournalHooks{beforeAccess: func() {
				if cancelErr := CancelPreparedRestore(ctx, plan.JournalPath); cancelErr != nil {
					t.Fatalf("cancel plan: %v", cancelErr)
				}
			}})
			if !errors.Is(err, ErrRestoreJournalChanged) {
				t.Fatalf("error = %v, want ErrRestoreJournalChanged", err)
			}
		})
	}
	// With no journal from the start, the commands keep the plain error.
	missing := filepath.Join(t.TempDir(), "data.beamers-restore.json")
	if err := CancelPreparedRestore(ctx, missing); !errors.Is(err, os.ErrNotExist) ||
		errors.Is(err, ErrRestoreJournalChanged) {
		t.Fatalf("cancel without a journal = %v, want a not-exist error", err)
	}
}

func TestRecoveryAcceptsAnInstallationWithoutAJournal(t *testing.T) {
	if err := RecoverRestore(filepath.Join(t.TempDir(), "data")); err != nil {
		t.Fatalf("recover without a journal: %v", err)
	}
}

func TestRecoveryReportsALockItCannotTake(t *testing.T) {
	ctx := systemactor.NewContext(t.Context(), systemactor.HostMaintenance)
	fixture := newPreparedRestoreFixture(ctx, t)
	plan := fixture.prepare(ctx, t)
	// The lock marker of a root lies beside the root. Without the parent
	// directory the lock fails with a not-exist error, while the journal is
	// present. Recovery must not read that as "no journal".
	err := recoverRestore(plan.JournalPath, restoreJournalHooks{beforeAccess: func() {
		if removeErr := os.RemoveAll(filepath.Dir(plan.AttachmentsDir)); removeErr != nil {
			t.Fatalf("remove parent of the Attachment Store: %v", removeErr)
		}
	}})
	if err == nil {
		t.Fatal("recovery reported success without the lock of a journal root")
	}
	if _, statErr := os.Stat(plan.JournalPath); statErr != nil {
		t.Fatalf("journal after failed recovery: %v", statErr)
	}
}

func TestTheJournalThatCountsIsReadUnderExclusiveAccess(t *testing.T) {
	ctx := systemactor.NewContext(t.Context(), systemactor.HostMaintenance)
	fixture := newPreparedRestoreFixture(ctx, t)
	plan := fixture.prepare(ctx, t)
	// The hook runs with the lock held. It proves the lock, then changes the
	// journal. The command must see that change, so its read comes later.
	err := cancelPreparedRestore(ctx, plan.JournalPath, restoreJournalHooks{underAccess: func() {
		if _, holdErr := store.HoldExclusiveAccess(plan.DataDir); !errors.Is(
			holdErr, store.ErrInstallationInUse,
		) {
			t.Fatalf("second hold = %v, want ErrInstallationInUse", holdErr)
		}
		journal, readErr := readRestoreJournal(plan.JournalPath)
		if readErr != nil {
			t.Fatalf("read journal: %v", readErr)
		}
		journal.Phase = restoreDataQuarantined
		if updateErr := updateRestoreJournal(plan.JournalPath, journal); updateErr != nil {
			t.Fatalf("advance journal: %v", updateErr)
		}
	}})
	if !errors.Is(err, ErrRestoreJournalChanged) {
		t.Fatalf("cancel error = %v, want ErrRestoreJournalChanged", err)
	}
	if _, statErr := os.Stat(plan.JournalPath); statErr != nil {
		t.Fatalf("cancel removed a journal it read before the lock: %v", statErr)
	}
}

func TestApplyRefusesAPlanOtherThanTheOneItsCallerPrepared(t *testing.T) {
	ctx := systemactor.NewContext(t.Context(), systemactor.HostMaintenance)
	fixture := newPreparedRestoreFixture(ctx, t)
	plan := fixture.prepare(ctx, t)
	// The one-shot Restore prepared a plan, and another process replaced it
	// before the apply read the journal for the first time.
	second := fixture.replacePlan(ctx, t, plan)
	_, err := applyHeldRestore(ctx, plan.JournalPath, heldApply{expected: &plan})
	if !errors.Is(err, ErrRestoreJournalChanged) {
		t.Fatalf("apply error = %v, want ErrRestoreJournalChanged", err)
	}
	requirePreparedPlan(ctx, t, second)
	otherArchive := second
	otherArchive.Manifest.DatabaseSHA256 = strings.Repeat("0", 64)
	if _, err = applyHeldRestore(
		ctx, plan.JournalPath, heldApply{expected: &otherArchive},
	); !errors.Is(err, ErrRestoreJournalChanged) {
		t.Fatalf("apply with another archive expected = %v, want ErrRestoreJournalChanged", err)
	}
	if _, err = applyHeldRestore(ctx, plan.JournalPath, heldApply{expected: &second}); err != nil {
		t.Fatalf("apply the expected plan: %v", err)
	}
}

func TestCancelRefusesAnEqualPlanPreparedAgainDuringItsWait(t *testing.T) {
	ctx := systemactor.NewContext(t.Context(), systemactor.HostMaintenance)
	fixture := newPreparedRestoreFixture(ctx, t)
	// A Restore onto absent destinations reserves nothing with a random name
	// in the plan, so two preparations give equal plans. Only the staging
	// differs, and the command must still see that the journal is another one.
	input := fixture.input
	input.Replace = false
	input.DataDir = filepath.Join(t.TempDir(), "absent")
	input.AttachmentsDir = filepath.Join(t.TempDir(), "absent-attachments")
	input.Configuration = testConfiguration(t, input.DataDir, input.AttachmentsDir)
	plan, err := PrepareRestore(ctx, input)
	if err != nil {
		t.Fatalf("prepare Restore: %v", err)
	}
	var second RestorePlan
	err = cancelPreparedRestore(ctx, plan.JournalPath, restoreJournalHooks{beforeAccess: func() {
		if cancelErr := CancelPreparedRestore(ctx, plan.JournalPath); cancelErr != nil {
			t.Fatalf("cancel first plan: %v", cancelErr)
		}
		var prepareErr error
		if second, prepareErr = PrepareRestore(ctx, input); prepareErr != nil {
			t.Fatalf("prepare again: %v", prepareErr)
		}
	}})
	if !sameRestorePlan(plan, second) {
		t.Fatal("fixture error: the two plans differ, so the test proves nothing")
	}
	if !errors.Is(err, ErrRestoreJournalChanged) {
		t.Fatalf("cancel error = %v, want ErrRestoreJournalChanged", err)
	}
	requirePreparedPlan(ctx, t, second)
}

func TestApplyAcceptsItsOwnPlanAsTheJournalStoresIt(t *testing.T) {
	ctx := systemactor.NewContext(t.Context(), systemactor.HostMaintenance)
	fixture := newPreparedRestoreFixture(ctx, t)
	plan := fixture.prepare(ctx, t)
	// The prepared plan can hold an empty list where the journal reads nil.
	expected := plan
	expected.UnknownSchemaElements = []string{}
	if _, err := applyHeldRestore(ctx, plan.JournalPath, heldApply{expected: &expected}); err != nil {
		t.Fatalf("apply the plan of the command itself: %v", err)
	}
}

func TestPrepareKeepsWhatAPublishedJournalNames(t *testing.T) {
	ctx := systemactor.NewContext(t.Context(), systemactor.HostMaintenance)
	fixture := newPreparedRestoreFixture(ctx, t)
	failed := errors.New("directory sync failed")
	var published restoreJournal
	_, err := prepareRestore(ctx, fixture.input, func(path string, journal restoreJournal) (bool, error) {
		published = journal
		return publishRestoreJournal(path, journal, nil, func(string) error { return failed })
	})
	if !errors.Is(err, ErrRestorePreparedNotDurable) || !errors.Is(err, failed) {
		t.Fatalf("prepare error = %v, want ErrRestorePreparedNotDurable with the cause", err)
	}
	// The journal is visible, so another process can already act on it.
	for _, path := range []string{
		published.Plan.JournalPath,
		published.StagingRoot,
		published.StagedAttachments,
		published.DataQuarantineRoot,
		published.AttachmentsQuarantineRoot,
	} {
		if _, statErr := os.Stat(path); statErr != nil {
			t.Fatalf("prepare removed %q of a published journal: %v", path, statErr)
		}
	}
	if err = CancelPreparedRestore(ctx, published.Plan.JournalPath); err != nil {
		t.Fatalf("cancel the published plan: %v", err)
	}
}

func TestPrepareCleansUpWhenTheJournalIsNotPublished(t *testing.T) {
	ctx := systemactor.NewContext(t.Context(), systemactor.HostMaintenance)
	fixture := newPreparedRestoreFixture(ctx, t)
	failed := errors.New("no journal")
	var unpublished restoreJournal
	_, err := prepareRestore(ctx, fixture.input, func(_ string, journal restoreJournal) (bool, error) {
		unpublished = journal
		return false, failed
	})
	if !errors.Is(err, failed) || errors.Is(err, ErrRestorePreparedNotDurable) {
		t.Fatalf("prepare error = %v, want the plain cause", err)
	}
	for _, path := range []string{
		unpublished.StagingRoot,
		unpublished.StagedAttachments,
		unpublished.DataQuarantineRoot,
		unpublished.AttachmentsQuarantineRoot,
	} {
		if _, statErr := os.Stat(path); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("prepare left %q without a journal: %v", path, statErr)
		}
	}
}

func TestCreateRestoreJournalPublishesWholeAndNeverReplaces(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "data.beamers-restore.json")
	first := restoreJournal{Version: restoreJournalVersion, StagingRoot: "first"}
	sawNoJournal := false
	published, err := publishRestoreJournal(path, first, func() {
		// The content is complete here, and no reader can see it yet.
		_, statErr := os.Stat(path)
		sawNoJournal = errors.Is(statErr, os.ErrNotExist)
	}, syncDirectory)
	if err != nil || !published {
		t.Fatalf("create journal = %t, %v", published, err)
	}
	if !sawNoJournal {
		t.Fatal("the journal had its final name before its content was complete")
	}
	second := first
	second.StagingRoot = "second"
	if published, err = createRestoreJournal(path, second); !errors.Is(err, os.ErrExist) || published {
		t.Fatalf("second create = %t, %v, want an exists error", published, err)
	}
	content, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(content), `"first"`) {
		t.Fatalf("journal after refused create = %q, %v", content, err)
	}
	entries, err := os.ReadDir(directory)
	if err != nil || len(entries) != 1 {
		t.Fatalf("directory holds %d entries, %v; want only the journal", len(entries), err)
	}
}

func TestAPublishedJournalReportsALaterFailure(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "data.beamers-restore.json")
	failed := errors.New("directory sync failed")
	published, err := publishRestoreJournal(
		path,
		restoreJournal{Version: restoreJournalVersion},
		nil,
		func(string) error { return failed },
	)
	if !published || !errors.Is(err, failed) {
		t.Fatalf("publish = %t, %v, want published with the sync error", published, err)
	}
	entries, readErr := os.ReadDir(directory)
	if readErr != nil || len(entries) != 1 || entries[0].Name() != filepath.Base(path) {
		t.Fatalf("directory after a failed sync = %v, %v; want only the journal", entries, readErr)
	}
}

// rewriteAsEarlierJournal turns a prepared journal into the journal that the
// previous build writes: journal version 1, a format 2 manifest with a
// configuration of version 1 that records replication, and a plan without
// the authority fields.
func rewriteAsEarlierJournal(t *testing.T, journalPath string) {
	t.Helper()
	content, err := os.ReadFile(journalPath)
	if err != nil {
		t.Fatalf("read journal: %v", err)
	}
	var journal map[string]json.RawMessage
	if err = json.Unmarshal(content, &journal); err != nil {
		t.Fatalf("decode journal: %v", err)
	}
	var plan map[string]json.RawMessage
	if err = json.Unmarshal(journal["plan"], &plan); err != nil {
		t.Fatalf("decode plan: %v", err)
	}
	var manifest map[string]json.RawMessage
	if err = json.Unmarshal(plan["manifest"], &manifest); err != nil {
		t.Fatalf("decode manifest: %v", err)
	}
	var configuration map[string]json.RawMessage
	if err = json.Unmarshal(manifest["configuration"], &configuration); err != nil {
		t.Fatalf("decode configuration: %v", err)
	}
	for _, key := range []string{"tls_self_signed", "backup_interval", "backup_sanitized", "backup_keep_last", "backup_keep_days"} {
		delete(configuration, key)
	}
	configuration["version"] = json.RawMessage("1")
	configuration["replication_enabled"] = json.RawMessage("true")
	configuration["replica_url"] = json.RawMessage(`"file:///var/lib/beamers-replica"`)
	manifest["format_version"] = json.RawMessage("2")
	manifest["configuration"] = mustJSON(t, configuration)
	plan["manifest"] = mustJSON(t, manifest)
	delete(plan, "authority_source")
	delete(plan, "host_authority_sha256")
	journal["plan"] = mustJSON(t, plan)
	journal["version"] = json.RawMessage("1")
	if err = os.WriteFile(journalPath, append(mustJSON(t, journal), '\n'), 0o600); err != nil {
		t.Fatalf("write earlier journal: %v", err)
	}
}

func mustJSON(t *testing.T, value any) json.RawMessage {
	t.Helper()
	content, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("encode JSON: %v", err)
	}
	return content
}

func TestAJournalOfThePreviousBuildCanBeRecoveredAndCanceledButNotApplied(t *testing.T) {
	ctx := systemactor.NewContext(t.Context(), systemactor.HostMaintenance)
	fixture := newPreparedRestoreFixture(ctx, t)
	plan := fixture.prepare(ctx, t)
	rewriteAsEarlierJournal(t, plan.JournalPath)

	if _, present, err := InspectPreparedRestore(ctx, plan.JournalPath); !present ||
		!errors.Is(err, ErrRestorePreparedByEarlierVersion) {
		t.Fatalf("inspect earlier journal = %t, %v", present, err)
	}
	if err := RecoverRestore(plan.DataDir); err != nil {
		t.Fatalf("recover with an earlier prepared journal: %v", err)
	}
	_, err := ApplyRestore(ctx, plan.JournalPath)
	unsupported, ok := errors.AsType[*UnsupportedArchiveVersionError](err)
	if !errors.Is(err, ErrUnsupportedArchiveVersion) || !ok || unsupported.Found != 2 {
		t.Fatalf("apply earlier journal error = %v; want the unsupported format 2", err)
	}
	if _, statErr := os.Stat(fixture.oldAttachment); statErr != nil {
		t.Fatalf("the refused apply moved the installation: %v", statErr)
	}
	if err = CancelPreparedRestore(ctx, plan.JournalPath); err != nil {
		t.Fatalf("cancel earlier journal: %v", err)
	}
	if _, statErr := os.Stat(plan.JournalPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("canceled earlier journal remains: %v", statErr)
	}
	staging, globErr := filepath.Glob(filepath.Join(filepath.Dir(plan.DataDir), ".target.beamers-*"))
	if globErr != nil || len(staging) != 0 {
		t.Fatalf("canceled earlier Restore leaves %v, %v", staging, globErr)
	}
	// A new preview works after the cancel.
	fixture.prepare(ctx, t)
}

func TestCancelOfAnEarlierJournalRefusesALinkedStagingRoot(t *testing.T) {
	ctx := systemactor.NewContext(t.Context(), systemactor.HostMaintenance)
	fixture := newPreparedRestoreFixture(ctx, t)
	plan := fixture.prepare(ctx, t)
	rewriteAsEarlierJournal(t, plan.JournalPath)
	journal, err := readRestoreJournal(plan.JournalPath)
	if err != nil {
		t.Fatalf("read earlier journal: %v", err)
	}
	// The staging root becomes a link to a copy of itself, so each path
	// that the journal names still exists through the link.
	moved := filepath.Join(t.TempDir(), "moved")
	if err = os.Rename(journal.StagingRoot, moved); err != nil {
		t.Fatalf("move staging root: %v", err)
	}
	if err = os.Symlink(moved, journal.StagingRoot); err != nil {
		t.Fatalf("link staging root: %v", err)
	}
	if err = CancelPreparedRestore(ctx, plan.JournalPath); err == nil ||
		!strings.Contains(err.Error(), "prepared Restore staging is damaged") {
		t.Fatalf("cancel with a linked staging root error = %v", err)
	}
	if _, err = os.Stat(filepath.Join(moved, "data")); err != nil {
		t.Fatalf("the refused cancel removed the link target: %v", err)
	}
}

func TestACurrentJournalWithAnUnknownFieldIsRefused(t *testing.T) {
	ctx := systemactor.NewContext(t.Context(), systemactor.HostMaintenance)
	fixture := newPreparedRestoreFixture(ctx, t)
	plan := fixture.prepare(ctx, t)
	content, err := os.ReadFile(plan.JournalPath)
	if err != nil {
		t.Fatalf("read journal: %v", err)
	}
	content = bytes.Replace(content, []byte(`"version":2,`), []byte(`"version":2,"unknown":true,`), 1)
	if err = os.WriteFile(plan.JournalPath, content, 0o600); err != nil {
		t.Fatalf("write journal: %v", err)
	}
	if _, err = readRestoreJournal(plan.JournalPath); err == nil ||
		!strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("read journal with an unknown field error = %v", err)
	}
}

// TestTheJournalReaderHasNoSizeLimit keeps the reader able to read every
// journal that a writer can produce. The writers have no size limit, and the
// previous build read without one, so a limit in the reader could make a
// published journal unusable for inspect, apply, cancel, and recovery.
func TestTheJournalReaderHasNoSizeLimit(t *testing.T) {
	ctx := systemactor.NewContext(t.Context(), systemactor.HostMaintenance)
	fixture := newPreparedRestoreFixture(ctx, t)
	plan := fixture.prepare(ctx, t)
	journal, err := readRestoreJournal(plan.JournalPath)
	if err != nil {
		t.Fatalf("read journal: %v", err)
	}
	// One long value takes the journal past the largest manifest. A real
	// archive can do the same through its recorded configuration.
	journal.Plan.ForceReason = strings.Repeat("a", maxManifestBytes+2<<20)
	if err = updateRestoreJournal(plan.JournalPath, journal); err != nil {
		t.Fatalf("write a large journal: %v", err)
	}
	large, err := readRestoreJournal(plan.JournalPath)
	if err != nil {
		t.Fatalf("read a large journal: %v", err)
	}
	if len(large.Plan.ForceReason) != len(journal.Plan.ForceReason) {
		t.Fatalf("large journal lost content: %d of %d bytes",
			len(large.Plan.ForceReason), len(journal.Plan.ForceReason))
	}
}

// TestRecoveryActsOnAnEarlierJournalInEachPhase proves that recovery rolls
// back an interrupted cutover and finishes a committed one when the journal
// comes from the previous build.
func TestRecoveryActsOnAnEarlierJournalInEachPhase(t *testing.T) {
	interrupted := errors.New("simulated interruption")
	tests := []struct {
		name      string
		committed bool
	}{
		{"interrupted", false},
		{"committed", true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx := systemactor.NewContext(t.Context(), systemactor.HostMaintenance)
			fixture := newPreparedRestoreFixture(ctx, t)
			plan := fixture.prepare(ctx, t)
			// The interruption comes after the new data is in place and
			// before the journal is committed.
			if _, err := applyRestore(ctx, plan.JournalPath, func(phase restorePhase) error {
				if phase == restoreDataInstalled {
					return interrupted
				}
				return nil
			}); !errors.Is(err, interrupted) {
				t.Fatalf("interrupted apply error = %v", err)
			}
			if test.committed {
				journal, err := readRestoreJournal(plan.JournalPath)
				if err != nil {
					t.Fatalf("read journal: %v", err)
				}
				journal.Phase = restoreCommitted
				if err = updateRestoreJournal(plan.JournalPath, journal); err != nil {
					t.Fatalf("commit journal: %v", err)
				}
			}
			rewriteAsEarlierJournal(t, plan.JournalPath)
			journal, err := readRestoreJournal(plan.JournalPath)
			if err != nil || journal.Version != earlierRestoreJournalVersion {
				t.Fatalf("earlier journal = version %d, %v", journal.Version, err)
			}

			if err = RecoverRestore(plan.DataDir); err != nil {
				t.Fatalf("recover an earlier %s journal: %v", test.name, err)
			}
			if _, statErr := os.Stat(plan.JournalPath); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("recovered journal remains: %v", statErr)
			}
			if _, statErr := os.Stat(journal.StagingRoot); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("staging root remains: %v", statErr)
			}
			// A rollback puts the old Attachment back. A commit keeps the
			// restored Attachment Store, which does not hold it.
			_, statErr := os.Stat(fixture.oldAttachment)
			if test.committed != errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("old Attachment after recovery: %v", statErr)
			}
			installation, err := store.Open(ctx, plan.DataDir)
			if err != nil {
				t.Fatalf("open recovered installation: %v", err)
			}
			if err = errors.Join(installation.Ready(ctx), installation.Close()); err != nil {
				t.Fatalf("recovered installation readiness: %v", err)
			}
		})
	}
}

// TestCancelOfAnEarlierJournalDoesNotReadItsArchive proves that the cancel
// of an earlier journal works when its staged archive is missing or has the
// earlier format. This version cannot verify that archive.
func TestCancelOfAnEarlierJournalDoesNotReadItsArchive(t *testing.T) {
	tests := []struct {
		name   string
		damage func(t *testing.T, archive string)
	}{
		{"missing archive", func(t *testing.T, archive string) {
			t.Helper()
			if err := os.Remove(archive); err != nil {
				t.Fatalf("remove staged archive: %v", err)
			}
		}},
		{"format 2 archive", func(t *testing.T, archive string) {
			t.Helper()
			entries := editManifest(t, readZIPEntries(t, archive), func(keys map[string]json.RawMessage) {
				keys["format_version"] = rawJSON(t, 2)
			})
			if err := os.Remove(archive); err != nil {
				t.Fatalf("remove staged archive: %v", err)
			}
			writeZIPEntries(t, archive, entries)
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx := systemactor.NewContext(t.Context(), systemactor.HostMaintenance)
			fixture := newPreparedRestoreFixture(ctx, t)
			plan := fixture.prepare(ctx, t)
			rewriteAsEarlierJournal(t, plan.JournalPath)
			journal, err := readRestoreJournal(plan.JournalPath)
			if err != nil {
				t.Fatalf("read earlier journal: %v", err)
			}
			test.damage(t, filepath.Join(journal.StagingRoot, "archive"))
			if err = CancelPreparedRestore(ctx, plan.JournalPath); err != nil {
				t.Fatalf("cancel an earlier journal with a %s: %v", test.name, err)
			}
			if _, statErr := os.Stat(journal.StagingRoot); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("staging root remains: %v", statErr)
			}
		})
	}
}
