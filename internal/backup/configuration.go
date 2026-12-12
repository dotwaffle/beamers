package backup

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	configurationVersion = 2
	// earlierConfigurationVersion is the receipt version of the previous
	// build. Only a local receipt can have it: an archive with it is a
	// format 2 archive, which Verify refuses.
	earlierConfigurationVersion = 1
	configurationReceipt        = ".beamers-service-configuration.json"
)

// Configuration is the non-secret effective service configuration recorded by Backup.
// The Backup fields describe the scheduled Backup. They are zero when the
// scheduled Backup is off.
type Configuration struct {
	Version         int           `json:"version"`
	DataDir         string        `json:"data_dir"`
	AttachmentsDir  string        `json:"attachments_dir"`
	ListenAddress   string        `json:"listen_address"`
	PublicListen    string        `json:"public_listen,omitempty"`
	TLSCertificate  string        `json:"tls_certificate,omitempty"`
	TLSPrivateKey   string        `json:"tls_private_key,omitempty"`
	TLSSelfSigned   bool          `json:"tls_self_signed"`
	TLSNames        []string      `json:"tls_names,omitempty"`
	TrustedProxies  []string      `json:"trusted_proxies,omitempty"`
	ShutdownTimeout time.Duration `json:"shutdown_timeout"`
	InsecureCrew    bool          `json:"insecure_crew"`
	InsecureDisplay bool          `json:"insecure_display"`
	BackupDir       string        `json:"backup_dir,omitempty"`
	BackupInterval  time.Duration `json:"backup_interval"`
	BackupSanitized bool          `json:"backup_sanitized"`
	BackupKeepLast  int           `json:"backup_keep_last"`
	BackupKeepDays  int           `json:"backup_keep_days"`
}

// ConfigurationDifference describes how target host behavior differs from a Backup.
type ConfigurationDifference struct {
	Field       string                  `json:"field"`
	BackupValue string                  `json:"backup_value"`
	TargetValue string                  `json:"target_value"`
	Resolution  ConfigurationResolution `json:"resolution"`
}

// ConfigurationResolution identifies the operator action covering one difference.
type ConfigurationResolution string

const (
	configurationMapped                 ConfigurationResolution = "mapped"
	configurationAcknowledgmentRequired ConfigurationResolution = "acknowledgment_required"
)

// RecordConfiguration atomically records the last configuration that reached server startup.
func RecordConfiguration(configuration Configuration) error {
	normalized, err := normalizeConfiguration(configuration)
	if err != nil {
		return err
	}
	content, err := json.Marshal(normalized)
	if err != nil {
		return errors.New("encode service configuration")
	}
	content = append(content, '\n')
	path := filepath.Join(normalized.DataDir, configurationReceipt)
	temporary, err := os.CreateTemp(normalized.DataDir, ".beamers-service-configuration-*")
	if err != nil {
		return fmt.Errorf("create service configuration receipt: %w", err)
	}
	temporaryPath := temporary.Name()
	defer func() {
		_ = os.Remove(temporaryPath)
	}()
	if err = temporary.Chmod(0o600); err == nil {
		_, err = temporary.Write(content)
	}
	if err == nil {
		err = temporary.Sync()
	}
	err = errors.Join(err, temporary.Close())
	if err != nil {
		return fmt.Errorf("write service configuration receipt: %w", err)
	}
	if err = os.Rename(temporaryPath, path); err != nil {
		return fmt.Errorf("install service configuration receipt: %w", err)
	}
	if err = syncDirectory(normalized.DataDir); err != nil {
		return fmt.Errorf("sync service configuration receipt: %w", err)
	}
	return nil
}

// LoadConfiguration reads the last effective receipt or returns service defaults.
func LoadConfiguration(dataDir, attachmentsDir string) (Configuration, error) {
	recorded, err := readConfiguration(dataDir)
	if err == nil {
		recorded.DataDir = dataDir
		recorded.AttachmentsDir = attachmentsDir
		return normalizeConfiguration(recorded)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return Configuration{}, err
	}
	return normalizeConfiguration(Configuration{
		DataDir: dataDir, AttachmentsDir: attachmentsDir,
	})
}

