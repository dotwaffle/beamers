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
//
// The order is SceneID, PeeringDB, then the generic providers in their
// configured order. The registry refuses a duplicate ID, a duplicate
// callback path and a shared issuer. The OpenID Connect adapters read the
// time from now.
func federationRegistry(config Config, now func() time.Time) (*federation.Registry, error) {
	var providers []federation.Provider
	client := federationHTTPClient(config)
	if config.SceneID != nil {
		sceneID, err := federation.NewSceneID(*config.SceneID, client)
		if err != nil {
			return nil, err
		}
		providers = append(providers, sceneID)
	}
	if config.PeeringDB != nil {
		peeringDB, err := federation.NewPeeringDB(*config.PeeringDB, client, now)
		if err != nil {
			return nil, err
		}
		providers = append(providers, peeringDB)
	}
	for _, provider := range config.OIDCProviders {
		adapter, err := federation.NewOIDC(provider, client, now)
		if err != nil {
			return nil, err
		}
		providers = append(providers, adapter)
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
