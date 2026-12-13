package server

import (
	"bytes"
	"crypto/rand"
	"database/sql"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/auth"
	"github.com/dotwaffle/beamers/internal/programcontrol"
	"github.com/dotwaffle/beamers/internal/results"
	"github.com/dotwaffle/beamers/internal/store"
	"github.com/dotwaffle/beamers/internal/systemactor"
)

// Command IDs whose Command Receipt fails to persist or to commit.
const (
	entriesPersistenceFailure = "entries-receipt-persistence-failure"
	entriesCommitFailure      = "entries-receipt-commit-failure"
)

// TestEntriesProgramFormsMapOnlyRecordedRefusals sends Claim and Defer
// forms of an Account without Program authority through the Entries
// adapter. A refusal that a Command Receipt records answers the refusal.
// When the receipt fails to persist or to commit, the outcome is unknown,
// and the page answers a failure to try again.
func TestEntriesProgramFormsMapOnlyRecordedRefusals(t *testing.T) {
	t.Parallel()
	handlers, observer, dataDir := entriesProgramTestHandlers(t)
	var logs bytes.Buffer
	handlers.browser.logger = slog.New(slog.NewTextHandler(&logs, nil))
	installEntriesReceiptFailures(t, dataDir)
	forms := map[string]url.Values{
		"claim-control": {
			"action": {"claim-control"}, "expected_control_revision": {"0"},
		},
		"defer-entry": {
			"action": {"defer-entry"}, "entry_id": {"4"}, "expected_revision": {"1"},
			"expected_program_revision": {"0"}, "expected_control_revision": {"0"},
		},
	}
	const refused = "The Entry cannot be deferred from current Program control."
	const unknown = "Program control did not answer. Reload and try again."
	for action, base := range forms {
		for _, testCase := range []struct {
			commandID string
			status    int
			message   string
		}{
			{commandID: action + "-recorded", status: http.StatusUnprocessableEntity, message: refused},
			{commandID: entriesPersistenceFailure, status: http.StatusInternalServerError, message: unknown},
			{commandID: entriesCommitFailure, status: http.StatusInternalServerError, message: unknown},
		} {
			values := maps.Clone(base)
			values.Set("command_id", testCase.commandID)
			values.Set("control_generation", "generation")
			values.Set("expected_account_id", strconv.Itoa(observer.ID))
			request := &http.Request{Form: values}
			request = request.WithContext(t.Context())
			err := handlers.submitEntryAction(request, observer, 1, 2)
			if err == nil {
				t.Fatalf("%s %s: no error, want a refusal", action, testCase.commandID)
			}
			status, formErrors := entryFormErrors(err, values)
			if status != testCase.status || len(formErrors) != 1 ||
				formErrors[0].Message != testCase.message {
				t.Errorf("%s %s: status %d, form errors %+v, want %d %q",
					action, testCase.commandID, status, formErrors, testCase.status, testCase.message)
			}
		}
	}
	// Each unrecorded failure, and only those, leaves its cause in the log.
	if got := strings.Count(logs.String(), "Program form outcome unknown"); got != 2*len(forms) {
		t.Errorf("unrecorded failures logged %d times, want %d", got, 2*len(forms))
	}
	// Form validation and the Account check run before the service, and
	// keep their answers.
	mismatch := url.Values{
		"action": {"claim-control"}, "expected_control_revision": {"0"},
		"command_id": {"claim-other-account"}, "control_generation": {"generation"},
		"expected_account_id": {strconv.Itoa(observer.ID + 1)},
	}
	request := (&http.Request{Form: mismatch}).WithContext(t.Context())
	status, _ := entryFormErrors(handlers.submitEntryAction(request, observer, 1, 2), mismatch)
	if status != http.StatusConflict {
		t.Errorf("Account mismatch status = %d, want %d", status, http.StatusConflict)
	}
	invalid := url.Values{
		"action": {"claim-control"}, "expected_control_revision": {"0"},
		"command_id": {"not a valid command ID"}, "control_generation": {"generation"},
		"expected_account_id": {strconv.Itoa(observer.ID)},
	}
	request = (&http.Request{Form: invalid}).WithContext(t.Context())
	status, _ = entryFormErrors(handlers.submitEntryAction(request, observer, 1, 2), invalid)
	if status != http.StatusUnprocessableEntity {
		t.Errorf("invalid command ID status = %d, want %d", status, http.StatusUnprocessableEntity)
	}
}

