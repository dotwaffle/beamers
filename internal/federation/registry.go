package federation

import (
	"errors"
	"fmt"
)

// Registry is the validated set of configured providers. It keeps the order
// of configuration. A nil Registry has no provider.
type Registry struct {
	providers []Provider
	byID      map[string]Provider
}

// NewRegistry validates the whole set of providers. It refuses a provider
// without a valid ID, a duplicate ID, a callback path other than the
// canonical path of its ID, and two providers with the same issuer.
func NewRegistry(providers ...Provider) (*Registry, error) {
	registry := &Registry{byID: make(map[string]Provider, len(providers))}
	issuers := make(map[string]string, len(providers))
	paths := make(map[string]string, len(providers))
	for _, provider := range providers {
		if provider == nil {
			return nil, errors.New("federation provider is missing")
		}
		id := provider.ID()
		if !ValidProviderID(id) {
			return nil, fmt.Errorf("federation provider ID %q is invalid", id)
		}
		if _, found := registry.byID[id]; found {
			return nil, fmt.Errorf("federation provider ID %q is configured more than once", id)
		}
		path := provider.CallbackPath()
		if path != CallbackPath(id) {
			return nil, fmt.Errorf("federation provider %q does not use its canonical callback path", id)
		}
		if other, found := paths[path]; found {
			return nil, fmt.Errorf("federation providers %q and %q use the same callback path", other, id)
		}
		issuer := provider.Issuer()
		if issuer == "" {
			return nil, fmt.Errorf("federation provider %q has no issuer", id)
		}
		if other, found := issuers[issuer]; found {
			return nil, fmt.Errorf("federation providers %q and %q use the same issuer", other, id)
		}
		issuers[issuer] = id
		paths[path] = id
		registry.byID[id] = provider
		registry.providers = append(registry.providers, provider)
	}
	return registry, nil
}

// Providers returns the providers in the order of configuration.
func (registry *Registry) Providers() []Provider {
	if registry == nil {
		return nil
	}
	return registry.providers
}

// Provider returns the provider with an ID.
func (registry *Registry) Provider(id string) (Provider, bool) {
	if registry == nil {
		return nil, false
	}
	provider, found := registry.byID[id]
	return provider, found
}

// ProviderForIssuer returns the configured provider of an issuer.
func (registry *Registry) ProviderForIssuer(issuer string) (Provider, bool) {
	for _, provider := range registry.Providers() {
		if provider.Issuer() == issuer {
			return provider, true
		}
	}
	return nil, false
}

// Public returns the browser descriptions in the order of configuration.
func (registry *Registry) Public() []PublicProvider {
	providers := registry.Providers()
	result := make([]PublicProvider, 0, len(providers))
	for _, provider := range providers {
		result = append(result, provider.Public())
	}
	return result
}
