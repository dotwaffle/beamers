package main

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/dotwaffle/beamers/internal/federation"
)

const (
	// maxClientSecretBytes bounds a client secret file.
	maxClientSecretBytes = 8192
	// maxOIDCProviderFileBytes bounds an OpenID Connect provider file.
	maxOIDCProviderFileBytes = 64 << 10
)

func loadSceneIDConfig(
	clientID string,
	clientSecretFile string,
	callbackURL string,
	allowAccountCreation bool,
) (*federation.Config, error) {
	return loadClientConfig("SceneID", clientID, clientSecretFile, callbackURL, allowAccountCreation)
}

func loadPeeringDBConfig(
	clientID string,
	clientSecretFile string,
	callbackURL string,
	allowAccountCreation bool,
) (*federation.Config, error) {
	return loadClientConfig("PeeringDB", clientID, clientSecretFile, callbackURL, allowAccountCreation)
}

// loadClientConfig reads the host configuration of a named provider. With
// no value set, the provider is off.
func loadClientConfig(
	name string,
	clientID string,
	clientSecretFile string,
	callbackURL string,
	allowAccountCreation bool,
) (*federation.Config, error) {
	if clientID == "" && clientSecretFile == "" && callbackURL == "" && !allowAccountCreation {
		return nil, nil
	}
	if clientID == "" || clientSecretFile == "" || callbackURL == "" {
		return nil, fmt.Errorf(
			"%s client ID, client secret file, and callback URL must be configured together", name,
		)
	}
	secret, err := readClientSecret(name, clientSecretFile)
	if err != nil {
		return nil, err
	}
	return &federation.Config{
		ClientID: clientID, ClientSecret: secret, CallbackURL: callbackURL,
		AllowAccountCreation: allowAccountCreation,
	}, nil
}

// readClientSecret reads a client secret file of at most 8 KiB. An error
// names the provider and never contains the content of the file.
func readClientSecret(name, path string) (string, error) {
	file, err := os.Open(path) //nolint:gosec // The host operator selects the secret file.
	if err != nil {
		return "", fmt.Errorf("open %s client secret file: %w", name, err)
	}
	defer func() {
		_ = file.Close()
	}()
	content, err := io.ReadAll(io.LimitReader(file, maxClientSecretBytes+1))
	if err != nil {
		return "", fmt.Errorf("read %s client secret file: %w", name, err)
	}
	if len(content) > maxClientSecretBytes {
		return "", fmt.Errorf("%s client secret file exceeds 8 KiB", name)
	}
	secret := strings.TrimRight(string(content), "\r\n")
	if secret == "" {
		return "", fmt.Errorf("%s client secret file is empty", name)
	}
	return secret, nil
}

// oidcProviderFile is the JSON form of one --oidc-provider file. The client
// secret stays in a file of its own.
type oidcProviderFile struct {
	ID                   string `json:"id"`
	Label                string `json:"label"`
	Issuer               string `json:"issuer"`
	ClientID             string `json:"client_id"`
	ClientSecretFile     string `json:"client_secret_file"`
	CallbackURL          string `json:"callback_url"`
	AllowAccountCreation bool   `json:"allow_account_creation"`
}

// loadOIDCProvider reads one OpenID Connect provider file. The file must
// hold one JSON object with only the known members, and the client secret
// file must be an absolute path.
func loadOIDCProvider(path string) (federation.OIDCConfig, error) {
	file, err := os.Open(path) //nolint:gosec // The host operator selects the provider file.
	if err != nil {
		return federation.OIDCConfig{}, fmt.Errorf("open OpenID Connect provider file: %w", err)
	}
	defer func() {
		_ = file.Close()
	}()
	content, err := io.ReadAll(io.LimitReader(file, maxOIDCProviderFileBytes+1))
	if err != nil {
		return federation.OIDCConfig{}, fmt.Errorf("read OpenID Connect provider file %s: %w", path, err)
	}
	if len(content) > maxOIDCProviderFileBytes {
		return federation.OIDCConfig{}, fmt.Errorf("OpenID Connect provider file %s exceeds 64 KiB", path)
	}
	var provider oidcProviderFile
	if err = json.Unmarshal(content, &provider, json.RejectUnknownMembers(true)); err != nil {
		return federation.OIDCConfig{}, fmt.Errorf("decode OpenID Connect provider file %s: %w", path, err)
	}
	name := fmt.Sprintf("OpenID Connect provider %q", provider.ID)
	switch {
	case provider.ID == "":
		return federation.OIDCConfig{}, fmt.Errorf("OpenID Connect provider file %s has no id", path)
	case provider.ClientSecretFile == "":
		return federation.OIDCConfig{}, fmt.Errorf("%s has no client_secret_file", name)
	case !filepath.IsAbs(provider.ClientSecretFile):
		return federation.OIDCConfig{}, fmt.Errorf("%s client_secret_file must be an absolute path", name)
	}
	secret, err := readClientSecret(name, provider.ClientSecretFile)
	if err != nil {
		return federation.OIDCConfig{}, err
	}
	return federation.OIDCConfig{
		ID: provider.ID, Label: provider.Label, Issuer: provider.Issuer,
		ClientID: provider.ClientID, ClientSecret: secret, CallbackURL: provider.CallbackURL,
		AllowAccountCreation: provider.AllowAccountCreation,
	}, nil
}

// loadOIDCProviders reads each provider file and refuses an ID that two
// files use. The registry makes the other checks at startup.
func loadOIDCProviders(paths []string) ([]federation.OIDCConfig, error) {
	providers := make([]federation.OIDCConfig, 0, len(paths))
	seen := make(map[string]string, len(paths))
	for _, path := range paths {
		provider, err := loadOIDCProvider(path)
		if err != nil {
			return nil, err
		}
		if earlier, ok := seen[provider.ID]; ok {
			return nil, fmt.Errorf(
				"OpenID Connect provider ID %q is in %s and %s", provider.ID, earlier, path,
			)
		}
		seen[provider.ID] = path
		providers = append(providers, provider)
	}
	if len(providers) == 0 {
		return nil, nil
	}
	return providers, nil
}

var errNoOIDCProviderFile = errors.New("--oidc-provider needs a file path")
