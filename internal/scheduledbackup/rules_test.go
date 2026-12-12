package scheduledbackup

import (
	"bytes"
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestResolvePath(t *testing.T) {
	t.Parallel()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve temporary directory: %v", err)
	}
	realDir := filepath.Join(root, "real")
	if err = os.Mkdir(realDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err = os.Symlink(realDir, filepath.Join(root, "link")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if err = os.Symlink(filepath.Join(root, "nowhere"), filepath.Join(root, "dangling")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	tests := map[string]struct {
		path    string
		want    string
		wantErr bool
	}{
		"an existing directory":           {path: realDir, want: realDir},
		"a link":                          {path: filepath.Join(root, "link"), want: realDir},
		"missing components after a link": {path: filepath.Join(root, "link", "a", "b"), want: filepath.Join(realDir, "a", "b")},
		"a link that points nowhere":      {path: filepath.Join(root, "dangling", "a"), wantErr: true},
		"a file in the middle":            {path: filepath.Join(root, "dangling"), wantErr: true},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, resolveErr := ResolvePath(test.path)
			if test.wantErr {
				if resolveErr == nil {
					t.Fatalf("ResolvePath(%s) = %s, want an error", test.path, got)
				}
				return
			}
			if resolveErr != nil || got != test.want {
				t.Fatalf("ResolvePath(%s) = %s, %v, want %s", test.path, got, resolveErr, test.want)
			}
		})
	}
	relative, err := ResolvePath("relative")
	if err != nil || !filepath.IsAbs(relative) {
		t.Fatalf("ResolvePath of a relative path = %s, %v", relative, err)
	}
}

func TestOverlaps(t *testing.T) {
	t.Parallel()
	tests := []struct {
		first, second string
		want          bool
	}{
		{"/a", "/a", true},
		{"/a", "/a/b", true},
		{"/a/b", "/a", true},
		{"/a", "/ab", false},
		{"/a/b", "/a/c", false},
	}
	for _, test := range tests {
		if got := Overlaps(test.first, test.second); got != test.want {
			t.Errorf("Overlaps(%s, %s) = %t, want %t", test.first, test.second, got, test.want)
		}
	}
}

// TestValidateRefusals proves each startup refusal of B1.
func TestValidateRefusals(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		change func(t *testing.T, input *ValidateInput, root string)
		want   string
	}{
		"an interval below one minute": {
			change: func(_ *testing.T, input *ValidateInput, _ string) { input.Settings.Interval = 59 * time.Second },
			want:   "at least 1m0s",
		},
		"keep-last zero": {
			change: func(_ *testing.T, input *ValidateInput, _ string) { input.Settings.KeepLast = 0 },
			want:   "keep-last",
		},
		"negative keep-days": {
			change: func(_ *testing.T, input *ValidateInput, _ string) { input.Settings.KeepDays = -1 },
			want:   "keep-days",
		},
		"a missing directory": {
			change: func(_ *testing.T, input *ValidateInput, root string) {
				input.Settings.Dir = filepath.Join(root, "missing")
			},
			want: "does not exist",
		},
		"a file": {
			change: func(t *testing.T, input *ValidateInput, root string) {
				t.Helper()
				path := filepath.Join(root, "file")
				if err := os.WriteFile(path, nil, 0o600); err != nil {
					t.Fatalf("write file: %v", err)
				}
				input.Settings.Dir = path
			},
			want: "not a directory",
		},
		"another owner": {
			change: func(_ *testing.T, input *ValidateInput, _ string) { input.UID++ },
			want:   "does not belong to the service user",
		},
		"group access": {
			change: func(t *testing.T, input *ValidateInput, _ string) {
				t.Helper()
				if err := os.Chmod(input.Settings.Dir, 0o750); err != nil {
					t.Fatalf("chmod: %v", err)
				}
			},
			want: "gives access to group or other users",
		},
		"inside the data directory": {
			change: func(t *testing.T, input *ValidateInput, _ string) {
				t.Helper()
				input.Settings.Dir = privateDirectory(t, filepath.Join(input.DataDir, "backups"))
			},
			want: "of the data directory",
		},
		"the data directory": {
			change: func(_ *testing.T, input *ValidateInput, _ string) { input.Settings.Dir = input.DataDir },
			want:   "of the data directory",
		},
		"a parent of the data directory": {
			change: func(t *testing.T, input *ValidateInput, root string) {
				t.Helper()
				input.Settings.Dir = privateDirectory(t, root)
			},
			want: "of the data directory",
		},
		"a link to the data directory": {
			change: func(t *testing.T, input *ValidateInput, root string) {
				t.Helper()
				link := filepath.Join(root, "alias")
				if err := os.Symlink(input.DataDir, link); err != nil {
					t.Fatalf("symlink: %v", err)
				}
				input.Settings.Dir = link
			},
			want: "of the data directory",
		},
		"inside the Attachment Store": {
			change: func(t *testing.T, input *ValidateInput, root string) {
				t.Helper()
				input.AttachmentsDir = privateDirectory(t, filepath.Join(root, "attachments"))
				input.Settings.Dir = privateDirectory(t, filepath.Join(input.AttachmentsDir, "backups"))
			},
			want: "of the Attachment Store",
		},
		"an Attachment Store inside the staging name": {
			change: func(_ *testing.T, input *ValidateInput, _ string) {
				input.AttachmentsDir = filepath.Join(input.DataDir, StagingDirName, "attachments")
			},
			want: "the " + StagingDirName + " directory",
		},
		"an Attachment Store inside the tls name": {
			change: func(_ *testing.T, input *ValidateInput, _ string) {
				input.AttachmentsDir = filepath.Join(input.DataDir, TLSDirName)
			},
			want: "the tls directory",
		},
		"an Attachment Store that is the data directory": {
			change: func(_ *testing.T, input *ValidateInput, _ string) { input.AttachmentsDir = input.DataDir },
			want:   "or a parent of the",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatalf("resolve temporary directory: %v", err)
			}
			input := ValidateInput{
				Settings: Settings{
					Dir:      privateDirectory(t, filepath.Join(root, "backups")),
					Interval: MinimumInterval, KeepLast: 1,
				},
				DataDir: privateDirectory(t, filepath.Join(root, "installation")),
				UID:     os.Geteuid(),
			}
			if _, err = Validate(input); err != nil {
				t.Fatalf("valid settings refused: %v", err)
			}
			test.change(t, &input, root)
			if _, err = Validate(input); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Validate error = %v, want %q", err, test.want)
			}
		})
	}
}

