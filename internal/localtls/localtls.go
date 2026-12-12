// Package localtls serves HTTPS with a certificate from a local certificate
// authority that it creates and keeps in the data directory (ADR 0065).
//
// Only the authority is on disk. The server certificate and its key exist
// in memory: each start issues a new one, and a renewal replaces it there.
// So a renewal writes no file.
package localtls

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// DirectoryName is the directory of the authority under the data directory.
// It belongs to the host, not to the installation data: a Restore keeps it.
const DirectoryName = "tls"

const (
	authorityLifetime = 10 * 365 * 24 * time.Hour
	serverLifetime    = 90 * 24 * time.Hour
	// renewBefore is how long before its expiry a server certificate is
	// replaced.
	renewBefore = 30 * 24 * time.Hour
	// clockSkew is how far a certificate is valid before its issue time, for
	// a device whose clock is behind.
	clockSkew = 5 * time.Minute
	// maxNames keeps the certificate far below the size that a client
	// accepts.
	maxNames = 100
)

// The authority is these two files. A Restore keeps them and no other file
// of the directory. Only the certificate is public.
const (
	AuthorityCertificateFile = "authority.pem"
	AuthorityKeyFile         = "authority-key.pem"
)

// The size limits of an authority. They apply to each file of the authority,
// to each PEM block in it, and to the canonical encoding of each part. A
// bundle is the canonical certificate followed by the canonical key.
const (
	MaxAuthorityFileBytes   = 16 << 10
	MaxAuthorityBundleBytes = 64 << 10
)

// ErrAuthorityIncomplete means the directory holds only one of the two
// authority files. The service does not replace an authority by itself,
// because each device would lose its trust.
var ErrAuthorityIncomplete = errors.New("local certificate authority is incomplete")

// ErrAuthorityNotYetValid means the clock of the host is before the start
// date of the authority certificate.
var ErrAuthorityNotYetValid = errors.New(
	"local certificate authority is not yet valid: correct the clock of the host",
)

// ErrAuthorityExpired means the authority certificate is past its end date.
var ErrAuthorityExpired = errors.New("local certificate authority has expired")

// The values of Status.Validity.
const (
	Valid                = "valid"
	AuthorityNotYetValid = "authority_not_yet_valid"
	AuthorityExpired     = "authority_expired"
	ServerNotYetValid    = "server_not_yet_valid"
	ServerExpired        = "server_expired"
)

// Status is the state of the certificates, without a private key.
type Status struct {
	AuthorityPath        string
	AuthorityFingerprint string
	AuthorityNotAfter    time.Time
	ServerNotAfter       time.Time
	Names                []string
	// Validity says whether a client that trusts the authority accepts the
	// served certificates at the time of the call.
	Validity string
	// RenewalError and RenewalFailedAt describe the last renewal that failed.
	// They are empty after a renewal that worked.
	RenewalError    string
	RenewalFailedAt time.Time
}

// Manager holds the authority and the current server certificate.
type Manager struct {
	dir   string
	names []string
	now   func() time.Time

	// mu guards the authority, the issue of a certificate and the status.
	mu              sync.Mutex
	authority       *x509.Certificate
	authorityKey    *ecdsa.PrivateKey
	serverNotBefore time.Time
	serverNotAfter  time.Time
	renewalError    string
	renewalFailedAt time.Time

	current atomic.Pointer[tls.Certificate]
}

// Open loads the authority in dir, or creates it when dir holds none, and
// issues a server certificate for names.
func Open(dir string, names []string, now func() time.Time) (*Manager, error) {
	names, err := normalizeNames(names)
	if err != nil {
		return nil, err
	}
	if err = os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create local authority directory: %w", err)
	}
	//nolint:gosec // G302: a directory needs the search bit; only the service user has access.
	if err = os.Chmod(dir, 0o700); err != nil {
		return nil, fmt.Errorf("restrict local authority directory: %w", err)
	}
	manager := &Manager{dir: dir, names: names, now: now}
	manager.mu.Lock()
	defer manager.mu.Unlock()
	if loadErr := manager.loadOrCreateAuthority(); loadErr != nil {
		return nil, loadErr
	}
	if issueErr := manager.issue(); issueErr != nil {
		return nil, issueErr
	}
	return manager, nil
}

