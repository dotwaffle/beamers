package auth

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
)

// TestRevocationWinsOverConcurrentSessionLookups proves that a session does
// not authenticate in a lookup that starts after the command that revoked it
// returned. Session lookups use the reader pool, and other requests write on
// the writer at the same time.
func TestRevocationWinsOverConcurrentSessionLookups(t *testing.T) {
	t.Parallel()
	revocations := []struct {
		name   string
		revoke func(context.Context, *Service, Account, Account, string) error
	}{
		{
			name: "sign-out",
			revoke: func(ctx context.Context, service *Service, _, _ Account, token string) error {
				return service.Sessions().SignOut(ctx, token)
			},
		},
		{
			name: "Account disable",
			revoke: func(ctx context.Context, service *Service, administrator, member Account, _ string) error {
				return service.Accounts().DisableAccount(
					ctx, administrator, member.ID, "disable-member", "access_revoked",
				)
			},
		},
		{
			name: "Administrator grant",
			revoke: func(ctx context.Context, service *Service, _, member Account, _ string) error {
				_, err := service.Administrators().GrantAdministratorAsHost(
					ctx, HostActor{User: "uid 1000"}, member.Handle, "host-grant",
				)
				return err
			},
		},
		{
			name: "recovery",
			revoke: func(ctx context.Context, service *Service, administrator, member Account, _ string) error {
				_, err := service.Recovery().IssueRecoveryToken(
					ctx, administrator, member.ID, "forgot password", "issue-recovery",
				)
				return err
			},
		},
	}
	for _, revocation := range revocations {
		t.Run(revocation.name, func(t *testing.T) {
			t.Parallel()
			service, administrator := openHostTestService(t)
			member, err := service.Accounts().CreateAccount(
				t.Context(), administrator, "Mel Member", "member correct horse battery", "create-member",
			)
			if err != nil {
				t.Fatalf("create Account: %v", err)
			}
			memberSession, err := service.Sessions().SignIn(
				t.Context(), member.Handle, "member correct horse battery", CrewSession,
			)
			if err != nil {
				t.Fatalf("sign in the member: %v", err)
			}
			administratorSession, err := service.Sessions().SignIn(
				t.Context(), administrator.Handle, "administrator password", CrewSession,
			)
			if err != nil {
				t.Fatalf("sign in the Administrator: %v", err)
			}

			const lookers = 8
			const lookupsAfterRevocation = 25
			var revoked, stop atomic.Bool
			warm := make(chan struct{}, lookers)
			failures := make(chan error, lookers+1)
			var running sync.WaitGroup
			// Writes on the writer connection during the lookups.
			running.Go(func() {
				for enabled := false; !stop.Load(); enabled = !enabled {
					if setErr := service.Profiles().SetReducedEffects(
						t.Context(), administratorSession.Token, enabled,
					); setErr != nil {
						failures <- setErr
						return
					}
				}
			})
			for range lookers {
				running.Go(func() {
					warmed, afterRevocation := false, 0
					for afterRevocation < lookupsAfterRevocation {
						startedAfterRevocation := revoked.Load()
						_, lookupErr := service.Sessions().Authenticate(t.Context(), memberSession.Token)
						switch {
						case startedAfterRevocation && lookupErr == nil:
							failures <- errors.New("a lookup after the revocation authenticated the session")
							return
						case startedAfterRevocation && !errors.Is(lookupErr, ErrInvalidSession):
							failures <- lookupErr
							return
						case startedAfterRevocation:
							afterRevocation++
						case lookupErr != nil && !errors.Is(lookupErr, ErrInvalidSession):
							// A lookup that started before the flag can
							// still see the committed revocation.
							failures <- lookupErr
							return
						case lookupErr == nil && !warmed:
							warmed = true
							warm <- struct{}{}
						}
					}
				})
			}
			for range lookers {
				select {
				case <-warm:
				case failure := <-failures:
					stop.Store(true)
					revoked.Store(true)
					running.Wait()
					t.Fatalf("look up the session before the revocation: %v", failure)
				}
			}
			revokeErr := revocation.revoke(t.Context(), service, administrator, member, memberSession.Token)
			revoked.Store(true)
			if revokeErr != nil {
				stop.Store(true)
				running.Wait()
				t.Fatalf("revoke the session: %v", revokeErr)
			}
			_, lookupErr := service.Sessions().Authenticate(t.Context(), memberSession.Token)
			stop.Store(true)
			running.Wait()
			close(failures)
			for failure := range failures {
				t.Error(failure)
			}
			if !errors.Is(lookupErr, ErrInvalidSession) {
				t.Fatalf("lookup after the revocation = %v, want %v", lookupErr, ErrInvalidSession)
			}
		})
	}
}
