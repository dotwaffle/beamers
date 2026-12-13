package store

// AccessReader groups the reads and direct writes for Accounts, Credentials, sessions, and host recovery.
type AccessReader struct{ s *SQLite }

// Access returns the Access view of the installation.
func (installationStore *SQLite) Access() AccessReader { return AccessReader{s: installationStore} }

// ThemesReader groups the reads for installation and Event theme revisions.
type ThemesReader struct{ s *SQLite }

// Themes returns the Themes view of the installation.
func (installationStore *SQLite) Themes() ThemesReader { return ThemesReader{s: installationStore} }

// PresentationReader groups the reads for Presentation submissions.
type PresentationReader struct{ s *SQLite }

// Presentation returns the Presentation view of the installation.
func (installationStore *SQLite) Presentation() PresentationReader {
	return PresentationReader{s: installationStore}
}