// GetCertificate returns the current server certificate. Use it as
// tls.Config.GetCertificate, so a renewal needs no restart.
func (manager *Manager) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	return manager.current.Load(), nil
}

// RenewIfDue replaces the server certificate when it expires in less than 30
// days. It records a failure for Status and returns it. An authority that
// has expired is such a failure.
func (manager *Manager) RenewIfDue() (bool, error) {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	now := manager.now()
	// A certificate from a clock that was fast is not yet valid. Replace it.
	if now.Before(manager.serverNotBefore) {
		return true, manager.issueAndRecord()
	}
	if now.Before(manager.serverNotAfter.Add(-renewBefore)) {
		return false, nil
	}
	// A certificate that already lasts as long as the authority cannot get
	// a later end date, so a new one changes nothing.
	if now.Before(manager.authority.NotAfter) &&
		!manager.serverNotAfter.Before(manager.authority.NotAfter) {
		return false, nil
	}
	return true, manager.issueAndRecord()
}

// Status returns the expiry dates, the validity now, and the last renewal
// failure.
func (manager *Manager) Status() Status {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	fingerprint := sha256.Sum256(manager.authority.Raw)
	return Status{
		AuthorityPath:        filepath.Join(manager.dir, AuthorityCertificateFile),
		AuthorityFingerprint: hex.EncodeToString(fingerprint[:]),
		AuthorityNotAfter:    manager.authority.NotAfter,
		ServerNotAfter:       manager.serverNotAfter,
		Names:                slices.Clone(manager.names),
		Validity:             manager.validity(),
		RenewalError:         manager.renewalError,
		RenewalFailedAt:      manager.renewalFailedAt,
	}
}

// DefaultNames returns the names for a server certificate when the operator
// gave none: the hostname of the machine, localhost, and each address of the
// host that is not a loopback address.
func DefaultNames() []string {
	names := []string{"localhost"}
	if hostname, err := os.Hostname(); err == nil && hostname != "" {
		names = append(names, hostname)
	}
	addresses, err := net.InterfaceAddrs()
	if err != nil {
		return names
	}
	for _, address := range addresses {
		network, ok := address.(*net.IPNet)
		if !ok || network.IP.IsLoopback() || network.IP.IsUnspecified() {
			continue
		}
		names = append(names, network.IP.String())
	}
	// A hostname that is not a DNS name cannot be in a certificate.
	return slices.DeleteFunc(names, func(name string) bool {
		_, err := normalizeName(name)
		return err != nil
	})
}

func normalizeNames(names []string) ([]string, error) {
	normalized := make([]string, 0, len(names))
	for _, name := range names {
		found, err := normalizeName(name)
		if err != nil {
			return nil, err
		}
		normalized = append(normalized, found)
	}
	if len(normalized) == 0 {
		return nil, errors.New("a self-signed certificate needs at least one name")
	}
	// A client refuses a certificate message that is too large.
	if len(normalized) > maxNames {
		return nil, fmt.Errorf("a self-signed certificate holds at most %d names", maxNames)
	}
	slices.Sort(normalized)
	return slices.Compact(normalized), nil
}

// normalizeName accepts an IP address or a DNS hostname, and nothing else.
// A certificate holds an address in one form only, so an address with a
// zone, in brackets, with a port, or as IPv4 inside IPv6 is refused: a client
// that connects to that form would reject the certificate.
func normalizeName(name string) (string, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	if address, err := netip.ParseAddr(name); err == nil {
		if address.Zone() != "" || address.Is4In6() {
			return "", fmt.Errorf("TLS name %q: write a plain IPv4 or IPv6 address without a zone", name)
		}
		return address.String(), nil
	}
	if name == "" || len(name) > 253 {
		return "", fmt.Errorf("TLS name %q is not a DNS name or an IP address", name)
	}
	last := ""
	for label := range strings.SplitSeq(name, ".") {
		if !validLabel(label) {
			return "", fmt.Errorf("TLS name %q is not a DNS name or an IP address", name)
		}
		last = label
	}
	// A browser reads a name that ends in a number as an IPv4 address, in
	// forms such as 192.168.001.1, and then wants an address in the
	// certificate.
	if strings.Trim(last, "0123456789") == "" || strings.HasPrefix(last, "0x") {
		return "", fmt.Errorf("TLS name %q: write an IPv4 address as four plain decimal numbers", name)
	}
	return name, nil
}

