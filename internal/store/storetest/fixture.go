// Package storetest prepares deliberately unsupported SQLite fixtures for
// executable-level tests without exposing raw schema manipulation there.
package storetest

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"time"

	_ "modernc.org/sqlite" // Register the pure-Go SQLite fixture driver.
)

// SetDisplayOverrideExpiry deterministically changes one test Override deadline.
func SetDisplayOverrideExpiry(
	ctx context.Context,
	path string,
	overrideID int,
	expiresAt time.Time,
) error {
	if overrideID <= 0 {
		return errors.New("display Override ID must be positive")
	}
	return mutateSchema(path, func(database *sql.DB) error {
		const statement = "UPDATE display_overrides SET expires_at = ? WHERE id = ?"
		result, err := database.ExecContext(ctx, statement, expiresAt.UTC(), overrideID)
		if err != nil {
			return fmt.Errorf("set Display Override expiry: %w", err)
		}
		updated, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("read Display Override expiry update count: %w", err)
		}
		if updated != 1 {
			return fmt.Errorf("set Display Override expiry: updated %d rows", updated)
		}
		return nil
	})
}

// SetDraftChangeBefore replaces the recorded prior value of one Draft change,
// so a test can give a Discard evidence that no edit records.
func SetDraftChangeBefore(ctx context.Context, path string, changeID int, before string) error {
	if changeID <= 0 {
		return errors.New("draft change ID must be positive")
	}
	return mutateSchema(path, func(database *sql.DB) error {
		const statement = "UPDATE draft_changes SET payload_json = json_set(payload_json, '$.before', json(?)) WHERE id = ?"
		result, err := database.ExecContext(ctx, statement, before, changeID)
		if err != nil {
			return fmt.Errorf("set Draft change prior value: %w", err)
		}
		updated, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("read Draft change update count: %w", err)
		}
		if updated != 1 {
			return fmt.Errorf("set Draft change prior value: updated %d rows", updated)
		}
		return nil
	})
}

// SetSessionDraftMinimumDuration replaces the minimum duration of one
// Session Draft, so a test can hold a Session Draft that breaks a Session
// rule, as data from before the rule can.
func SetSessionDraftMinimumDuration(ctx context.Context, path string, sessionID, seconds int) error {
	if sessionID <= 0 {
		return errors.New("session ID must be positive")
	}
	return updateOneRow(ctx, path, "set Session Draft minimum duration",
		"UPDATE session_drafts SET minimum_duration_seconds = ? WHERE session_id = ?", seconds, sessionID)
}

// DeleteRundown removes the Rundown of one Event that has no Draft
// structure, as an Event from before Event creation made its Rundown.
func DeleteRundown(ctx context.Context, path string, eventID int) error {
	if eventID <= 0 {
		return errors.New("event ID must be positive")
	}
	return updateOneRow(ctx, path, "delete Rundown", "DELETE FROM rundowns WHERE event_id = ?", eventID)
}

// SetDraftChangeFact rewrites one Draft change as a change of another fact
// with another after value, recorded at another Draft revision. A test
// uses it to hold a legacy whole-list membership change, which a Draft
// edit no longer records, or changes whose revision order differs from
// their ID order.
func SetDraftChangeFact(ctx context.Context, path string, changeID int, factKey, after string, revision int) error {
	if changeID <= 0 || revision <= 0 {
		return errors.New("draft change ID and revision must be positive")
	}
	return updateOneRow(ctx, path, "set Draft change fact",
		"UPDATE draft_changes SET fact_key = ?, revision = ?, payload_json = json_set(payload_json, '$.after', json(?)) WHERE id = ?",
		factKey, revision, after, changeID)
}

// RetireLatestPublishedVersion marks the latest Published version of one
// Lane, Location or Track retired.
func RetireLatestPublishedVersion(ctx context.Context, path, targetType string, id int) error {
	table := map[string]string{
		"Lane": "lane", "Location": "location", "Track": "track",
	}[targetType]
	if table == "" || id <= 0 {
		return errors.New("retire needs a Lane, Location or Track ID")
	}
	versions := table + "_published_versions"
	return updateOneRow(ctx, path, "retire Published version",
		"UPDATE "+versions+" SET retired = true WHERE id = (SELECT id FROM "+versions+
			" WHERE "+table+"_id = ? ORDER BY published_revision DESC LIMIT 1)", id)
}

// SetLatestPublishedSessionFact replaces the title or the minimum duration
// of the latest Published version of one Session, so a test can hold a
// Published Session that breaks a Session rule, as data from before the
// rule can.
func SetLatestPublishedSessionFact(ctx context.Context, path string, sessionID int, column string, value any) error {
	if column != "title" && column != "minimum_duration_seconds" {
		return errors.New("only title and minimum_duration_seconds can be set")
	}
	if sessionID <= 0 {
		return errors.New("session ID must be positive")
	}
	return updateOneRow(ctx, path, "set Published Session fact",
		"UPDATE session_published_versions SET "+column+" = ? WHERE id = (SELECT id FROM session_published_versions"+
			" WHERE session_id = ? ORDER BY published_revision DESC LIMIT 1)", value, sessionID)
}

