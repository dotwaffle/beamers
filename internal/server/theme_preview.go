package server

import (
	"bytes"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/dotwaffle/beamers/internal/displays"
	"github.com/dotwaffle/beamers/internal/eventthemes"
	"github.com/dotwaffle/beamers/internal/themevalue"
)

// displayPreview serves the Display document of one Event Theme Revision
// and Display variant (ADR 0064, D1). The Event Theme page embeds it in a
// sandboxed frame. Only a successful response allows framing, and only by
// this origin.
func (handlers eventThemeHandlers) displayPreview(response http.ResponseWriter, request *http.Request) {
	actor, ok := handlers.browser.browserAccount(response, request)
	if !ok {
		return
	}
	if request.Method != http.MethodGet && request.Method != http.MethodHead {
		frontendMethodNotAllowed(response, http.MethodGet+", "+http.MethodHead)
		return
	}
	eventID, err := positivePathID(request, "eventID")
	if err != nil {
		http.NotFound(response, request)
		return
	}
	query := request.URL.Query()
	variant := query.Get("variant")
	if variant == "" {
		variant = themevalue.VariantEventOverview
	}
	if !slices.Contains(themevalue.EventVariants(), variant) {
		http.Error(response, "Unknown Display variant.", http.StatusBadRequest)
		return
	}
	// The Revision is required, so no read happens before Preview checks
	// the authority of the actor.
	revisionID, err := nonnegativeThemeID(query.Get("revision"))
	if err != nil {
		http.Error(response, "Theme Revision must be a non-negative integer.", http.StatusBadRequest)
		return
	}
	ctx := request.Context()
	preview, err := handlers.themes.Preview(ctx, actor, eventID, revisionID)
	switch {
	case errors.Is(err, eventthemes.ErrProducerRequired):
		http.Error(response, "Producer authority required", http.StatusForbidden)
		return
	case errors.Is(err, eventthemes.ErrRevisionNotFound):
		http.Error(response, "Theme Revision not found.", http.StatusNotFound)
		return
	case err != nil:
		handlers.browser.frontendError(response, request, "preview Event Theme", err)
		return
	}
	document, err := displays.ThemePreview( //nolint:contextcheck // Generated templ closures receive context when rendered.
		preview.Variants[variant], variant, time.Now(),
	)
	if err != nil {
		handlers.browser.frontendError(response, request, "compose Display Theme Preview", err)
		return
	}
	var body bytes.Buffer
	if err = document.Render(ctx, &body); err != nil {
		handlers.browser.frontendError(response, request, "render Display Theme Preview", err)
		return
	}
	allowSameOriginFraming(response)
	response.Header().Set("Cache-Control", "no-store")
	response.Header().Set("Content-Type", "text/html; charset=utf-8")
	response.WriteHeader(http.StatusOK)
	if request.Method == http.MethodHead {
		return
	}
	_, _ = response.Write(body.Bytes())
}

// allowSameOriginFraming lets this origin frame the response. It changes
// only the frame-ancestors directive of the protection headers.
func allowSameOriginFraming(response http.ResponseWriter) {
	header := response.Header()
	if policy := header.Get("Content-Security-Policy"); policy != "" {
		header.Set("Content-Security-Policy", strings.Replace(
			policy, "frame-ancestors 'none'", "frame-ancestors 'self'", 1,
		))
	}
	header.Set("X-Frame-Options", "SAMEORIGIN")
}