func validLabel(label string) bool {
	if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
		return false
	}
	for _, character := range label {
		if (character < 'a' || character > 'z') && (character < '0' || character > '9') && character != '-' {
			return false
		}
	}
	return true
}

// validity says whether a trusting client accepts the served chain now.
func (manager *Manager) validity() string {
	now := manager.now()
	switch {
	case now.Before(manager.authority.NotBefore):
		return AuthorityNotYetValid
	case !now.Before(manager.authority.NotAfter):
		return AuthorityExpired
	case now.Before(manager.serverNotBefore):
		return ServerNotYetValid
	case !now.Before(manager.serverNotAfter):
		return ServerExpired
	}
	return Valid
}

func (manager *Manager) issueAndRecord() error {
	if err := manager.issue(); err != nil {
		manager.renewalError = err.Error()
		manager.renewalFailedAt = manager.now().UTC()
		return err
	}
	manager.renewalError = ""
	manager.renewalFailedAt = time.Time{}
	return nil
}

func (manager *Manager) loadOrCreateAuthority() error {
	certificatePath := filepath.Join(manager.dir, AuthorityCertificateFile)
	keyPath := filepath.Join(manager.dir, AuthorityKeyFile)
	certificatePEM, certificateErr := ReadAuthorityFile(certificatePath)
	keyPEM, keyErr := ReadAuthorityFile(keyPath)
	missingCertificate := errors.Is(certificateErr, os.ErrNotExist)
	missingKey := errors.Is(keyErr, os.ErrNotExist)
	switch {
	case missingCertificate && missingKey:
		return manager.createAuthority()
	case missingCertificate || missingKey:
		return incompleteAuthority()
	case certificateErr != nil || keyErr != nil:
		return fmt.Errorf("read local certificate authority: %w", errors.Join(certificateErr, keyErr))
	}
	// Only the service user reads the key, also when a copy made it wider.
	if err := os.Chmod(keyPath, 0o600); err != nil {
		return fmt.Errorf("restrict local authority key: %w", err)
	}
	certificate, key, err := ParseAuthority(certificatePEM, keyPEM)
	if err != nil {
		return err
	}
	if !manager.now().Before(certificate.NotAfter) {
		return ErrAuthorityExpired
	}
	if manager.now().Before(certificate.NotBefore) {
		return ErrAuthorityNotYetValid
	}
	manager.authority, manager.authorityKey = certificate, key
	return nil
}

func (manager *Manager) createAuthority() error {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return fmt.Errorf("create local authority key: %w", err)
	}
	serial, err := newSerial()
	if err != nil {
		return err
	}
	now := manager.now().UTC()
	hostname, _ := os.Hostname()
	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: strings.TrimSpace("Beamers local authority " + hostname)},
		NotBefore:             now.Add(-clockSkew),
		NotAfter:              now.Add(authorityLifetime),
		IsCA:                  true,
		BasicConstraintsValid: true,
		MaxPathLenZero:        true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return fmt.Errorf("create local authority certificate: %w", err)
	}
	certificate, err := x509.ParseCertificate(der)
	if err != nil {
		return fmt.Errorf("parse new local authority certificate: %w", err)
	}
	keyPEM, err := encodeKey(key)
	if err != nil {
		return err
	}
	// Write the key first. A directory with only the key is incomplete, and
	// the service then refuses to start instead of making a second authority.
	if writeErr := writeFile(filepath.Join(manager.dir, AuthorityKeyFile), keyPEM, 0o600); writeErr != nil {
		return writeErr
	}
	if writeErr := writeFile(
		filepath.Join(manager.dir, AuthorityCertificateFile), encodeCertificate(der), 0o644,
	); writeErr != nil {
		return writeErr
	}
	manager.authority, manager.authorityKey = certificate, key
	return nil
}

