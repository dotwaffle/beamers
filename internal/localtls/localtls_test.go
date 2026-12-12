package localtls

import (
	"crypto/x509"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"
)

// testClock is a clock that a test moves.
type testClock struct{ now time.Time }

func (clock *testClock) Now() time.Time { return clock.now }

func newTestClock() *testClock {
	return &testClock{now: time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)}
}

var testNames = []string{"beamers.venue.test"}

func openAuthority(t *testing.T, dir string, clock *testClock) *Manager {
	t.Helper()
	manager, err := Open(dir, testNames, clock.Now)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	return manager
}

// verify checks the served chain against the authority file on disk, for one
// name at the time of the clock, as a device that trusts the authority does.
func verify(t *testing.T, dir string, manager *Manager, clock *testClock, name string) error {
	t.Helper()
	certificate, err := manager.GetCertificate(nil)
	if err != nil || certificate == nil {
		t.Fatalf("current certificate = %v, %v", certificate, err)
	}
	authorityPEM, err := os.ReadFile(filepath.Join(dir, AuthorityCertificateFile))
	if err != nil {
		t.Fatalf("read authority: %v", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(authorityPEM) {
		t.Fatal("load authority")
	}
	_, err = certificate.Leaf.Verify(x509.VerifyOptions{
		DNSName: name, Roots: roots, CurrentTime: clock.Now(),
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	})
	return err
}

func TestOpenCreatesAnAuthorityAndIssuesAServerCertificate(t *testing.T) {
	clock := newTestClock()
	dir := filepath.Join(t.TempDir(), DirectoryName)
	manager, err := Open(dir, []string{"Beamers.Venue.Test", "192.0.2.7", "beamers.venue.test", "2001:DB8::1"}, clock.Now)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	status := manager.Status()
	if !slices.Equal(status.Names, []string{"192.0.2.7", "2001:db8::1", "beamers.venue.test"}) {
		t.Fatalf("names = %v", status.Names)
	}
	if got := status.AuthorityNotAfter.Sub(clock.Now()); got != authorityLifetime {
		t.Fatalf("authority lifetime = %v, want %v", got, authorityLifetime)
	}
	if got := status.ServerNotAfter.Sub(clock.Now()); got != serverLifetime {
		t.Fatalf("server certificate lifetime = %v, want %v", got, serverLifetime)
	}
	if status.Validity != Valid || status.RenewalError != "" {
		t.Fatalf("status = %+v", status)
	}
	for _, name := range []string{"beamers.venue.test", "192.0.2.7", "2001:db8::1"} {
		if err = verify(t, dir, manager, clock, name); err != nil {
			t.Fatalf("verify %s: %v", name, err)
		}
	}
	if err = verify(t, dir, manager, clock, "other.test"); err == nil {
		t.Fatal("the certificate is valid for a name that was not configured")
	}

	// Only the authority is on disk, and only the service user reads its key.
	for name, want := range map[string]os.FileMode{
		"":                       os.ModeDir | 0o700,
		AuthorityKeyFile:         0o600,
		AuthorityCertificateFile: 0o644,
	} {
		info, statErr := os.Stat(filepath.Join(dir, name))
		if statErr != nil {
			t.Fatalf("stat %q: %v", name, statErr)
		}
		if info.Mode() != want {
			t.Errorf("mode of %q = %v, want %v", name, info.Mode(), want)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 2 {
		t.Fatalf("directory entries = %d, %v; want the two authority files", len(entries), err)
	}
}

func TestARestartKeepsTheAuthorityAndIssuesANewServerCertificate(t *testing.T) {
	clock := newTestClock()
	dir := filepath.Join(t.TempDir(), DirectoryName)
	first := openAuthority(t, dir, clock)
	before, _ := first.GetCertificate(nil)
	keyPath := filepath.Join(dir, AuthorityKeyFile)
	// A copy can leave the key readable by other users.
	if err := os.Chmod(keyPath, 0o644); err != nil {
		t.Fatalf("widen authority key: %v", err)
	}

	clock.now = clock.now.Add(24 * time.Hour)
	second, err := Open(dir, []string{"other.venue.test"}, clock.Now)
	if err != nil {
		t.Fatalf("open again: %v", err)
	}
	after, _ := second.GetCertificate(nil)
	if second.Status().AuthorityFingerprint != first.Status().AuthorityFingerprint {
		t.Fatal("a restart replaced the authority")
	}
	if before.Leaf.SerialNumber.Cmp(after.Leaf.SerialNumber) == 0 {
		t.Fatal("a restart kept the server certificate")
	}
	if err = verify(t, dir, second, clock, "other.venue.test"); err != nil {
		t.Fatalf("verify the certificate for the new name: %v", err)
	}
	if info, statErr := os.Stat(keyPath); statErr != nil || info.Mode() != 0o600 {
		t.Fatalf("authority key mode = %v, %v; want 0600", info, statErr)
	}
}

func TestRenewalReplacesTheCertificateInMemory(t *testing.T) {
	clock := newTestClock()
	dir := filepath.Join(t.TempDir(), DirectoryName)
	manager := openAuthority(t, dir, clock)
	original := manager.Status()

	// The certificate is not renewed while more than 30 days remain.
	clock.now = original.ServerNotAfter.Add(-renewBefore - time.Second)
	if renewed, err := manager.RenewIfDue(); renewed || err != nil {
		t.Fatalf("renewal with more than 30 days left = %t, %v", renewed, err)
	}
	// It is renewed when 30 days remain, without a restart.
	clock.now = original.ServerNotAfter.Add(-renewBefore)
	if renewed, err := manager.RenewIfDue(); !renewed || err != nil {
		t.Fatalf("renewal with 30 days left = %t, %v", renewed, err)
	}
	renewed := manager.Status()
	if got := renewed.ServerNotAfter.Sub(clock.Now()); got != serverLifetime ||
		renewed.AuthorityFingerprint != original.AuthorityFingerprint {
		t.Fatalf("renewed status = %+v", renewed)
	}
	if err := verify(t, dir, manager, clock, "beamers.venue.test"); err != nil {
		t.Fatalf("verify the renewed certificate: %v", err)
	}
	// A renewal writes no file.
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 2 {
		t.Fatalf("directory entries after a renewal = %d, %v; want the two authority files", len(entries), err)
	}
}

func TestOpenRefusesADamagedAuthority(t *testing.T) {
	clock := newTestClock()
	for _, removed := range []string{AuthorityCertificateFile, AuthorityKeyFile} {
		dir := filepath.Join(t.TempDir(), DirectoryName)
		openAuthority(t, dir, clock)
		if err := os.Remove(filepath.Join(dir, removed)); err != nil {
			t.Fatalf("remove %s: %v", removed, err)
		}
		// A second authority would break the trust of each device, so the
		// service does not make one.
		if _, err := Open(dir, testNames, clock.Now); !errors.Is(err, ErrAuthorityIncomplete) {
			t.Fatalf("open without %s error = %v, want %v", removed, err, ErrAuthorityIncomplete)
		}
	}

	// A link in the place of an authority file is not followed.
	linked := filepath.Join(t.TempDir(), DirectoryName)
	openAuthority(t, linked, clock)
	keyPath := filepath.Join(linked, AuthorityKeyFile)
	moved := filepath.Join(t.TempDir(), "key.pem")
	if err := os.Rename(keyPath, moved); err != nil {
		t.Fatalf("move authority key: %v", err)
	}
	if err := os.Symlink(moved, keyPath); err != nil {
		t.Fatalf("link authority key: %v", err)
	}
	if _, err := Open(linked, testNames, clock.Now); err == nil {
		t.Fatal("open followed a link in the place of the authority key")
	}

	// A key that belongs to a different authority is refused.
	mixed, other := filepath.Join(t.TempDir(), DirectoryName), filepath.Join(t.TempDir(), DirectoryName)
	openAuthority(t, mixed, clock)
	openAuthority(t, other, clock)
	otherKey, err := os.ReadFile(filepath.Join(other, AuthorityKeyFile))
	if err != nil {
		t.Fatalf("read other key: %v", err)
	}
	if err = os.WriteFile(filepath.Join(mixed, AuthorityKeyFile), otherKey, 0o600); err != nil {
		t.Fatalf("write other key: %v", err)
	}
	if _, err = Open(mixed, testNames, clock.Now); err == nil {
		t.Fatal("open accepted an authority key that does not match the certificate")
	}

	expired := filepath.Join(t.TempDir(), DirectoryName)
	openAuthority(t, expired, clock)
	clock.now = clock.now.Add(authorityLifetime)
	if _, err = Open(expired, testNames, clock.Now); !errors.Is(err, ErrAuthorityExpired) {
		t.Fatalf("open with an expired authority error = %v, want %v", err, ErrAuthorityExpired)
	}
	// The clock of the host was fast when it made the authority.
	clock.now = clock.now.Add(-authorityLifetime - time.Hour)
	if _, err = Open(expired, testNames, clock.Now); !errors.Is(err, ErrAuthorityNotYetValid) {
		t.Fatalf("open before the authority is valid error = %v, want %v", err, ErrAuthorityNotYetValid)
	}
}

// TestStatusReportsTheValidityNow proves that the status does not wait for a
// renewal check: it says at each read whether a device accepts the chain.
func TestStatusReportsTheValidityNow(t *testing.T) {
	clock := newTestClock()
	dir := filepath.Join(t.TempDir(), DirectoryName)
	manager := openAuthority(t, dir, clock)
	issued := clock.now
	authorityNotAfter := manager.Status().AuthorityNotAfter
	steps := []struct {
		name string
		now  time.Time
		want string
	}{
		{"at issue", issued, Valid},
		{"clock corrected to before the authority", issued.Add(-time.Hour), AuthorityNotYetValid},
		{"server certificate expired", issued.Add(serverLifetime + time.Second), ServerExpired},
		{"authority expired", authorityNotAfter.Add(time.Second), AuthorityExpired},
	}
	for _, step := range steps {
		clock.now = step.now
		if got := manager.Status().Validity; got != step.want {
			t.Errorf("%s: validity = %q, want %q", step.name, got, step.want)
		}
		if accepted := verify(t, dir, manager, clock, "beamers.venue.test") == nil; accepted != (step.want == Valid) {
			t.Errorf("%s: a device accepts the chain = %t, validity = %q", step.name, accepted, step.want)
		}
	}

	// A server certificate from a fast clock is not yet valid after the
	// clock is corrected. The status says so, and the next check replaces it.
	clock.now = issued.Add(time.Hour)
	if renewed, err := manager.RenewIfDue(); renewed || err != nil {
		t.Fatalf("renewal of a new certificate = %t, %v", renewed, err)
	}
	clock.now = issued.Add(serverLifetime - renewBefore)
	if renewed, err := manager.RenewIfDue(); !renewed || err != nil {
		t.Fatalf("renewal = %t, %v", renewed, err)
	}
	clock.now = clock.now.Add(-2 * time.Hour)
	if got := manager.Status().Validity; got != ServerNotYetValid {
		t.Fatalf("validity after the clock was corrected = %q, want %q", got, ServerNotYetValid)
	}
	if renewed, err := manager.RenewIfDue(); !renewed || err != nil {
		t.Fatalf("renewal of a certificate that is not yet valid = %t, %v", renewed, err)
	}
	if got := manager.Status().Validity; got != Valid {
		t.Fatalf("validity after the renewal = %q, want %q", got, Valid)
	}
}

func TestRenewalStopsAtTheAuthorityExpiry(t *testing.T) {
	clock := newTestClock()
	dir := filepath.Join(t.TempDir(), DirectoryName)
	manager := openAuthority(t, dir, clock)
	authorityNotAfter := manager.Status().AuthorityNotAfter

	// A certificate never outlives its authority.
	clock.now = authorityNotAfter.Add(-24 * time.Hour)
	if renewed, err := manager.RenewIfDue(); !renewed || err != nil {
		t.Fatalf("renewal one day before the authority expiry = %t, %v", renewed, err)
	}
	if got := manager.Status().ServerNotAfter; !got.Equal(authorityNotAfter) {
		t.Fatalf("server certificate expires %v, want the authority expiry %v", got, authorityNotAfter)
	}
	last, _ := manager.GetCertificate(nil)
	// A new certificate cannot last longer, so the service makes none.
	clock.now = clock.now.Add(time.Hour)
	if renewed, err := manager.RenewIfDue(); renewed || err != nil {
		t.Fatalf("renewal of a certificate that cannot last longer = %t, %v", renewed, err)
	}
	// After the expiry, the renewal fails, the status reports it, and the
	// last certificate stays.
	clock.now = authorityNotAfter
	if renewed, err := manager.RenewIfDue(); !renewed || !errors.Is(err, ErrAuthorityExpired) {
		t.Fatalf("renewal after the authority expiry = %t, %v; want %v", renewed, err, ErrAuthorityExpired)
	}
	current, _ := manager.GetCertificate(nil)
	status := manager.Status()
	if current.Leaf.SerialNumber.Cmp(last.Leaf.SerialNumber) != 0 ||
		status.RenewalError == "" || !status.RenewalFailedAt.Equal(clock.Now()) {
		t.Fatalf("status after the authority expiry = %+v", status)
	}

	// A renewal under an authority that is not yet valid also fails.
	early := openAuthority(t, filepath.Join(t.TempDir(), DirectoryName), clock)
	clock.now = clock.now.Add(-time.Hour)
	if renewed, err := early.RenewIfDue(); !renewed || !errors.Is(err, ErrAuthorityNotYetValid) {
		t.Fatalf("renewal before the authority is valid = %t, %v; want %v", renewed, err, ErrAuthorityNotYetValid)
	}
}

func TestNamesAreAnIPAddressOrADNSName(t *testing.T) {
	refused := []string{
		"", "bad name", "fe80::1%eth0", "[2001:db8::1]", "[192.0.2.7]", "::ffff:127.0.0.1",
		"beamers.venue.test:8443", "192.0.2.7:8443", "https://beamers.venue.test", "beamers_venue.test",
		"-beamers.test", "beamers..test", "*.venue.test",
		"192.168.001.1", "192.168.1", "beamers.123", "10.0.0.0x1",
	}
	for _, name := range refused {
		if got, err := normalizeNames([]string{name}); err == nil {
			t.Errorf("the name %q was accepted as %v", name, got)
		}
	}
	if _, err := normalizeNames(nil); err == nil {
		t.Error("no name was accepted")
	}
	many := make([]string, 0, maxNames+1)
	for index := range maxNames + 1 {
		many = append(many, "host"+strconv.Itoa(index)+".venue.test")
	}
	if _, err := normalizeNames(many); err == nil {
		t.Errorf("%d names were accepted", len(many))
	}
	if _, err := normalizeNames(many[:maxNames]); err != nil {
		t.Errorf("%d names were refused: %v", maxNames, err)
	}
	names := DefaultNames()
	if !slices.Contains(names, "localhost") {
		t.Fatalf("default names = %v, want localhost in them", names)
	}
	if _, err := normalizeNames(names); err != nil {
		t.Fatalf("default names are not valid: %v", err)
	}
}