func readConfiguration(dataDir string) (Configuration, error) {
	content, err := os.ReadFile( //nolint:gosec // Fixed receipt name under the configured installation root.
		filepath.Join(dataDir, configurationReceipt),
	)
	if err != nil {
		return Configuration{}, err
	}
	var configuration Configuration
	if err = json.Unmarshal(content, &configuration); err != nil {
		return Configuration{}, errors.New("decode service configuration receipt")
	}
	// A receipt of the previous build has the replication fields, which
	// the decode drops, and none of the new fields, which stay zero.
	if configuration.Version == earlierConfigurationVersion {
		configuration.Version = configurationVersion
	}
	return normalizeConfiguration(configuration)
}

func normalizeConfiguration(configuration Configuration) (Configuration, error) {
	if configuration.Version == 0 {
		configuration.Version = configurationVersion
	}
	if configuration.Version != configurationVersion {
		return Configuration{}, errors.New("service configuration version is unsupported")
	}
	if configuration.DataDir == "" {
		return Configuration{}, errors.New("service configuration data directory is required")
	}
	var err error
	configuration.DataDir, err = filepath.Abs(configuration.DataDir)
	if err != nil {
		return Configuration{}, fmt.Errorf("resolve service configuration data directory: %w", err)
	}
	if configuration.AttachmentsDir == "" {
		configuration.AttachmentsDir = filepath.Join(configuration.DataDir, "attachments")
	} else {
		configuration.AttachmentsDir, err = filepath.Abs(configuration.AttachmentsDir)
		if err != nil {
			return Configuration{}, fmt.Errorf(
				"resolve service configuration Attachment Store: %w",
				err,
			)
		}
	}
	if configuration.ListenAddress == "" {
		configuration.ListenAddress = "127.0.0.1:8080"
	}
	if configuration.ShutdownTimeout == 0 {
		configuration.ShutdownTimeout = 10 * time.Second
	}
	if configuration.ShutdownTimeout < 0 {
		return Configuration{}, errors.New("service configuration shutdown timeout is invalid")
	}
	if (configuration.TLSCertificate == "") != (configuration.TLSPrivateKey == "") {
		return Configuration{}, errors.New(
			"service configuration TLS certificate and private key must be configured together",
		)
	}
	for _, path := range []*string{
		&configuration.TLSCertificate,
		&configuration.TLSPrivateKey,
	} {
		if *path == "" {
			continue
		}
		*path, err = filepath.Abs(*path)
		if err != nil {
			return Configuration{}, fmt.Errorf("resolve service configuration host path: %w", err)
		}
	}
	for index, value := range configuration.TrustedProxies {
		prefix, parseErr := netip.ParsePrefix(value)
		if parseErr != nil {
			return Configuration{}, fmt.Errorf("parse service configuration trusted proxy: %w", parseErr)
		}
		configuration.TrustedProxies[index] = prefix.Masked().String()
	}
	slices.Sort(configuration.TrustedProxies)
	configuration.TrustedProxies = slices.Compact(configuration.TrustedProxies)
	configuration.TLSNames = normalizeTLSNames(configuration.TLSNames)
	return normalizeBackupConfiguration(configuration)
}

// normalizeTLSNames sorts the names and removes duplicates. An IP address
// gets the form that the self-signed mode writes in a certificate, so two
// forms of one IPv6 address are one name. An empty list is nil, so that a
// list read back from JSON is equal to the list written.
func normalizeTLSNames(names []string) []string {
	if len(names) == 0 {
		return nil
	}
	normalized := make([]string, 0, len(names))
	for _, name := range names {
		name = strings.ToLower(strings.TrimSpace(name))
		if address, err := netip.ParseAddr(name); err == nil && address.Zone() == "" && !address.Is4In6() {
			name = address.String()
		}
		normalized = append(normalized, name)
	}
	slices.Sort(normalized)
	return slices.Compact(normalized)
}

