package auth

import (
	"context"

	"github.com/dotwaffle/beamers/internal/store"
)

// SessionPurpose is what a session can do. The zero value is PublicSession.
type SessionPurpose int

const (
	// PublicSession has the authority of an attendee: Favorite Sessions,
	// Entries, uploads and Votes. Its Account carries no Administrator
	// authority and no Event Grants, whatever the Account holds.
	PublicSession SessionPurpose = iota
	// CrewSession carries the full authority of its Account. Issue it only
	// after an authentication over a transport that permits Crew access.
	CrewSession
)

type requireCrewSessionKey struct{}

// RequireCrewSession returns a context in which Authenticate and
// AuthenticatePreviouslyValidated accept only a Crew session. The server
// sets it for each Crew route, so a public session is the same as no session
// there.
func RequireCrewSession(ctx context.Context) context.Context {
	return context.WithValue(ctx, requireCrewSessionKey{}, true)
}

func crewSessionRequired(ctx context.Context) bool {
	required, _ := ctx.Value(requireCrewSessionKey{}).(bool)
	return required
}

// sessionAccount returns the Account of a session with the authority that
// the purpose of the session permits.
func sessionAccount(found store.AccountCredential, purpose SessionPurpose) Account {
	authenticated := account(found)
	if purpose != CrewSession {
		authenticated.CrewAuthorityWithheld = found.Administrator || len(found.EventRoles) != 0
		authenticated.Administrator = false
		authenticated.EventRoles = nil
		authenticated.EventNames = nil
		authenticated.EventScopes = nil
	}
	return authenticated
}

func storedPurpose(found store.AccountCredential) SessionPurpose {
	if found.SessionCrew {
		return CrewSession
	}
	return PublicSession
}
