package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// SnapshotSource is a read-only database handle with one connection of its
// own. The scheduled Backup takes its snapshot through it, so the snapshot
// never waits for the writer connection and a writer never waits for it:
// in write-ahead-log mode a reader and the writer run at the same time.
type SnapshotSource struct {
	database *sql.DB
}

// OpenSnapshotSource opens a read-only handle on the database of the
// installation in dataDir. It does not take the installation lock: the
// caller already holds the installation open.
func OpenSnapshotSource(ctx context.Context, dataDir string) (*SnapshotSource, error) {
	if dataDir == "" {
		return nil, errors.New("snapshot data directory is required")
	}
	databasePath := filepath.Join(dataDir, databaseFilename)
	if err := requireRegularDatabase(databasePath); err != nil {
		return nil, err
	}
	database, err := openSQLite(ctx, databasePath, true)
	if err != nil {
		return nil, err
	}
	return &SnapshotSource{database: database}, nil
}

// VacuumInto writes one consistent compact copy of the database to
// destination and syncs it. destination must be absent or an empty file.
// The copy stops when ctx is canceled.
func (source *SnapshotSource) VacuumInto(ctx context.Context, destination string) error {
	if source == nil || source.database == nil {
		return ErrUninitialized
	}
	if destination == "" {
		return errors.New("snapshot destination is required")
	}
	info, err := os.Lstat(destination)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return fmt.Errorf("inspect snapshot destination: %w", err)
	case !info.Mode().IsRegular() || info.Size() != 0:
		return errors.New("snapshot destination already exists")
	}
	if _, err = source.database.ExecContext(ctx, "VACUUM main INTO ?", destination); err != nil {
		return fmt.Errorf("snapshot installation database: %w", err)
	}
	return syncFile(destination)
}

// HoldReadTransaction opens a read transaction on the handle, as VACUUM
// INTO does while it copies, and holds it until release is called. A test
// uses it to show that a writer completes while a snapshot reads.
func (source *SnapshotSource) HoldReadTransaction(ctx context.Context) (release func() error, err error) {
	if source == nil || source.database == nil {
		return nil, ErrUninitialized
	}
	transaction, err := source.database.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("begin snapshot read: %w", err)
	}
	var count int
	if err = transaction.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema").Scan(&count); err != nil {
		return nil, errors.Join(fmt.Errorf("read snapshot schema: %w", err), transaction.Rollback())
	}
	return transaction.Rollback, nil
}

// Close closes the handle.
func (source *SnapshotSource) Close() error {
	if source == nil || source.database == nil {
		return nil
	}
	return source.database.Close()
}
