package auth

// AccountsService groups the Account bootstrap, registration, and administration operations.
type AccountsService struct{ s *Service }

// Accounts returns the Accounts view of the authentication Service.
func (service *Service) Accounts() AccountsService { return AccountsService{s: service} }

// ProfilesService groups the Account profile and preference operations.
type ProfilesService struct{ s *Service }

// Profiles returns the Profiles view of the authentication Service.
func (service *Service) Profiles() ProfilesService { return ProfilesService{s: service} }