// TestCheckLayoutRefusesTheIdentityOfAReservedDirectory proves the check of
// M10 that a path comparison cannot make: a Backup directory that is the
// same directory as the data directory, the Attachment Store or a reserved
// directory under another path, as a bind mount gives.
func TestCheckLayoutRefusesTheIdentityOfAReservedDirectory(t *testing.T) {
	t.Parallel()
	for _, reserved := range []string{"", TLSDirName, StagingDirName, "attachments"} {
		t.Run("data directory/"+reserved, func(t *testing.T) {
			t.Parallel()
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatalf("resolve temporary directory: %v", err)
			}
			dataDir := privateDirectory(t, filepath.Join(root, "installation"))
			alias := privateDirectory(t, filepath.Join(dataDir, reserved))
			target := Target{
				Settings: Settings{Dir: privateDirectory(t, filepath.Join(root, "backups"))},
				DataDir:  dataDir, AttachmentsDir: filepath.Join(dataDir, "attachments"),
			}
			if err = checkLayout(target); err != nil {
				t.Fatalf("distinct directories refused: %v", err)
			}
			identity, _, err := directoryIdentity(alias)
			if err != nil {
				t.Fatalf("identity: %v", err)
			}
			target.Identity = identity
			if err = checkLayout(target); err == nil || !strings.Contains(err.Error(), "same directory") {
				t.Fatalf("checkLayout with an aliased directory = %v", err)
			}
		})
	}
}

func privateDirectory(t *testing.T, path string) string {
	t.Helper()
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.Chmod(path, 0o700); err != nil {
		t.Fatalf("chmod %s: %v", path, err)
	}
	return path
}

func TestArchiveNames(t *testing.T) {
	t.Parallel()
	owner := strings.Repeat("0a", 16)
	stamp := time.Date(2026, 2, 28, 23, 59, 59, 0, time.UTC)
	name := archiveName(owner, stamp)
	if name != "beamers-"+owner+"-20260228T235959Z.beamers-backup" {
		t.Fatalf("archive name = %s", name)
	}
	if got, found := parseArchiveName(name, owner); !found || !got.Equal(stamp) {
		t.Fatalf("parse %s = %s, %t", name, got, found)
	}
	for _, refused := range []string{
		"beamers-" + owner + "-20260230T000000Z.beamers-backup",
		"beamers-" + owner + "-20260228T235959Z.beamers-backup.tmp",
		"beamers-" + strings.Repeat("0b", 16) + "-20260228T235959Z.beamers-backup",
		"x" + name,
		partialName(owner, stamp),
	} {
		if _, found := parseArchiveName(refused, owner); found {
			t.Errorf("%s parsed as an archive of %s", refused, owner)
		}
	}
	if !isPartialName(partialName(owner, stamp), owner) || isPartialName(name, owner) {
		t.Error("partial names are not told apart")
	}
	if !isStagingName(stagingName(owner, stamp), owner) || isStagingName(owner, owner) {
		t.Error("staging names are not told apart")
	}
}

