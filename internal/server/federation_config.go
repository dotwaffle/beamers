package server

import (
	"net/http"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/dotwaffle/beamers/internal/federation"
)

// federationClientTimeout bounds each outbound request to an identity
// provider.
const federationClientTimeout = 5 * time.Second

// federationRegistry builds and validates every configured identity
// provider before a route registers. An adapter makes no request here, so
// startup does not depend on a provider.
func federationRegistry(config Config) (*federation.Registry, error) {
	var providers []federation.Provider
	if config.SceneID != nil {
		sceneID, err := federation.NewSceneID(*config.SceneID, federationHTTPClient(config))
		if err != nil {
			return nil, err
		}
		providers = append(providers, sceneID)
	}
	return federation.NewRegistry(providers...)
}

func federationHTTPClient(config Config) *http.Client {
	transport := otelhttp.NewTransport(
		http.DefaultTransport,
		otelhttp.WithTracerProvider(config.TracerProvider),
		otelhttp.WithMeterProvider(config.MeterProvider),
		otelhttp.WithPropagators(config.Propagator),
	)
	return &http.Client{Transport: transport, Timeout: federationClientTimeout}
}