func updateOneRow(ctx context.Context, path, action, statement string, arguments ...any) error {
	return mutateSchema(path, func(database *sql.DB) error {
		result, err := database.ExecContext(ctx, statement, arguments...)
		if err != nil {
			return fmt.Errorf("%s: %w", action, err)
		}
		updated, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("read %s count: %w", action, err)
		}
		if updated != 1 {
			return fmt.Errorf("%s: changed %d rows", action, updated)
		}
		return nil
	})
}

// MarkSchemaNewer makes an initialized fixture newer than the executable.
func MarkSchemaNewer(ctx context.Context, path string) error {
	return mutateSchema(path, func(database *sql.DB) error {
		var version int
		if err := database.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
			return fmt.Errorf("read fixture schema version: %w", err)
		}
		if _, err := database.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", version+1)); err != nil {
			return fmt.Errorf("set fixture schema version: %w", err)
		}
		return nil
	})
}

// ReplaceMigrationChecksum makes committed migration history unknown.
func ReplaceMigrationChecksum(ctx context.Context, path string) error {
	return mutateSchema(path, func(database *sql.DB) error {
		const statement = "UPDATE beamers_schema_migrations SET checksum = printf('%064d', 0)"
		if _, err := database.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("replace fixture migration checksum: %w", err)
		}
		return nil
	})
}

// AddReferencedAttachment adds the smallest committed Attachment Version fixture.
func AddReferencedAttachment(
	ctx context.Context,
	path, storageKey, digest string,
	size int64,
) error {
	return mutateSchema(path, func(database *sql.DB) error {
		const statement = `
INSERT INTO attachments (
	event_id, owner_type, owner_id, name, created_at
) VALUES (1, 'Presentation', 1, 'fixture', CURRENT_TIMESTAMP);
INSERT INTO attachment_versions (
	attachment_id, version, original_filename, media_type, size_bytes, sha256,
	storage_key, uploader_type, uploader_id, created_at
) VALUES (
	last_insert_rowid(), 1, 'fixture.bin', 'application/octet-stream', ?, ?, ?,
	'Crew', 1, CURRENT_TIMESTAMP
);`
		if _, err := database.ExecContext(ctx, statement, size, digest, storageKey); err != nil {
			return fmt.Errorf("add referenced Attachment fixture: %w", err)
		}
		return nil
	})
}

// MarkAttachmentVersionFinal prepares one uploaded test Version for release.
func MarkAttachmentVersionFinal(ctx context.Context, path string, versionID int) error {
	if versionID <= 0 {
		return errors.New("attachment Version ID must be positive")
	}
	return mutateSchema(path, func(database *sql.DB) error {
		result, err := database.ExecContext(
			ctx,
			"UPDATE attachment_versions "+
				"SET final = true, readiness_revision = readiness_revision + 1 WHERE id = ?",
			versionID,
		)
		if err != nil {
			return fmt.Errorf("mark Attachment Version Final: %w", err)
		}
		updated, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("read Attachment Version update count: %w", err)
		}
		if updated != 1 {
			return fmt.Errorf("mark Attachment Version Final: updated %d rows", updated)
		}
		return nil
	})
}

// RequireCompetitionEntryResolution marks one test Entry Not Presented with
// a required resolution, which is the state that a confirmed End leaves for
// a deferred Entry.
func RequireCompetitionEntryResolution(ctx context.Context, path string, entryID int) error {
	if entryID <= 0 {
		return errors.New("competition Entry ID must be positive")
	}
	return mutateSchema(path, func(database *sql.DB) error {
		result, err := database.ExecContext(
			ctx,
			"UPDATE competition_entries "+
				"SET presentation_status = 'NotPresented', resolution_required = true WHERE id = ?",
			entryID,
		)
		if err != nil {
			return fmt.Errorf("require Competition Entry resolution: %w", err)
		}
		updated, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("read Competition Entry update count: %w", err)
		}
		if updated != 1 {
			return fmt.Errorf("require Competition Entry resolution: updated %d rows", updated)
		}
		return nil
	})
}

// FailSessionRunUpdates installs a test-only trigger that forces target adjustment rollback.
func FailSessionRunUpdates(ctx context.Context, path string) error {
	return mutateSchema(path, func(database *sql.DB) error {
		const statement = `CREATE TRIGGER fail_session_run_update
BEFORE UPDATE OF target_adjustment_seconds, target_adjusted_at ON session_runs
BEGIN
	SELECT RAISE(FAIL, 'forced Session Run update failure');
END`
		if _, err := database.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("install Session Run failure trigger: %w", err)
		}
		return nil
	})
}

