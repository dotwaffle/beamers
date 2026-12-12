package backup

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/systemactor"
)

func TestAReceiptOfVersionOneIsStillRead(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()
	receipt := `{"version":1,"data_dir":"` + dataDir + `","attachments_dir":"` +
		filepath.Join(dataDir, "attachments") + `","listen_address":"0.0.0.0:8443",` +
		`"replication_enabled":true,"replica_url":"file:///var/lib/beamers-replica",` +
		`"shutdown_timeout":30000000000,"insecure_crew":true,"insecure_display":false}` + "\n"
	mustWrite(t, filepath.Join(dataDir, configurationReceipt), []byte(receipt), 0o600)
	configuration, err := LoadConfiguration(dataDir, "")
	if err != nil {
		t.Fatalf("load receipt of version 1: %v", err)
	}
	want := Configuration{
		Version: 2, DataDir: dataDir, AttachmentsDir: filepath.Join(dataDir, "attachments"),
		ListenAddress: "0.0.0.0:8443", ShutdownTimeout: 30 * time.Second, InsecureCrew: true,
	}
	if !reflect.DeepEqual(configuration, want) {
		t.Fatalf("receipt of version 1 = %+v; want %+v", configuration, want)
	}

	// A version that this executable does not know is refused.
	mustWrite(t, filepath.Join(dataDir, configurationReceipt), []byte(`{"version":3}`), 0o600)
	if _, err = LoadConfiguration(dataDir, ""); err == nil ||
		!strings.Contains(err.Error(), "version is unsupported") {
		t.Fatalf("load receipt of version 3 error = %v", err)
	}
}

func TestRecordConfigurationWritesVersionTwo(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()
	if err := RecordConfiguration(Configuration{
		DataDir: dataDir, TLSSelfSigned: true, TLSNames: []string{"Beamers.Venue.Test"},
	}); err != nil {
		t.Fatalf("record configuration: %v", err)
	}
	content, err := os.ReadFile(filepath.Join(dataDir, configurationReceipt))
	if err != nil {
		t.Fatalf("read receipt: %v", err)
	}
	var keys map[string]json.RawMessage
	if err = json.Unmarshal(content, &keys); err != nil {
		t.Fatalf("decode receipt: %v", err)
	}
	for _, key := range []string{"replication_enabled", "replica_url"} {
		if _, found := keys[key]; found {
			t.Fatalf("receipt records %s: %s", key, content)
		}
	}
	for _, key := range []string{
		"tls_self_signed", "tls_names", "backup_interval", "backup_sanitized", "backup_keep_last", "backup_keep_days",
	} {
		if _, found := keys[key]; !found {
			t.Fatalf("receipt lacks %s: %s", key, content)
		}
	}
	if string(keys["version"]) != "2" || string(keys["tls_names"]) != `["beamers.venue.test"]` {
		t.Fatalf("receipt = %s", content)
	}
}

func TestConfigurationNormalizesTheNewFields(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()
	normalized, err := normalizeConfiguration(Configuration{
		DataDir: dataDir,
		TLSNames: []string{
			" Beamers.Venue.Test", "192.0.2.10", "beamers.venue.test",
			"2001:DB8:0:0:0:0:0:1", "2001:db8::1",
		},
		BackupDir: "relative-backups",
	})
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	// Two forms of one IPv6 address are one name, as in localtls.
	if !slices.Equal(normalized.TLSNames, []string{"192.0.2.10", "2001:db8::1", "beamers.venue.test"}) ||
		!filepath.IsAbs(normalized.BackupDir) {
		t.Fatalf("normalized = %+v", normalized)
	}
	// An empty list is nil, so that a list read back from JSON is equal.
	empty, err := normalizeConfiguration(Configuration{DataDir: dataDir, TLSNames: []string{}})
	if err != nil || empty.TLSNames != nil {
		t.Fatalf("normalized empty names = %#v, %v", empty.TLSNames, err)
	}
	for name, configuration := range map[string]Configuration{
		"interval":  {DataDir: dataDir, BackupInterval: -time.Minute},
		"keep last": {DataDir: dataDir, BackupKeepLast: -1},
		"keep days": {DataDir: dataDir, BackupKeepDays: -1},
	} {
		if _, err = normalizeConfiguration(configuration); err == nil {
			t.Errorf("negative Backup %s accepted", name)
		}
	}
}

// TestEachNewFieldIsHashedAndCompared proves that the hash covers each new
// field and that a difference in it needs acknowledgment.
func TestEachNewFieldIsHashedAndCompared(t *testing.T) {
	t.Parallel()
	base := Configuration{DataDir: t.TempDir()}
	tests := []struct {
		field  string
		change func(*Configuration)
	}{
		{"tls_self_signed", func(configuration *Configuration) { configuration.TLSSelfSigned = true }},
		{"tls_names", func(configuration *Configuration) { configuration.TLSNames = []string{"beamers.venue.test"} }},
		{"backup_dir", func(configuration *Configuration) { configuration.BackupDir = "/srv/backups" }},
		{"backup_interval", func(configuration *Configuration) { configuration.BackupInterval = 15 * time.Minute }},
		{"backup_sanitized", func(configuration *Configuration) { configuration.BackupSanitized = true }},
		{"backup_keep_last", func(configuration *Configuration) { configuration.BackupKeepLast = 8 }},
		{"backup_keep_days", func(configuration *Configuration) { configuration.BackupKeepDays = 7 }},
	}
	baseHash, err := configurationSHA256(base)
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	normalizedBase, err := normalizeConfiguration(base)
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	for _, test := range tests {
		t.Run(test.field, func(t *testing.T) {
			t.Parallel()
			changed := base
			test.change(&changed)
			hash, hashErr := configurationSHA256(changed)
			if hashErr != nil || hash == baseHash {
				t.Fatalf("hash of a changed %s = %q, %v", test.field, hash, hashErr)
			}
			normalizedChanged, normalizeErr := normalizeConfiguration(changed)
			if normalizeErr != nil {
				t.Fatalf("normalize: %v", normalizeErr)
			}
			differences, acknowledge := compareConfigurations(normalizedBase, normalizedChanged)
			if !acknowledge || len(differences) != 1 || differences[0].Field != test.field ||
				differences[0].Resolution != configurationAcknowledgmentRequired {
				t.Fatalf("differences = %+v, acknowledgment %t", differences, acknowledge)
			}
		})
	}
}

func TestVerifyRefusesAConfigurationOfVersionOneInAFormatThreeArchive(t *testing.T) {
	t.Parallel()
	ctx := systemactor.NewContext(t.Context(), systemactor.HostMaintenance)
	archivePath, _ := fullFidelityBackup(t)
	entries := editManifest(t, readZIPEntries(t, archivePath), func(keys map[string]json.RawMessage) {
		var configuration Configuration
		if err := json.Unmarshal(keys["configuration"], &configuration); err != nil {
			t.Fatalf("decode configuration: %v", err)
		}
		configuration.Version = 1
		keys["configuration"] = rawJSON(t, configuration)
	})
	crafted := filepath.Join(t.TempDir(), "configuration-1.zip")
	writeZIPEntries(t, crafted, entries)
	if _, err := Verify(ctx, crafted); err == nil || err.Error() != "backup manifest is invalid" {
		t.Fatalf("Verify of a configuration of version 1 error = %v", err)
	}
}
