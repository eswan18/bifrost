package config

import (
	"slices"
	"strings"
	"testing"
)

func TestLoadFromEnv(t *testing.T) {
	env := map[string]string{
		"HTTP_ADDRESS":         ":9090",
		"BASE_URL":             "https://bifrost.example.com",
		"ENV":                  "staging",
		"ALLOWED_SUB":          "123e4567-e89b-12d3-a456-426614174000",
		"ALLOWED_EMAIL":        "me@example.com",
		"OIDC_ISSUER_EXTERNAL": "https://identity.example.com",
		"OIDC_ISSUER_INTERNAL": "http://identity.identity-staging.svc.cluster.local",
		"OIDC_CLIENT_ID":       "cid",
		"OIDC_CLIENT_SECRET":   "csecret",
		"SESSION_SECRET":       "12345678901234567890123456789012",
		"ARGOCD_NAMESPACE":     "argocd",
	}
	cfg, err := loadFromMap(env)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if cfg.HTTPAddress != ":9090" {
		t.Errorf("HTTPAddress = %q", cfg.HTTPAddress)
	}
	if cfg.BaseURL != "https://bifrost.example.com" {
		t.Errorf("BaseURL = %q", cfg.BaseURL)
	}
	if cfg.ArgoCDNamespace != "argocd" {
		t.Errorf("ArgoCDNamespace = %q", cfg.ArgoCDNamespace)
	}
}

func TestLoadMissingRequired(t *testing.T) {
	_, err := loadFromMap(map[string]string{"HTTP_ADDRESS": ":8080"})
	if err == nil {
		t.Fatal("expected error for missing required vars")
	}
}

func TestLoadSessionSecretTooShort(t *testing.T) {
	env := minimalValidEnv()
	env["SESSION_SECRET"] = "short"
	if _, err := loadFromMap(env); err == nil {
		t.Fatal("expected error for short SESSION_SECRET")
	}
}

func TestGitHubOrgDefault(t *testing.T) {
	cfg, err := loadFromMap(minimalValidEnv())
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if cfg.GitHubOrg != "eswan18" {
		t.Errorf("GitHubOrg = %q, want eswan18", cfg.GitHubOrg)
	}
}

func TestGitHubOrgOverride(t *testing.T) {
	env := minimalValidEnv()
	env["GITHUB_ORG"] = "acme"
	cfg, err := loadFromMap(env)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if cfg.GitHubOrg != "acme" {
		t.Errorf("GitHubOrg = %q, want acme", cfg.GitHubOrg)
	}
}

func TestPreviewConfigDefaults(t *testing.T) {
	cfg, err := loadFromMap(minimalValidEnv())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.GitHubToken != "" || cfg.NeonAPIKey != "" || cfg.PreviewAPIToken != "" {
		t.Errorf("expected empty tokens by default")
	}
	if cfg.PreviewOAuthClientID != "" {
		t.Errorf("expected empty PreviewOAuthClientID by default")
	}
}

func TestPreviewOAuthClientIDParsed(t *testing.T) {
	m := minimalValidEnv()
	m["PREVIEW_OAUTH_CLIENT_ID"] = "preview-client-id"
	cfg, err := loadFromMap(m)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.PreviewOAuthClientID != "preview-client-id" {
		t.Errorf("PreviewOAuthClientID = %q, want preview-client-id", cfg.PreviewOAuthClientID)
	}
}

// Unset, CLOUD_BUILD_LOCATIONS means global, where every 1st-gen trigger is,
// plus us-central1, where 2nd-gen ones go.
func TestCloudBuildLocationsDefault(t *testing.T) {
	cfg, err := loadFromMap(minimalValidEnv())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := cfg.CloudBuildLocations; !slices.Equal(got, []string{"global", "us-central1"}) {
		t.Errorf("CloudBuildLocations = %q, want [global us-central1]", got)
	}
}

func TestCloudBuildLocationsParsed(t *testing.T) {
	env := minimalValidEnv()
	env["CLOUD_BUILD_LOCATIONS"] = "global"
	cfg, err := loadFromMap(env)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := cfg.CloudBuildLocations; !slices.Equal(got, []string{"global"}) {
		t.Errorf("CloudBuildLocations = %q, want [global]", got)
	}
}

