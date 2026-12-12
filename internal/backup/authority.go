package backup

import (
	"bytes"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/dotwaffle/beamers/internal/localtls"
)

// authorityName is the archive entry of the local certificate authority.
const authorityName = "authority/bundle.pem"

// AuthorityEntry identifies the authority entry of a Full-Fidelity archive.
// The entry is the canonical PEM encoding of the authority certificate,
// followed by the canonical PEM encoding of its private key.
type AuthorityEntry struct {
	SHA256    string `json:"sha256"`
	SizeBytes int64  `json:"size_bytes"`
}

// AuthorityState is the state of the local certificate authority of a host.
type AuthorityState string

const (
	// AuthorityAbsent means the host has no authority: no tls directory, or
	// a tls directory with neither authority file.
	AuthorityAbsent AuthorityState = "absent"
	// AuthorityValid means the host has an authority that ParseAuthority
	// accepts. The time is not checked.
	AuthorityValid AuthorityState = "valid"
	// AuthorityUnusable means the host has authority files that cannot be
	// used. The reason says why.
	AuthorityUnusable AuthorityState = "unusable"
)

// HostAuthority is the result of InspectAuthority. Its String method shows
// the state and the reason, never the key.
type HostAuthority struct {
	State AuthorityState
	// Reason says why the authority is unusable. It names files and errors,
	// never their content.
	Reason string

	parts authorityParts
}

// authorityParts is a parsed authority with its canonical encoding.
type authorityParts struct {
	certificate    *x509.Certificate
	certificatePEM []byte
	keyPEM         []byte
}

// String returns the state and the reason, without key material.
func (authority HostAuthority) String() string {
	if authority.Reason == "" {
		return string(authority.State)
	}
	return string(authority.State) + ": " + authority.Reason
}

// GoString keeps the key out of the %#v form.
func (authority HostAuthority) GoString() string {
	return fmt.Sprintf("backup.HostAuthority{State: %q, Reason: %q}", authority.State, authority.Reason)
}

// Format writes the String form, or the GoString form for %#v. With this
// method no format verb, such as %x or %d, can write the key bytes.
func (authority HostAuthority) Format(state fmt.State, verb rune) {
	if verb == 'v' && state.Flag('#') {
		_, _ = io.WriteString(state, authority.GoString())
		return
	}
	_, _ = io.WriteString(state, authority.String())
}

// Format writes only the size of the encoding, so that no format verb can
// write the key bytes.
func (parts authorityParts) Format(state fmt.State, _ rune) {
	_, _ = fmt.Fprintf(state, "authorityParts{%d bytes}", len(parts.certificatePEM)+len(parts.keyPEM))
}

// SHA256 returns the SHA-256 of the canonical bundle in hexadecimal, or an
// empty string when the authority is not valid.
func (authority HostAuthority) SHA256() string {
	if authority.State != AuthorityValid {
		return ""
	}
	return authority.parts.sha256()
}

func (parts authorityParts) bundle() []byte {
	bundle := make([]byte, 0, len(parts.certificatePEM)+len(parts.keyPEM))
	bundle = append(bundle, parts.certificatePEM...)
	return append(bundle, parts.keyPEM...)
}

func (parts authorityParts) sha256() string {
	sum := sha256.Sum256(parts.bundle())
	return hex.EncodeToString(sum[:])
}

