package federation

import (
	"context"
	"strings"
	"testing"
)

type stubProvider struct {
	id, issuer, callbackPath string
}

func (provider stubProvider) ID() string           { return provider.id }
func (provider stubProvider) Issuer() string       { return provider.issuer }
func (provider stubProvider) CallbackPath() string { return provider.callbackPath }
func (provider stubProvider) Public() PublicProvider {
	return PublicProvider{ID: provider.id, Label: provider.id}
}

func (stubProvider) Begin(context.Context, Flow) (string, error) { return "", nil }

func (stubProvider) Finish(context.Context, Callback, Flow) (Identity, error) {
	return Identity{}, nil
}

func stub(id, issuer string) stubProvider {
	return stubProvider{id: id, issuer: issuer, callbackPath: CallbackPath(id)}
}

func TestRegistryRefusesConflictingProviders(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		providers []Provider
		want      string
	}{
		"duplicate ID": {
			providers: []Provider{stub("one", "https://a.example"), stub("one", "https://b.example")},
			want:      "more than once",
		},
		"shared issuer": {
			providers: []Provider{stub("one", "https://a.example"), stub("two", "https://a.example")},
			want:      "same issuer",
		},
		"callback path of another ID": {
			providers: []Provider{stubProvider{
				id: "one", issuer: "https://a.example", callbackPath: CallbackPath("two"),
			}},
			want: "canonical callback path",
		},
		"invalid ID": {
			providers: []Provider{stub("One", "https://a.example")},
			want:      "is invalid",
		},
		"no issuer": {
			providers: []Provider{stub("one", "")},
			want:      "no issuer",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := NewRegistry(test.providers...)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("NewRegistry error = %v, want %q", err, test.want)
			}
		})
	}
}

func TestRegistryKeepsConfigurationOrder(t *testing.T) {
	t.Parallel()
	registry, err := NewRegistry(stub("zeta", "https://z.example"), stub("alpha", "https://a.example"))
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	public := registry.Public()
	if len(public) != 2 || public[0].ID != "zeta" || public[1].ID != "alpha" {
		t.Fatalf("public providers = %+v", public)
	}
	if found, ok := registry.ProviderForIssuer("https://a.example"); !ok || found.ID() != "alpha" {
		t.Fatalf("provider for issuer = %v, %t", found, ok)
	}
	var empty *Registry
	if len(empty.Providers()) != 0 || len(empty.Public()) != 0 {
		t.Fatal("a nil registry has providers")
	}
}
