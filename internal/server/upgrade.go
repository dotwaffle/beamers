package server

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/dotwaffle/beamers/internal/auth"
	"github.com/dotwaffle/beamers/internal/operations"
)

func (application *application) upgradePreview(
	response http.ResponseWriter,
	request *http.Request,
) {
	if !requestAllowed(
		response,
		request,
		http.MethodGet,
		listenerIsLoopback(application.config.ListenerAddress),
	) {
		return
	}
	upgrade, _, _, ok := application.authenticatedUpgrade(response, request)
	if !ok {
		return
	}
	response.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(response).Encode(upgrade.Plan()); err != nil {
		application.config.Logger.ErrorContext(
			request.Context(),
			"write storage upgrade preview",
			"error",
			err,
		)
	}
}

func (application *application) upgradeApply(
	response http.ResponseWriter,
	request *http.Request,
) {
	if !requestAllowed(
		response,
		request,
		http.MethodPost,
		listenerIsLoopback(application.config.ListenerAddress),
	) {
		return
	}
	_, authentication, actor, ok := application.authenticatedUpgrade(response, request)
	if !ok {
		return
	}
	var input struct {
		Password                   string `json:"password"`
		ApproveConsequences        bool   `json:"approve_consequences"`
		AcknowledgeNoDownMigration bool   `json:"acknowledge_no_down_migration"`
		ForceLive                  bool   `json:"force_live"`
		Reason                     string `json:"reason"`
		PreviewDigest              string `json:"preview_digest"`
	}
	if err := decodeAuthJSON(response, request, &input); err != nil {
		http.Error(response, "invalid request", http.StatusBadRequest)
		return
	}
	if err := authentication.Reauthenticate(
		request.Context(),
		actor,
		input.Password,
	); errors.Is(err, auth.ErrAuthenticationFailed) {
		http.Error(response, "reauthentication failed", http.StatusUnauthorized)
		return
	} else if err != nil {
		application.config.Logger.ErrorContext(
			request.Context(),
			"storage upgrade reauthentication failed",
			"error",
			err,
		)
		http.Error(response, "reauthentication unavailable", http.StatusInternalServerError)
		return
	}
	result, err := application.applyPreparedUpgrade(
		request.Context(),
		operations.UpgradeApproval{
			ApproveConsequences:        input.ApproveConsequences,
			AcknowledgeNoDownMigration: input.AcknowledgeNoDownMigration,
			ForceLive:                  input.ForceLive,
			Reason:                     input.Reason,
			ActorAccountID:             actor.ID,
			PreviewDigest:              input.PreviewDigest,
		},
	)
	// A failed upgrade can keep its rollback Backup, so the warning comes
	// before the error.
	logAuthorityOmitted(request.Context(), application.config.Logger, result)
	if err != nil {
		application.config.Logger.ErrorContext(
			request.Context(),
			"storage upgrade failed",
			"error",
			err,
		)
		response.Header().Set("Content-Type", "application/json")
		response.WriteHeader(http.StatusConflict)
		if encodeErr := json.NewEncoder(response).Encode(struct {
			Error  string                   `json:"error"`
			Result operations.UpgradeResult `json:"result"`
		}{
			Error:  err.Error(),
			Result: result,
		}); encodeErr != nil {
			application.config.Logger.ErrorContext(
				request.Context(),
				"write failed storage upgrade result",
				"error",
				encodeErr,
			)
		}
		return
	}
	response.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(response).Encode(result); err != nil {
		application.config.Logger.ErrorContext(
			request.Context(),
			"write storage upgrade result",
			"error",
			err,
		)
	}
}

// holdUpgradeRequest runs in each upgrade request after it reads the
// prepared upgrade and before it uses the authentication service. A test
// replaces it to hold a request at that point.
var holdUpgradeRequest = func(context.Context) {}

// authenticatedUpgrade admits an Administrator to the prepared upgrade. It
// returns the upgrade and its authentication service. It reads both under
// application.mu, because an apply or a shutdown clears the service when it
// closes the upgrade.
func (application *application) authenticatedUpgrade(
	response http.ResponseWriter,
	request *http.Request,
) (*operations.Upgrade, *auth.Service, auth.Account, bool) {
	application.mu.Lock()
	upgrade := application.upgrade
	applying := application.upgradeApplying
	authentication := upgrade.Authentication()
	application.mu.Unlock()
	if upgrade == nil || applying || authentication == nil {
		http.Error(response, "upgrade is not available", http.StatusConflict)
		return nil, nil, auth.Account{}, false
	}
	holdUpgradeRequest(request.Context())
	cookie, err := sessionCookie(request)
	if err != nil {
		http.Error(response, "authentication required", http.StatusUnauthorized)
		return nil, nil, auth.Account{}, false
	}
	actor, err := authentication.Sessions().Authenticate(request.Context(), cookie.Value)
	if errors.Is(err, auth.ErrInvalidSession) {
		http.Error(response, "authentication required", http.StatusUnauthorized)
		return nil, nil, auth.Account{}, false
	}
	if err != nil {
		application.config.Logger.ErrorContext(
			request.Context(),
			"storage upgrade authentication failed",
			"error",
			err,
		)
		http.Error(response, "authentication unavailable", http.StatusInternalServerError)
		return nil, nil, auth.Account{}, false
	}
	if !actor.Administrator {
		http.Error(response, "Administrator authority required", http.StatusForbidden)
		return nil, nil, auth.Account{}, false
	}
	return upgrade, authentication, actor, true
}

// logAuthorityOmitted warns when the rollback Backup of an upgrade holds no
// local certificate authority.
func logAuthorityOmitted(ctx context.Context, logger *slog.Logger, result operations.UpgradeResult) {
	if result.AuthorityOmitted == "" {
		return
	}
	logger.WarnContext(
		ctx,
		"upgrade rollback Backup holds no local certificate authority",
		slog.String("component", "upgrade"),
		slog.String("reason", result.AuthorityOmitted),
	)
}

// logFailedDatabaseKept warns when the rollback of a failed upgrade kept
// the failed database for inspection. It logs only the path.
func logFailedDatabaseKept(ctx context.Context, logger *slog.Logger, result operations.UpgradeResult) {
	if result.FailedDatabase == "" {
		return
	}
	logger.WarnContext(
		ctx,
		"upgrade rollback kept the failed database for inspection",
		slog.String("component", "upgrade"),
		slog.String("path", result.FailedDatabase),
	)
}