// A location bifrost could not use stops it at start-up, like any other bad
// setting, rather than leaving a trigger that is silently never found.
func TestCloudBuildLocationsInvalid(t *testing.T) {
	env := minimalValidEnv()
	env["CLOUD_BUILD_LOCATIONS"] = "global, US Central"
	if _, err := loadFromMap(env); err == nil || !strings.Contains(err.Error(), "CLOUD_BUILD_LOCATIONS") {
		t.Fatalf("err = %v, want one naming CLOUD_BUILD_LOCATIONS", err)
	}
}

func TestLoadReadsCloudBuildLocationsEnv(t *testing.T) {
	for k, v := range minimalValidEnv() {
		t.Setenv(k, v)
	}
	t.Setenv("CLOUD_BUILD_LOCATIONS", "us-central1")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.CloudBuildLocations; !slices.Equal(got, []string{"us-central1"}) {
		t.Errorf("CloudBuildLocations = %q, want [us-central1]", got)
	}
}

func minimalValidEnv() map[string]string {
	return map[string]string{
		"BASE_URL":             "https://b",
		"ENV":                  "staging",
		"ALLOWED_SUB":          "123e4567-e89b-12d3-a456-426614174000",
		"ALLOWED_EMAIL":        "me@x",
		"OIDC_ISSUER_EXTERNAL": "https://i",
		"OIDC_ISSUER_INTERNAL": "http://i",
		"OIDC_CLIENT_ID":       "id",
		"OIDC_CLIENT_SECRET":   "s",
		"SESSION_SECRET":       "12345678901234567890123456789012",
	}
}

func TestGitHubOwnerTokens(t *testing.T) {
	env := minimalValidEnv()
	env["GITHUB_TOKEN"] = "default"
	env["GITHUB_TOKEN_FOOTSTRIKE"] = "fs"
	env["GITHUB_TOKEN_EMPTY"] = ""
	cfg, err := loadFromMap(env)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.GitHubToken != "default" {
		t.Errorf("GitHubToken = %q, want default", cfg.GitHubToken)
	}
	if len(cfg.GitHubOwnerTokens) != 1 || cfg.GitHubOwnerTokens["footstrike"] != "fs" {
		t.Errorf("GitHubOwnerTokens = %v, want {footstrike: fs}", cfg.GitHubOwnerTokens)
	}
}

func TestLoadReadsOwnerTokenEnv(t *testing.T) {
	for k, v := range minimalValidEnv() {
		t.Setenv(k, v)
	}
	t.Setenv("GITHUB_TOKEN_FOOTSTRIKE", "fs")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.GitHubOwnerTokens["footstrike"] != "fs" {
		t.Errorf("GitHubOwnerTokens = %v", cfg.GitHubOwnerTokens)
	}
}

// Fail closed: bifrost refuses to start without an allowed subject, rather
// than falling back to authorizing on the email alone.
func TestLoadRequiresAllowedSub(t *testing.T) {
	env := minimalValidEnv()
	delete(env, "ALLOWED_SUB")
	_, err := loadFromMap(env)
	if err == nil || !strings.Contains(err.Error(), "ALLOWED_SUB") {
		t.Fatalf("err = %v, want one naming ALLOWED_SUB", err)
	}
}

// The ways a Secret Manager value goes wrong (quotes, a trailing newline, the
// placeholder left in) must stop startup, not start a server nobody can sign
// in to. The error must not echo the value.
func TestLoadRejectsMalformedAllowedSub(t *testing.T) {
	for _, v := range []string{
		`"123e4567-e89b-12d3-a456-426614174000"`,
		"123e4567-e89b-12d3-a456-426614174000\n",
		"123E4567-E89B-12D3-A456-426614174000",
		"<your identity user id>",
		"me@example.com",
	} {
		env := minimalValidEnv()
		env["ALLOWED_SUB"] = v
		_, err := loadFromMap(env)
		if err == nil {
			t.Errorf("ALLOWED_SUB=%q: want an error", v)
			continue
		}
		if strings.Contains(err.Error(), v) {
			t.Errorf("ALLOWED_SUB=%q: error echoes the value: %v", v, err)
		}
	}
}

func TestLoadKeepsAllowedSub(t *testing.T) {
	cfg, err := loadFromMap(minimalValidEnv())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AllowedSub != "123e4567-e89b-12d3-a456-426614174000" {
		t.Errorf("AllowedSub = %q", cfg.AllowedSub)
	}
}
