package store

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/ent"
)

// openAdministratorTestInstallation returns a file-backed installation, so
// that write transactions are serialized as they are in production.
func openAdministratorTestInstallation(t *testing.T) (*SQLite, context.Context) {
	t.Helper()
	ctx := hostMaintenanceContext(t.Context())
	dataDir := filepath.Join(t.TempDir(), "data")
	if err := Initialize(ctx, dataDir); err != nil {
		t.Fatalf("initialize installation: %v", err)
	}
	installation, err := Open(ctx, dataDir)
	if err != nil {
		t.Fatalf("open installation: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := installation.Close(); closeErr != nil {
			t.Errorf("close installation: %v", closeErr)
		}
	})
	return installation, ctx
}

func createTestAdministrator(
	ctx context.Context,
	t *testing.T,
	client *ent.Client,
	name string,
) *ent.Account {
	t.Helper()
	return client.Account.Create().
		SetName(name).
		SetNormalizedName(name).
		SetAdministrator(true).
		SaveX(ctx)
}

func disableTestAccount(ctx context.Context, installation *SQLite, accountID int) error {
	transaction, err := installation.BeginCommand(ctx)
	if err != nil {
		return err
	}
	if _, err = transaction.DisableAccount(ctx, accountID, time.Now()); err != nil {
		return errors.Join(err, transaction.Rollback())
	}
	return transaction.Commit()
}

// TestDisableAccountKeepsOneUsableAdministrator proves that the last
// Administrator who can sign in is never disabled, and that an Administrator
// without an active credential does not count as one.
func TestDisableAccountKeepsOneUsableAdministrator(t *testing.T) {
	now := time.Date(2026, time.December, 12, 10, 0, 0, 0, time.UTC)
	tests := []struct {
		name    string
		other   func(ctx context.Context, client *ent.Client, other *ent.Account)
		wantErr error
	}{
		{name: "no other Administrator", wantErr: ErrLastAdministrator},
		{
			name:    "other Administrator has no credential",
			other:   func(context.Context, *ent.Client, *ent.Account) {},
			wantErr: ErrLastAdministrator,
		},
		{
			name: "other Administrator has a revoked password",
			other: func(ctx context.Context, client *ent.Client, other *ent.Account) {
				client.PasswordCredential.Create().SetAccountID(other.ID).
					SetPasswordHash("hash").SetCreatedAt(now).SetRevokedAt(now).SaveX(ctx)
			},
			wantErr: ErrLastAdministrator,
		},
		{
			name: "other Administrator is disabled",
			other: func(ctx context.Context, client *ent.Client, other *ent.Account) {
				client.PasswordCredential.Create().SetAccountID(other.ID).
					SetPasswordHash("hash").SetCreatedAt(now).SaveX(ctx)
				client.Account.UpdateOneID(other.ID).SetDisabledAt(now).SaveX(ctx)
			},
			wantErr: ErrLastAdministrator,
		},
		{
			name: "other Administrator has an active password",
			other: func(ctx context.Context, client *ent.Client, other *ent.Account) {
				client.PasswordCredential.Create().SetAccountID(other.ID).
					SetPasswordHash("hash").SetCreatedAt(now).SaveX(ctx)
			},
		},
		{
			name: "other Administrator has an active Federated Identity",
			other: func(ctx context.Context, client *ent.Client, other *ent.Account) {
				client.FederatedIdentity.Create().SetAccountID(other.ID).
					SetProvider("sceneid").SetSubject("subject").SetCreatedAt(now).SaveX(ctx)
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			installation, ctx := openAdministratorTestInstallation(t)
			target := createTestAdministrator(ctx, t, installation.client, "target")
			installation.client.PasswordCredential.Create().SetAccountID(target.ID).
				SetPasswordHash("hash").SetCreatedAt(now).SaveX(ctx)
			if test.other != nil {
				other := createTestAdministrator(ctx, t, installation.client, "other")
				test.other(ctx, installation.client, other)
			}
			if err := disableTestAccount(ctx, installation, target.ID); !errors.Is(err, test.wantErr) {
				t.Fatalf("disable error = %v, want %v", err, test.wantErr)
			}
		})
	}
}

// TestConcurrentDisablesKeepOneAdministrator proves that two Administrators
// who disable each other at the same time cannot both succeed.
func TestConcurrentDisablesKeepOneAdministrator(t *testing.T) {
	installation, ctx := openAdministratorTestInstallation(t)
	now := time.Date(2026, time.December, 12, 10, 0, 0, 0, time.UTC)
	accounts := make([]*ent.Account, 0, 2)
	for _, name := range []string{"first", "second"} {
		created := createTestAdministrator(ctx, t, installation.client, name)
		installation.client.PasswordCredential.Create().SetAccountID(created.ID).
			SetPasswordHash("hash").SetCreatedAt(now).SaveX(ctx)
		accounts = append(accounts, created)
	}

	results := make([]error, len(accounts))
	var group sync.WaitGroup
	for index, target := range accounts {
		group.Go(func() {
			results[index] = disableTestAccount(ctx, installation, target.ID)
		})
	}
	group.Wait()

	var disabled, refused int
	for _, err := range results {
		switch {
		case err == nil:
			disabled++
		case errors.Is(err, ErrLastAdministrator):
			refused++
		default:
			t.Fatalf("disable error = %v", err)
		}
	}
	if disabled != 1 || refused != 1 {
		t.Fatalf("disabled %d and refused %d Administrators, want 1 and 1", disabled, refused)
	}
}