func normalizeBackupConfiguration(configuration Configuration) (Configuration, error) {
	if configuration.BackupInterval < 0 ||
		configuration.BackupKeepLast < 0 ||
		configuration.BackupKeepDays < 0 {
		return Configuration{}, errors.New("service configuration Backup schedule is invalid")
	}
	if configuration.BackupDir != "" {
		var err error
		configuration.BackupDir, err = filepath.Abs(configuration.BackupDir)
		if err != nil {
			return Configuration{}, fmt.Errorf("resolve service configuration Backup directory: %w", err)
		}
	}
	return configuration, nil
}

func configurationSHA256(configuration Configuration) (string, error) {
	normalized, err := normalizeConfiguration(configuration)
	if err != nil {
		return "", err
	}
	content, err := json.Marshal(normalized)
	if err != nil {
		return "", errors.New("encode service configuration")
	}
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:]), nil
}

func compareConfigurations(
	backupConfiguration Configuration,
	target Configuration,
) ([]ConfigurationDifference, bool) {
	var differences []ConfigurationDifference
	requiresAcknowledgment := false
	add := func(
		field, backupValue, targetValue string,
		resolution ConfigurationResolution,
	) {
		if backupValue == targetValue {
			return
		}
		differences = append(differences, ConfigurationDifference{
			Field: field, BackupValue: backupValue, TargetValue: targetValue,
			Resolution: resolution,
		})
		if resolution == configurationAcknowledgmentRequired {
			requiresAcknowledgment = true
		}
	}
	add("data_dir", backupConfiguration.DataDir, target.DataDir, configurationMapped)
	add(
		"attachments_dir",
		backupConfiguration.AttachmentsDir,
		target.AttachmentsDir,
		configurationMapped,
	)
	addAcknowledged := func(field, backupValue, targetValue string) {
		add(
			field,
			backupValue,
			targetValue,
			configurationAcknowledgmentRequired,
		)
	}
	addAcknowledged(
		"tls_certificate",
		backupConfiguration.TLSCertificate,
		target.TLSCertificate,
	)
	addAcknowledged("tls_private_key", backupConfiguration.TLSPrivateKey, target.TLSPrivateKey)
	addAcknowledged(
		"tls_self_signed",
		strconv.FormatBool(backupConfiguration.TLSSelfSigned),
		strconv.FormatBool(target.TLSSelfSigned),
	)
	addAcknowledged(
		"tls_names",
		strings.Join(backupConfiguration.TLSNames, ","),
		strings.Join(target.TLSNames, ","),
	)
	addAcknowledged("listen_address", backupConfiguration.ListenAddress, target.ListenAddress)
	addAcknowledged("public_listen", backupConfiguration.PublicListen, target.PublicListen)
	addAcknowledged(
		"trusted_proxies",
		strings.Join(backupConfiguration.TrustedProxies, ","),
		strings.Join(target.TrustedProxies, ","),
	)
	addAcknowledged(
		"shutdown_timeout",
		backupConfiguration.ShutdownTimeout.String(),
		target.ShutdownTimeout.String(),
	)
	addAcknowledged(
		"insecure_crew",
		strconv.FormatBool(backupConfiguration.InsecureCrew),
		strconv.FormatBool(target.InsecureCrew),
	)
	addAcknowledged(
		"insecure_display",
		strconv.FormatBool(backupConfiguration.InsecureDisplay),
		strconv.FormatBool(target.InsecureDisplay),
	)
	addAcknowledged("backup_dir", backupConfiguration.BackupDir, target.BackupDir)
	addAcknowledged(
		"backup_interval",
		backupConfiguration.BackupInterval.String(),
		target.BackupInterval.String(),
	)
	addAcknowledged(
		"backup_sanitized",
		strconv.FormatBool(backupConfiguration.BackupSanitized),
		strconv.FormatBool(target.BackupSanitized),
	)
	addAcknowledged(
		"backup_keep_last",
		strconv.Itoa(backupConfiguration.BackupKeepLast),
		strconv.Itoa(target.BackupKeepLast),
	)
	addAcknowledged(
		"backup_keep_days",
		strconv.Itoa(backupConfiguration.BackupKeepDays),
		strconv.Itoa(target.BackupKeepDays),
	)
	return differences, requiresAcknowledgment
}
