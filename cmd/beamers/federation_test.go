package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testProviderSecret = "provider-secret-value"

func writeProviderFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	return path
}

func TestLoadOIDCProvidersReadsFilesAndSecrets(t *testing.T) {
	dir := t.TempDir()
	secret := writeProviderFile(t, dir, "secret", testProviderSecret+"\n")
	first := writeProviderFile(t, dir, "first.json", `{
		"id": "conference", "label": "Conference", "issuer": "https://login.conference.example",
		"client_id": "client", "client_secret_file": "`+secret+`",
		"callback_url": "https://beamers.example/auth/federation/conference/callback",
		"allow_account_creation": true
	}`)
	second := writeProviderFile(t, dir, "second.json", `{
		"id": "venue", "label": "Venue", "issuer": "https://login.venue.example",
		"client_id": "client", "client_secret_file": "`+secret+`",
		"callback_url": "https://beamers.example/auth/federation/venue/callback"
	}`)
	providers, err := loadOIDCProviders([]string{first, second})
	if err != nil {
		t.Fatalf("load providers: %v", err)
	}
	if len(providers) != 2 || providers[0].ID != "conference" || providers[1].ID != "venue" ||
		providers[0].ClientSecret != testProviderSecret || !providers[0].AllowAccountCreation ||
		providers[1].AllowAccountCreation || providers[0].Label != "Conference" {
		t.Fatalf("providers = %d entries, first ID %q", len(providers), providers[0].ID)
	}
	if providers, err = loadOIDCProviders(nil); err != nil || providers != nil {
		t.Fatalf("no provider files = %v, %v", providers, err)
	}
}

func TestLoadOIDCProvidersRefusesInvalidFiles(t *testing.T) {
	dir := t.TempDir()
	secret := writeProviderFile(t, dir, "secret", testProviderSecret)
	absent := filepath.Join(dir, "absent", "secret")
	oversized := writeProviderFile(t, dir, "oversized", strings.Repeat("s", maxClientSecretBytes+1))
	valid := func(id string) string {
		return `{"id": "` + id + `", "label": "L", "issuer": "https://login.example",
			"client_id": "c", "client_secret_file": "` + secret + `",
			"callback_url": "https://beamers.example/auth/federation/` + id + `/callback"}`
	}
	for name, test := range map[string]struct {
		files []string
		want  string
	}{
		"unknown member": {
			files: []string{`{"id": "a", "client_secret": "` + testProviderSecret + `", "client_secret_file": "` + secret + `"}`},
			want:  "unknown",
		},
		"duplicate member": {
			files: []string{`{"id": "a", "id": "b", "client_secret_file": "` + secret + `"}`},
			want:  "duplicate",
		},
		"two objects":         {files: []string{valid("a") + valid("b")}, want: "decode"},
		"no ID":               {files: []string{`{"client_secret_file": "` + secret + `"}`}, want: "has no id"},
		"no secret file":      {files: []string{`{"id": "a"}`}, want: "no client_secret_file"},
		"relative secret":     {files: []string{`{"id": "a", "client_secret_file": "secret"}`}, want: "absolute path"},
		"missing secret file": {files: []string{`{"id": "a", "client_secret_file": "` + absent + `"}`}, want: "open"},
		"duplicate ID":        {files: []string{valid("a"), valid("a")}, want: `ID "a" is in`},
		"oversized secret":    {files: []string{`{"id": "a", "client_secret_file": "` + oversized + `"}`}, want: "exceeds 8 KiB"},
		"oversized":           {files: []string{valid("a") + strings.Repeat(" ", maxOIDCProviderFileBytes)}, want: "exceeds 64 KiB"},
	} {
		t.Run(name, func(t *testing.T) {
			var paths []string
			for index, content := range test.files {
				paths = append(paths, writeProviderFile(t, t.TempDir(), "p"+string(rune('0'+index))+".json", content))
			}
			_, err := loadOIDCProviders(paths)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want it to contain %q", err, test.want)
			}
			if strings.Contains(err.Error(), testProviderSecret) {
				t.Fatal("the error shows the client secret")
			}
		})
	}
}

func TestLoadPeeringDBConfigRequiresCompleteCredentials(t *testing.T) {
	if config, err := loadPeeringDBConfig("", "", "", false); err != nil || config != nil {
		t.Fatalf("unset PeeringDB = %v, %v", config, err)
	}
	if _, err := loadPeeringDBConfig("client-id", "", "", false); err == nil ||
		!strings.Contains(err.Error(), "PeeringDB") {
		t.Fatalf("incomplete PeeringDB error = %v", err)
	}
	secret := writeProviderFile(t, t.TempDir(), "secret", testProviderSecret+"\r\n")
	config, err := loadPeeringDBConfig(
		"client-id", secret, "https://beamers.example/auth/federation/peeringdb/callback", true,
	)
	if err != nil || config.ClientSecret != testProviderSecret || !config.AllowAccountCreation {
		t.Fatalf("PeeringDB config error = %v", err)
	}
}

// TestReadClientSecretAcceptsTheLargestSecret proves the boundary of the
// size limit of a client secret file.
func TestReadClientSecretAcceptsTheLargestSecret(t *testing.T) {
	path := writeProviderFile(t, t.TempDir(), "secret", strings.Repeat("s", maxClientSecretBytes))
	secret, err := readClientSecret("test", path)
	if err != nil || len(secret) != maxClientSecretBytes {
		t.Fatalf("secret of %d bytes: length %d, %v", maxClientSecretBytes, len(secret), err)
	}
}