// AllowSessionRunUpdates removes the test-only target adjustment failure trigger.
func AllowSessionRunUpdates(ctx context.Context, path string) error {
	return mutateSchema(path, func(database *sql.DB) error {
		if _, err := database.ExecContext(ctx, "DROP TRIGGER fail_session_run_update"); err != nil {
			return fmt.Errorf("remove Session Run failure trigger: %w", err)
		}
		return nil
	})
}

// FailCommandEvidence installs a test-only trigger that makes every durable
// command transaction fail when it reaches its Command Receipt.
func FailCommandEvidence(ctx context.Context, path string) error {
	return mutateSchema(path, func(database *sql.DB) error {
		const statement = `CREATE TRIGGER fail_command_evidence
BEFORE INSERT ON command_receipts
BEGIN
	SELECT RAISE(FAIL, 'forced Command Receipt failure');
END`
		if _, err := database.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("install Command Receipt failure trigger: %w", err)
		}
		return nil
	})
}

// AllowCommandEvidence removes the test-only Command Receipt failure trigger.
func AllowCommandEvidence(ctx context.Context, path string) error {
	return mutateSchema(path, func(database *sql.DB) error {
		if _, err := database.ExecContext(ctx, "DROP TRIGGER fail_command_evidence"); err != nil {
			return fmt.Errorf("remove Command Receipt failure trigger: %w", err)
		}
		return nil
	})
}

// FailCommandCommits makes the commit of each transaction that inserts a
// Command Receipt fail. Each insert adds a row that breaks a deferred
// foreign key, so SQLite refuses the COMMIT after every write succeeded.
func FailCommandCommits(ctx context.Context, path string) error {
	return mutateSchema(path, func(database *sql.DB) error {
		for _, statement := range []string{
			`CREATE TABLE fail_command_commit_target (id INTEGER PRIMARY KEY)`,
			`CREATE TABLE fail_command_commit (
	target_id INTEGER REFERENCES fail_command_commit_target (id) DEFERRABLE INITIALLY DEFERRED
)`,
			`CREATE TRIGGER fail_command_commit
AFTER INSERT ON command_receipts
BEGIN
	INSERT INTO fail_command_commit (target_id) VALUES (-1);
END`,
		} {
			if _, err := database.ExecContext(ctx, statement); err != nil {
				return fmt.Errorf("install Command commit failure: %w", err)
			}
		}
		return nil
	})
}

// AllowCommandCommits removes the test-only Command commit failure.
func AllowCommandCommits(ctx context.Context, path string) error {
	return mutateSchema(path, func(database *sql.DB) error {
		for _, statement := range []string{
			"DROP TRIGGER fail_command_commit",
			"DROP TABLE fail_command_commit",
			"DROP TABLE fail_command_commit_target",
		} {
			if _, err := database.ExecContext(ctx, statement); err != nil {
				return fmt.Errorf("remove Command commit failure: %w", err)
			}
		}
		return nil
	})
}

// HideEventThemeRevisions renames the Event Theme Revision table, so every
// lookup of an active Event Theme fails while other reads keep working.
func HideEventThemeRevisions(ctx context.Context, path string) error {
	return mutateSchema(path, func(database *sql.DB) error {
		const statement = "ALTER TABLE event_theme_revisions RENAME TO hidden_event_theme_revisions"
		if _, err := database.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("hide Event Theme Revisions: %w", err)
		}
		return nil
	})
}

// FailSessionForecastUpdate installs a test-only trigger for one Session.
func FailSessionForecastUpdate(ctx context.Context, path string, sessionID int64) error {
	if sessionID <= 0 {
		return errors.New("session ID must be positive")
	}
	return mutateSchema(path, func(database *sql.DB) error {
		statement := fmt.Sprintf(`CREATE TRIGGER fail_session_forecast_update
BEFORE UPDATE OF forecast_start, forecast_end ON sessions
WHEN OLD.id = %d
BEGIN
	SELECT RAISE(FAIL, 'forced Session Forecast update failure');
END`, sessionID)
		if _, err := database.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("install Session Forecast failure trigger: %w", err)
		}
		return nil
	})
}

// AllowSessionForecastUpdates removes the test-only Forecast failure trigger.
func AllowSessionForecastUpdates(ctx context.Context, path string) error {
	return mutateSchema(path, func(database *sql.DB) error {
		if _, err := database.ExecContext(ctx, "DROP TRIGGER fail_session_forecast_update"); err != nil {
			return fmt.Errorf("remove Session Forecast failure trigger: %w", err)
		}
		return nil
	})
}

func mutateSchema(
	path string,
	mutation func(*sql.DB) error,
) (returnErr error) {
	location := &url.URL{Scheme: "file", Path: path}
	database, err := sql.Open("sqlite", location.String())
	if err != nil {
		return fmt.Errorf("open SQLite fixture: %w", err)
	}
	defer func() {
		returnErr = errors.Join(returnErr, database.Close())
	}()
	if err := mutation(database); err != nil {
		return err
	}
	return nil
}
