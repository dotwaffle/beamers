package auth

// AccountsService groups the Account bootstrap, registration, and administration operations.
type AccountsService struct{ s *Service }

// Accounts returns the Accounts view of the authentication Service.
func (service *Service) Accounts() AccountsService { return AccountsService{s: service} }

// ProfilesService groups the Account profile and preference operations.
type ProfilesService struct{ s *Service }

// Profiles returns the Profiles view of the authentication Service.
func (service *Service) Profiles() ProfilesService { return ProfilesService{s: service} }

// SessionsService groups the sign-in, sign-out, and Session validation operations.
type SessionsService struct{ s *Service }

// Sessions returns the Sessions view of the authentication Service.
func (service *Service) Sessions() SessionsService { return SessionsService{s: service} }

// CredentialsService groups the password and WebAuthn credential operations.
type CredentialsService struct{ s *Service }

// Credentials returns the Credentials view of the authentication Service.
func (service *Service) Credentials() CredentialsService { return CredentialsService{s: service} }

// RecoveryService groups the recovery code, recovery token, and host recovery operations.
type RecoveryService struct{ s *Service }

// Recovery returns the Recovery view of the authentication Service.
func (service *Service) Recovery() RecoveryService { return RecoveryService{s: service} }

// AdministratorsService groups the operations that grant and revoke the Administrator role.
type AdministratorsService struct{ s *Service }

// Administrators returns the Administrators view of the authentication Service.
func (service *Service) Administrators() AdministratorsService {
	return AdministratorsService{s: service}
}

// FederationService groups the federated identity link and sign-in operations.
type FederationService struct{ s *Service }

// Federation returns the Federation view of the authentication Service.
func (service *Service) Federation() FederationService { return FederationService{s: service} }

// ProofsService groups the operations that create and check fresh proofs.
type ProofsService struct{ s *Service }

// Proofs returns the Proofs view of the authentication Service.
func (service *Service) Proofs() ProofsService { return ProofsService{s: service} }