func (manager *Manager) issue() error {
	// One reading of the clock decides the expiry check and the dates.
	now := manager.now().UTC()
	if !now.Before(manager.authority.NotAfter) {
		return ErrAuthorityExpired
	}
	// A client rejects each certificate of an authority that is not yet
	// valid, so a new one does not help.
	if now.Before(manager.authority.NotBefore) {
		return ErrAuthorityNotYetValid
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return fmt.Errorf("create server key: %w", err)
	}
	serial, err := newSerial()
	if err != nil {
		return err
	}
	template := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: manager.names[0]},
		NotBefore:    now.Add(-clockSkew),
		NotAfter:     now.Add(serverLifetime),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	if !template.NotAfter.Before(manager.authority.NotAfter) {
		template.NotAfter = manager.authority.NotAfter
	}
	for _, name := range manager.names {
		if address := net.ParseIP(name); address != nil {
			template.IPAddresses = append(template.IPAddresses, address)
			continue
		}
		template.DNSNames = append(template.DNSNames, name)
	}
	der, err := x509.CreateCertificate(
		rand.Reader, template, manager.authority, &key.PublicKey, manager.authorityKey,
	)
	if err != nil {
		return fmt.Errorf("create server certificate: %w", err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return fmt.Errorf("parse new server certificate: %w", err)
	}
	manager.use(leaf, key)
	return nil
}

func (manager *Manager) use(leaf *x509.Certificate, key *ecdsa.PrivateKey) {
	manager.serverNotBefore = leaf.NotBefore
	manager.serverNotAfter = leaf.NotAfter
	manager.current.Store(&tls.Certificate{
		Certificate: [][]byte{leaf.Raw, manager.authority.Raw},
		PrivateKey:  key,
		Leaf:        leaf,
	})
}

func newSerial() (*big.Int, error) {
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, fmt.Errorf("create certificate serial number: %w", err)
	}
	return serial.Add(serial, big.NewInt(1)), nil
}

// ParseAuthority parses the two files of an authority. It does not read a
// file, write a file, or check the time. It accepts exactly one CERTIFICATE
// block in certificatePEM and exactly one EC PRIVATE KEY block in keyPEM,
// with only white space around each block. The certificate must be a
// certificate authority, and the key must be the key of the certificate.
// An error never contains bytes of the key.
func ParseAuthority(certificatePEM, keyPEM []byte) (*x509.Certificate, *ecdsa.PrivateKey, error) {
	certificateDER, err := onlyBlock(certificatePEM, certificateBlockType)
	if err != nil {
		return nil, nil, fmt.Errorf("parse local authority certificate: %w", err)
	}
	keyDER, err := onlyBlock(keyPEM, keyBlockType)
	if err != nil {
		return nil, nil, fmt.Errorf("parse local authority key: %w", err)
	}
	certificate, err := x509.ParseCertificate(certificateDER)
	if err != nil {
		return nil, nil, fmt.Errorf("parse local authority certificate: %w", err)
	}
	// x509.ParseECPrivateKey ignores bytes after the key structure, so the
	// structure must use all of the block.
	var keyStructure asn1.RawValue
	trailing, err := asn1.Unmarshal(keyDER, &keyStructure)
	if err != nil || len(trailing) != 0 {
		return nil, nil, errors.New("parse local authority key: the key block holds other data than one key")
	}
	key, err := x509.ParseECPrivateKey(keyDER)
	if err != nil {
		// The error of the parser can describe the key, so it is not kept.
		return nil, nil, errors.New("parse local authority key: the key is not a valid EC private key")
	}
	if !certificate.IsCA {
		return nil, nil, errors.New("local authority certificate is not a certificate authority")
	}
	if !key.PublicKey.Equal(certificate.PublicKey) {
		return nil, nil, errors.New("local authority certificate and key do not match")
	}
	return certificate, key, nil
}

// EncodeAuthority returns the canonical PEM encoding of an authority: the
// encoding that this package writes. The same certificate and key always
// give the same bytes. It refuses a part whose encoding is larger than
// MaxAuthorityFileBytes, so that an encoded authority can always be read
// again.
func EncodeAuthority(
	certificate *x509.Certificate,
	key *ecdsa.PrivateKey,
) (certificatePEM, keyPEM []byte, err error) {
	if certificate == nil || key == nil {
		return nil, nil, errors.New("encode local authority: certificate and key are required")
	}
	keyPEM, err = encodeKey(key)
	if err != nil {
		return nil, nil, err
	}
	certificatePEM = encodeCertificate(certificate.Raw)
	if len(certificatePEM) > MaxAuthorityFileBytes || len(keyPEM) > MaxAuthorityFileBytes {
		return nil, nil, fmt.Errorf("encode local authority: a part is larger than %d bytes", MaxAuthorityFileBytes)
	}
	return certificatePEM, keyPEM, nil
}