func TestOwnerFile(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()
	owner, err := loadOrCreateOwner(dataDir, bytes.NewReader(bytes.Repeat([]byte{0xab}, 16)), nil)
	if err != nil || owner != strings.Repeat("ab", 16) {
		t.Fatalf("new owner = %q, %v", owner, err)
	}
	info, err := os.Stat(filepath.Join(dataDir, ownerFileName))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("owner file = %v, %v", info, err)
	}
	again, err := loadOrCreateOwner(dataDir, bytes.NewReader(bytes.Repeat([]byte{2}, 16)), nil)
	if err != nil || again != owner {
		t.Fatalf("second load = %q, %v", again, err)
	}
	for name, content := range map[string]string{
		"no newline":     owner,
		"upper case":     strings.ToUpper(owner) + "\n",
		"short":          owner[:30] + "\n",
		"trailing bytes": owner + "\nx",
		"not hex":        strings.Repeat("zz", 16) + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if writeErr := os.WriteFile(filepath.Join(dataDir, ownerFileName), []byte(content), 0o600); writeErr != nil {
				t.Fatalf("write owner: %v", writeErr)
			}
			if _, loadErr := loadOrCreateOwner(dataDir, nil, nil); !errors.Is(loadErr, ErrOwnerFile) {
				t.Fatalf("load of %q = %v", content, loadErr)
			}
		})
	}
	if err = os.Remove(filepath.Join(dataDir, ownerFileName)); err != nil {
		t.Fatalf("remove owner: %v", err)
	}
	if err = os.Symlink(filepath.Join(dataDir, "elsewhere"), filepath.Join(dataDir, ownerFileName)); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if _, err = loadOrCreateOwner(dataDir, nil, nil); !errors.Is(err, ErrOwnerFile) {
		t.Fatalf("load of a link = %v", err)
	}
}

func TestPruneSelection(t *testing.T) {
	t.Parallel()
	day := func(days, hour int) time.Time {
		return time.Date(2026, 12, 12+days, hour, 0, 0, 0, time.UTC)
	}
	archive := func(name string, stamp time.Time, authority bool) confirmedArchive {
		return confirmedArchive{Name: name, Stamp: stamp, Authority: authority}
	}
	// Three archives a day over four days, newest last.
	var week []confirmedArchive
	for days := -3; days <= 0; days++ {
		for _, hour := range []int{6, 12, 18} {
			week = append(week, archive(day(days, hour).Format("0102T15"), day(days, hour), false))
		}
	}
	tests := map[string]struct {
		input retentionInput
		want  []string
	}{
		"keep-last only": {
			input: retentionInput{confirmed: week, published: "1212T18", keepLast: 2},
			want: []string{
				"1209T06", "1209T12", "1209T18", "1210T06", "1210T12", "1210T18",
				"1211T06", "1211T12", "1211T18", "1212T06",
			},
		},
		"the newest of each of two days": {
			input: retentionInput{confirmed: week, published: "1212T18", keepLast: 1, keepDays: 2},
			want: []string{
				"1209T06", "1209T12", "1209T18", "1210T06", "1210T12", "1210T18",
				"1211T06", "1211T12", "1212T06", "1212T12",
			},
		},
		"the protected archive stays": {
			input: retentionInput{confirmed: week, published: "1212T18", protected: "1209T06", keepLast: 1},
			want: []string{
				"1209T12", "1209T18", "1210T06", "1210T12", "1210T18",
				"1211T06", "1211T12", "1211T18", "1212T06", "1212T12",
			},
		},
		"the published archive stays with keep-last zero": {
			input: retentionInput{confirmed: week[:2], published: "1209T06"},
			want:  []string{"1209T12"},
		},
		"no candidate is pruned when all are kept": {
			input: retentionInput{confirmed: week, published: "1212T18", keepLast: 12},
			want:  nil,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got := pruneSelection(test.input)
			if !slices.Equal(got, test.want) {
				t.Fatalf("pruneSelection = %v, want %v", got, test.want)
			}
		})
	}
}

