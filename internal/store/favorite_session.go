package store

import (
	"context"

	"github.com/dotwaffle/beamers/ent"
	"github.com/dotwaffle/beamers/ent/favoritesession"
)

// FavoriteSessionIDs returns one Account's private Session bookmarks.
func (view RundownReader) FavoriteSessionIDs(
	ctx context.Context,
	accountID int,
) ([]int, error) {
	if err := requireActor(ctx, "SQLite.FavoriteSessionIDs"); err != nil {
		return []int(nil), err
	}

	found, err := view.s.client.FavoriteSession.Query().
		Where(favoritesession.AccountIDEQ(accountID)).
		Select(favoritesession.FieldSessionID).
		Ints(ctx)
	if err != nil {
		return nil, opaqueError("read Favorite Sessions", err)
	}
	return found, nil
}

// SetFavoriteSession adds or removes one Account's Session bookmark.
func (view RundownReader) SetFavoriteSession(
	ctx context.Context,
	accountID int,
	sessionID int,
	favorite bool,
) error {
	if err := requireActor(ctx, "SQLite.SetFavoriteSession"); err != nil {
		return err
	}

	if !favorite {
		_, err := view.s.client.FavoriteSession.Delete().
			Where(
				favoritesession.AccountIDEQ(accountID),
				favoritesession.SessionIDEQ(sessionID),
			).
			Exec(ctx)
		if err != nil {
			return opaqueError("remove Favorite Session", err)
		}
		return nil
	}
	_, err := view.s.client.FavoriteSession.Create().
		SetAccountID(accountID).
		SetSessionID(sessionID).
		Save(ctx)
	if ent.IsConstraintError(err) {
		exists, existsErr := view.s.client.FavoriteSession.Query().
			Where(
				favoritesession.AccountIDEQ(accountID),
				favoritesession.SessionIDEQ(sessionID),
			).
			Exist(ctx)
		if existsErr != nil {
			return opaqueError("verify duplicate Favorite Session", existsErr)
		}
		if exists {
			return nil
		}
	}
	if err != nil {
		return opaqueError("add Favorite Session", err)
	}
	return nil
}