const (
	certificateBlockType = "CERTIFICATE"
	keyBlockType         = "EC PRIVATE KEY"
)

// onlyBlock returns the content of the one PEM block in encoded. It refuses
// data larger than the limit, a second block, other text, and headers.
func onlyBlock(encoded []byte, blockType string) ([]byte, error) {
	if len(encoded) > MaxAuthorityFileBytes {
		return nil, fmt.Errorf("the PEM data is larger than %d bytes", MaxAuthorityFileBytes)
	}
	if !bytes.HasPrefix(bytes.TrimSpace(encoded), []byte("-----BEGIN ")) {
		return nil, errors.New("the PEM data does not start with a PEM block")
	}
	// pem.Decode skips a damaged block and returns the next one. One
	// opening marker means that it cannot skip one.
	if bytes.Count(encoded, []byte("-----BEGIN")) != 1 {
		return nil, errors.New("the PEM data holds more than one PEM opening marker")
	}
	block, rest := pem.Decode(encoded)
	if block == nil {
		return nil, errors.New("the PEM data holds no PEM block")
	}
	if block.Type != blockType {
		return nil, fmt.Errorf("the PEM block is not of type %s", blockType)
	}
	if len(block.Headers) != 0 {
		return nil, errors.New("the PEM block has headers")
	}
	if len(bytes.TrimSpace(rest)) != 0 {
		return nil, errors.New("the PEM data holds more than one PEM block")
	}
	// The decoded block is smaller than its encoding, so the limit on the
	// encoded data also limits the block.
	return block.Bytes, nil
}

func encodeCertificate(der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: certificateBlockType, Bytes: der})
}

func encodeKey(key *ecdsa.PrivateKey) ([]byte, error) {
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, fmt.Errorf("encode private key: %w", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: keyBlockType, Bytes: der}), nil
}

// writeFile replaces path with content. The file has its final mode before
// it has content, and a reader sees the old file or the new one.
func writeFile(path string, content []byte, mode os.FileMode) error {
	temporary, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*")
	if err != nil {
		return fmt.Errorf("create %s: %w", filepath.Base(path), err)
	}
	temporaryPath := temporary.Name()
	defer func() { _ = os.Remove(temporaryPath) }()
	if err = temporary.Chmod(mode); err == nil {
		_, err = temporary.Write(content)
	}
	if err == nil {
		err = temporary.Sync()
	}
	if err = errors.Join(err, temporary.Close()); err != nil {
		return fmt.Errorf("write %s: %w", filepath.Base(path), err)
	}
	if err = os.Rename(temporaryPath, path); err != nil {
		return fmt.Errorf("install %s: %w", filepath.Base(path), err)
	}
	directory, err := os.Open(filepath.Dir(path))
	if err != nil {
		return fmt.Errorf("open directory of %s: %w", filepath.Base(path), err)
	}
	if err = errors.Join(directory.Sync(), directory.Close()); err != nil {
		return fmt.Errorf("sync directory of %s: %w", filepath.Base(path), err)
	}
	return nil
}

// ReadAuthorityFile reads one file of the authority directory. The service
// writes only regular files there, so it refuses a link, a file that is not
// regular, and a file larger than MaxAuthorityFileBytes. A missing file
// gives an error that matches os.ErrNotExist.
func ReadAuthorityFile(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", filepath.Base(path))
	}
	file, err := os.Open(path) //nolint:gosec // Fixed name under the data directory.
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	opened, err := file.Stat()
	if err != nil {
		return nil, err
	}
	// The open follows a link that replaced the file after the check.
	if !os.SameFile(info, opened) {
		return nil, fmt.Errorf("%s changed while it was read", filepath.Base(path))
	}
	content, err := io.ReadAll(io.LimitReader(file, MaxAuthorityFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(content) > MaxAuthorityFileBytes {
		return nil, fmt.Errorf("%s is larger than %d bytes", filepath.Base(path), MaxAuthorityFileBytes)
	}
	return content, nil
}

func incompleteAuthority() error {
	return fmt.Errorf(
		"%w: put the missing files back, or delete the %s directory to make a new authority",
		ErrAuthorityIncomplete, DirectoryName,
	)
}