func TestSpaceRules(t *testing.T) {
	t.Parallel()
	rules := spaceRules{reserve: 100, block: 10}
	tests := map[string]struct {
		estimate spaceEstimate
		wantErr  bool
	}{
		"separate filesystems with room": {
			estimate: spaceEstimate{databaseBytes: 5, attachmentsBytes: 7, dataFree: 120, destinationFree: 22},
		},
		"the data filesystem lacks 4 times D": {
			estimate: spaceEstimate{databaseBytes: 5, dataFree: 119, destinationFree: 1000},
			wantErr:  true,
		},
		"the destination lacks D + A + a block": {
			estimate: spaceEstimate{databaseBytes: 5, attachmentsBytes: 7, dataFree: 1000, destinationFree: 21},
			wantErr:  true,
		},
		"a shared filesystem needs the sum with the reserve once": {
			estimate: spaceEstimate{databaseBytes: 5, attachmentsBytes: 7, dataFree: 141, sameDevice: true},
			wantErr:  true,
		},
		"a shared filesystem with exactly the sum": {
			estimate: spaceEstimate{databaseBytes: 5, attachmentsBytes: 7, dataFree: 142, sameDevice: true},
		},
		"an overflowing estimate": {
			estimate: spaceEstimate{databaseBytes: math.MaxUint64 / 2, dataFree: math.MaxUint64},
			wantErr:  true,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if err := rules.checkBeforeSnapshot(test.estimate); (err != nil) != test.wantErr {
				t.Fatalf("checkBeforeSnapshot = %v, want error %t", err, test.wantErr)
			}
		})
	}
	writes := map[string]struct {
		dataFree, destinationFree, remaining uint64
		shared                               bool
		wantErr                              bool
	}{
		"separate with room":                  {dataFree: 110, destinationFree: 50, remaining: 50},
		"separate data below reserve+block":   {dataFree: 109, destinationFree: 50, remaining: 50, wantErr: true},
		"separate destination below the rest": {dataFree: 110, destinationFree: 49, remaining: 50, wantErr: true},
		"shared with the rest":                {destinationFree: 150, remaining: 50, shared: true},
		"shared below the rest":               {destinationFree: 149, remaining: 50, shared: true, wantErr: true},
		"shared near the end needs a block":   {destinationFree: 109, remaining: 1, shared: true, wantErr: true},
	}
	for name, test := range writes {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			err := rules.checkBeforeWrite(test.dataFree, test.destinationFree, test.remaining, test.shared)
			if (err != nil) != test.wantErr {
				t.Fatalf("checkBeforeWrite = %v, want error %t", err, test.wantErr)
			}
		})
	}
}

// TestRunStopsWhenTheDestinationFillsDuringTheWrite proves the floor before
// each block of destination writes.
func TestRunStopsWhenTheDestinationFillsDuringTheWrite(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	var free uint64 = 1 << 40
	checks := 0
	fixture.wrapDestination(func(destination *failingDestination) { destination.freeBytes = &free })
	fixture.hooks.DataFree = func(string) (uint64, error) {
		checks++
		// The check before the snapshot, the check before the write, and
		// one block: then the destination is full.
		if checks == 3 {
			free = 0
		}
		return 1 << 40, nil
	}
	scheduler := fixture.scheduler(t)
	attempt := fixture.runNow(t, scheduler)
	if attempt.Result != ResultFailed || attempt.ReasonClass != ClassSpace {
		t.Fatalf("attempt = %+v", attempt)
	}
	if names := fixture.archives(t); len(names) != 0 {
		t.Fatalf("Backup directory = %v", names)
	}
}

func TestExclusion(t *testing.T) {
	t.Parallel()
	var exclusion Exclusion
	ctx, cancel := context.WithCancelCause(t.Context())
	done, err := exclusion.admit(cancel)
	if err != nil {
		t.Fatalf("admit: %v", err)
	}
	release := exclusion.Register()
	if !errors.Is(context.Cause(ctx), ErrBrowserStaging) {
		t.Fatalf("registering did not stop the run: %v", context.Cause(ctx))
	}
	done()
	if _, err = exclusion.admit(func(error) {}); !errors.Is(err, ErrBrowserStaging) {
		t.Fatalf("admit during staging = %v", err)
	}
	release()
	release()
	if _, err = exclusion.admit(func(error) {}); err != nil {
		t.Fatalf("admit after the release = %v", err)
	}
	var none *Exclusion
	none.Register()()
}
