package server

import (
	"strings"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/federation"
)

func TestFederationRegistryBuildsEveryConfiguredProvider(t *testing.T) {
	t.Parallel()
	callback := func(id string) string { return "https://beamers.example/auth/federation/" + id + "/callback" }
	generic := func(id, issuer string) federation.OIDCConfig {
		return federation.OIDCConfig{
			ID: id, Label: strings.ToUpper(id), Issuer: issuer,
			ClientID: "client", ClientSecret: "secret", CallbackURL: callback(id),
		}
	}
	base := Config{
		SceneID:   &federation.Config{ClientID: "c", ClientSecret: "s", CallbackURL: callback("sceneid")},
		PeeringDB: &federation.Config{ClientID: "c", ClientSecret: "s", CallbackURL: callback("peeringdb")},
		OIDCProviders: []federation.OIDCConfig{
			generic("venue", "https://login.venue.example"),
			generic("conference", "https://login.conference.example"),
		},
	}
	registry, err := federationRegistry(base, time.Now)
	if err != nil {
		t.Fatalf("build registry: %v", err)
	}
	var ids []string
	for _, provider := range registry.Public() {
		ids = append(ids, provider.ID)
	}
	if strings.Join(ids, ",") != "sceneid,peeringdb,venue,conference" {
		t.Fatalf("provider order = %v", ids)
	}
	if found, ok := registry.ProviderForIssuer(federation.PeeringDBIssuer); !ok || found.ID() != "peeringdb" {
		t.Fatal("PeeringDB is not found by its issuer")
	}

	for name, change := range map[string]func(*Config){
		"duplicate ID": func(config *Config) {
			config.OIDCProviders = append(config.OIDCProviders, generic("venue", "https://other.example"))
		},
		"shared issuer": func(config *Config) {
			config.OIDCProviders = append(config.OIDCProviders, generic("other", "https://login.venue.example"))
		},
		"PeeringDB issuer": func(config *Config) {
			config.OIDCProviders = append(config.OIDCProviders, generic("other", federation.PeeringDBIssuer))
		},
		"reserved ID": func(config *Config) {
			config.PeeringDB = nil
			config.OIDCProviders = append(config.OIDCProviders, generic("peeringdb", "https://other.example"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			config := base
			config.OIDCProviders = append([]federation.OIDCConfig(nil), base.OIDCProviders...)
			change(&config)
			if _, err := federationRegistry(config, time.Now); err == nil {
				t.Fatal("conflicting providers accepted")
			}
		})
	}
}