// InspectAuthority reports the state of the local certificate authority in
// the tls directory of dataDir. It reads two small files and writes nothing.
// A file that cannot be read is unusable, never absent.
func InspectAuthority(dataDir string) HostAuthority {
	directory := filepath.Join(dataDir, localtls.DirectoryName)
	info, err := os.Lstat(directory)
	if errors.Is(err, os.ErrNotExist) {
		return HostAuthority{State: AuthorityAbsent}
	}
	if err != nil {
		return unusableAuthority("inspect the %s directory: %v", localtls.DirectoryName, err)
	}
	if !info.IsDir() {
		return unusableAuthority("%s is a link or is not a directory", localtls.DirectoryName)
	}
	certificatePath := filepath.Join(directory, localtls.AuthorityCertificateFile)
	keyPath := filepath.Join(directory, localtls.AuthorityKeyFile)
	_, certificateErr := os.Lstat(certificatePath)
	_, keyErr := os.Lstat(keyPath)
	certificateMissing := errors.Is(certificateErr, os.ErrNotExist)
	keyMissing := errors.Is(keyErr, os.ErrNotExist)
	switch {
	case certificateMissing && keyMissing:
		return HostAuthority{State: AuthorityAbsent}
	case certificateMissing:
		return unusableAuthority("the %s directory has no %s", localtls.DirectoryName, localtls.AuthorityCertificateFile)
	case keyMissing:
		return unusableAuthority("the %s directory has no %s", localtls.DirectoryName, localtls.AuthorityKeyFile)
	}
	certificatePEM, err := localtls.ReadAuthorityFile(certificatePath)
	if err != nil {
		return unusableAuthority("read %s: %v", localtls.AuthorityCertificateFile, err)
	}
	keyPEM, err := localtls.ReadAuthorityFile(keyPath)
	if err != nil {
		return unusableAuthority("read %s: %v", localtls.AuthorityKeyFile, err)
	}
	parts, err := parseAuthorityParts(certificatePEM, keyPEM)
	if err != nil {
		return unusableAuthority("%v", err)
	}
	return HostAuthority{State: AuthorityValid, parts: parts}
}

func unusableAuthority(format string, arguments ...any) HostAuthority {
	return HostAuthority{State: AuthorityUnusable, Reason: fmt.Sprintf(format, arguments...)}
}

// parseAuthorityParts parses an authority and returns its canonical form.
func parseAuthorityParts(certificatePEM, keyPEM []byte) (authorityParts, error) {
	certificate, key, err := localtls.ParseAuthority(certificatePEM, keyPEM)
	if err != nil {
		return authorityParts{}, err
	}
	canonicalCertificate, canonicalKey, err := localtls.EncodeAuthority(certificate, key)
	if err != nil {
		return authorityParts{}, err
	}
	return authorityParts{
		certificate:    certificate,
		certificatePEM: canonicalCertificate,
		keyPEM:         canonicalKey,
	}, nil
}

// parseAuthorityBundle parses the authority entry of an archive. The entry
// must be equal to its own canonical encoding, so it holds no other bytes.
func parseAuthorityBundle(bundle []byte) (authorityParts, error) {
	if len(bundle) > localtls.MaxAuthorityBundleBytes {
		return authorityParts{}, errors.New("backup authority entry exceeds size limit")
	}
	block, rest := pem.Decode(bundle)
	if block == nil {
		return authorityParts{}, errors.New("backup authority entry holds no PEM block")
	}
	certificatePEM := bundle[:len(bundle)-len(rest)]
	parts, err := parseAuthorityParts(certificatePEM, rest)
	if err != nil {
		return authorityParts{}, fmt.Errorf("backup authority entry is invalid: %w", err)
	}
	if !bytes.Equal(parts.bundle(), bundle) {
		return authorityParts{}, errors.New("backup authority entry is not in canonical form")
	}
	return parts, nil
}

// AuthoritySource says which authority a Restore installs.
type AuthoritySource string

const (
	// AuthorityFromHost keeps the authority of the host. It wins when the
	// host has one.
	AuthorityFromHost AuthoritySource = "host"
	// AuthorityFromArchive installs the authority of the archive on a host
	// that has none.
	AuthorityFromArchive AuthoritySource = "archive"
	// AuthorityFromNone installs no authority. Self-signed mode makes a new
	// one at the next start.
	AuthorityFromNone AuthoritySource = "none"
)

// authorityValidityWarning returns a warning when the certificate is not
// valid at now, or an empty string. Self-signed mode refuses to start with
// such an authority, but a Restore does not stop for it.
func authorityValidityWarning(certificate *x509.Certificate, now time.Time) string {
	if certificate == nil {
		return ""
	}
	var problem string
	switch {
	case now.Before(certificate.NotBefore):
		problem = "is not yet valid"
	case !now.Before(certificate.NotAfter):
		problem = "has expired"
	default:
		return ""
	}
	return fmt.Sprintf(
		"the local certificate authority %s, so self-signed mode refuses to start with it. "+
			"Correct the clock of the host if it is wrong. "+
			"Otherwise replace the authority: stop the service, delete the %s directory of the data directory, "+
			"start the service, and install the new authority on each device",
		problem, localtls.DirectoryName,
	)
}