// entriesProgramTestHandlers returns Entries handlers over real Program
// control, and an Account without Program authority.
func entriesProgramTestHandlers(t *testing.T) (entryHandlers, auth.Account, string) {
	t.Helper()
	dataDir := t.TempDir()
	host := systemactor.NewContext(t.Context(), systemactor.HostMaintenance)
	if err := store.Initialize(host, dataDir); err != nil {
		t.Fatalf("initialize storage: %v", err)
	}
	storage, err := store.Open(host, dataDir)
	if err != nil {
		t.Fatalf("open storage: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := storage.Close(); closeErr != nil {
			t.Errorf("close storage: %v", closeErr)
		}
	})
	authentication, err := auth.New(storage, auth.Config{
		Now: time.Now, Random: rand.Reader, BootstrapTTL: time.Hour, SessionTTL: time.Hour,
		RecoveryTokenTTL: 15 * time.Minute,
	})
	if err != nil {
		t.Fatalf("create authentication service: %v", err)
	}
	bootstrap, err := authentication.Accounts().IssueBootstrap(t.Context())
	if err != nil {
		t.Fatalf("issue bootstrap: %v", err)
	}
	session, err := authentication.Accounts().BootstrapAdministrator(
		t.Context(), bootstrap, "Ada Admin", purposeTestPassword, auth.CrewSession,
	)
	if err != nil {
		t.Fatalf("bootstrap Administrator: %v", err)
	}
	observer, err := authentication.Sessions().Authenticate(t.Context(), session.Token)
	if err != nil {
		t.Fatalf("authenticate Administrator: %v", err)
	}
	observer.Administrator, observer.EventRoles = false, nil
	publications, err := results.New(storage, time.Now, nil)
	if err != nil {
		t.Fatalf("create results service: %v", err)
	}
	program, err := programcontrol.New(storage, publications, time.Now, nil, nil, nil)
	if err != nil {
		t.Fatalf("create Program control: %v", err)
	}
	return entryHandlers{program: program}, observer, dataDir
}

// installEntriesReceiptFailures makes the Command Receipt of
// entriesPersistenceFailure fail to persist, and the one of
// entriesCommitFailure fail at commit.
func installEntriesReceiptFailures(t *testing.T, dataDir string) {
	t.Helper()
	database, err := sql.Open(
		"sqlite",
		"file:"+filepath.Join(dataDir, "beamers.db")+"?mode=rw&_pragma=busy_timeout(5000)",
	)
	if err != nil {
		t.Fatalf("open raw SQLite database: %v", err)
	}
	defer func() {
		if closeErr := database.Close(); closeErr != nil {
			t.Errorf("close raw SQLite database: %v", closeErr)
		}
	}()
	const schema = `
CREATE TABLE deferred_entries_failure (
	account_id INTEGER NOT NULL
		REFERENCES accounts(id) DEFERRABLE INITIALLY DEFERRED
);
CREATE TRIGGER fail_entries_receipt_persistence
BEFORE INSERT ON command_receipts
WHEN NEW.command_id = '` + entriesPersistenceFailure + `'
BEGIN
	SELECT RAISE(FAIL, 'forced persistence failure');
END;
CREATE TRIGGER fail_entries_receipt_commit
AFTER INSERT ON command_receipts
WHEN NEW.command_id = '` + entriesCommitFailure + `'
BEGIN
	INSERT INTO deferred_entries_failure (account_id) VALUES (-1);
END;`
	if _, err = database.ExecContext(t.Context(), schema); err != nil {
		t.Fatalf("install receipt failures: %v", err)
	}
}
