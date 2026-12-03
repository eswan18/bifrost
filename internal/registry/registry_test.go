package registry

import (
	"reflect"
	"strings"
	"testing"
)

func TestLoad(t *testing.T) {
	reg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	wantNames := []string{
		"bifrost", "comms", "footstrike-api",
		"footstrike-dashboard", "gray", "haruspex", "identity", "sensibility",
	}
	if got := reg.Names(); !reflect.DeepEqual(got, wantNames) {
		t.Errorf("Names() = %v, want %v", got, wantNames)
	}

	// Sorted. The previewable subset is not the whole fleet, so this list is
	// deliberately spelled out rather than derived from wantNames.
	wantPreviewNames := []string{"footstrike-api", "footstrike-dashboard", "gray", "haruspex", "identity"}
	if got := reg.PreviewNames(); !reflect.DeepEqual(got, wantPreviewNames) {
		t.Errorf("PreviewNames() = %v, want %v", got, wantPreviewNames)
	}

	t.Run("sensibility: urls, no preview, repo is its own name", func(t *testing.T) {
		svc, ok := reg["sensibility"]
		if !ok {
			t.Fatal("sensibility missing from registry")
		}
		if got := reg.RepoFor("sensibility"); got != "sensibility" {
			t.Errorf("RepoFor = %q, want sensibility", got)
		}
		wantURLs := URLs{Staging: "https://staging.sensibility.money", Prod: "https://sensibility.money"}
		if svc.URLs != wantURLs {
			t.Errorf("URLs = %+v, want %+v", svc.URLs, wantURLs)
		}
		if svc.Preview != nil {
			t.Errorf("Preview = %+v, want nil", svc.Preview)
		}
	})

	t.Run("bifrost: no repo override, urls, no preview", func(t *testing.T) {
		svc, ok := reg["bifrost"]
		if !ok {
			t.Fatal("bifrost missing from registry")
		}
		if svc.Repo != "" {
			t.Errorf("Repo = %q, want empty (no override)", svc.Repo)
		}
		wantURLs := URLs{Staging: "https://bifrost-staging.tailc06f30.ts.net", Prod: "https://bifrost.ethanswan.com"}
		if svc.URLs != wantURLs {
			t.Errorf("URLs = %+v, want %+v", svc.URLs, wantURLs)
		}
	})

	t.Run("comms: no urls, no preview -- background worker, no ingress", func(t *testing.T) {
		svc, ok := reg["comms"]
		if !ok {
			t.Fatal("comms missing from registry")
		}
		if svc.URLs != (URLs{}) {
			t.Errorf("URLs = %+v, want zero value", svc.URLs)
		}
		if svc.URLs.Staging != "" {
			t.Errorf("URLs.Staging = %q, want empty string, not a placeholder", svc.URLs.Staging)
		}
		if svc.URLs.Prod != "" {
			t.Errorf("URLs.Prod = %q, want empty string, not a placeholder", svc.URLs.Prod)
		}
		if svc.Preview != nil {
			t.Errorf("Preview = %+v, want nil", svc.Preview)
		}
	})

	t.Run("haruspex: urls and preview (neon + migrate + env)", func(t *testing.T) {
		svc, ok := reg["haruspex"]
		if !ok {
			t.Fatal("haruspex missing from registry")
		}
		wantURLs := URLs{Staging: "https://staging.haruspex.fyi", Prod: "https://haruspex.fyi"}
		if svc.URLs != wantURLs {
			t.Errorf("URLs = %+v, want %+v", svc.URLs, wantURLs)
		}
		if svc.Preview == nil {
			t.Fatal("Preview = nil, want non-nil")
		}
		if svc.Preview.Neon == nil {
			t.Fatal("Preview.Neon = nil, want non-nil")
		}
		// `dev`, NOT `development`: this project's staging/prod pair is
		// dev/main, unlike the other two projects' development/production.
		// That disagreement is exactly why the rule is "verify the parent by
		// matching the endpoint ID in the staging secret, never by name" --
		// a name copied from a sibling entry would be a branch that doesn't
		// exist here, and a name that exists but is the wrong one fails
		// silently, by branching the wrong data.
		//
		// app_user/neondb_owner for the same reason identity splits its
		// roles: app_user cannot create a table, so it cannot run a
		// migration, but the app must go on connecting as it anyway.
		wantNeon := NeonRef{
			Project:     "blue-term-48495338",
			Database:    "neondb",
			Role:        "app_user",
			MigrateRole: "neondb_owner",
			Parent:      "dev",
		}
		if *svc.Preview.Neon != wantNeon {
			t.Errorf("Preview.Neon = %+v, want %+v", *svc.Preview.Neon, wantNeon)
		}
		if svc.Preview.Neon.Parent == "development" {
			t.Error("Preview.Neon.Parent = development; haruspex's staging branch is `dev` -- this project does not follow the other two's naming")
		}
		wantEnv := map[string]string{
			"APP_BASE_URL":   "{{ url self }}",
			"IDP_BASE_URL":   "{{ internalUrl identity }}",
			"IDP_PUBLIC_URL": "{{ url identity }}",
			"SENTRY_DSN":     "",
		}
		if !reflect.DeepEqual(svc.Preview.Env, wantEnv) {
			t.Errorf("Preview.Env = %v, want %v", svc.Preview.Env, wantEnv)
		}
		// The empty override is the whole point of the SENTRY_DSN key, so it
		// gets an assertion of its own rather than living inside the map
		// compare: an entry that dropped it (or "helpfully" filled it in)
		// would send every preview's errors into staging's Sentry project.
		// haruspex's Sentry configs read `process.env.SENTRY_DSN ||
		// undefined`, so "" disables the SDK -- see
		// TestEnvConfigEmptyOverrideBeatsTheStagingBaseline in
		// internal/preview for the proof that "" really does overwrite a
		// non-empty staging value rather than being skipped.
		dsn, ok := svc.Preview.Env["SENTRY_DSN"]
		if !ok {
			t.Error("Preview.Env has no SENTRY_DSN; without it previews report into staging's Sentry project")
		} else if dsn != "" {
			t.Errorf("Preview.Env[SENTRY_DSN] = %q, want the empty string that disables the SDK", dsn)
		}
		// ...and it must stay OUT of required:, which rejects an empty
		// rendered value by design. Listing it there would make every
		// haruspex preview fail its pre-flight.
		if len(svc.Preview.Required) != 0 {
			t.Errorf("Preview.Required = %v, want empty: SENTRY_DSN renders empty on purpose and required rejects that", svc.Preview.Required)
		}
		// PUBSUB_TOPIC is deliberately NOT overridden -- previews inherit
		// staging's topic and fire real notifications (comms#6). Asserted so
		// that adding an override becomes a deliberate act with a test to
		// update, not a silent change to who gets messaged.
		if _, ok := svc.Preview.Env["PUBSUB_TOPIC"]; ok {
			t.Error("Preview.Env sets PUBSUB_TOPIC; previews deliberately inherit staging's topic (comms#6) -- if that changed, say so here")
		}
		// A bundled JS entry point, because haruspex's runner image has
		// no kysely-ctl and no tsx to invoke a migration CLI with
		// (haruspex#168).
		wantMigrate := []string{"node", "/app/migrate/index.js"}
		if !reflect.DeepEqual(svc.Preview.Migrate, wantMigrate) {
			t.Errorf("Preview.Migrate = %v, want %v", svc.Preview.Migrate, wantMigrate)
		}
	})

	t.Run("footstrike-api: urls and preview (neon + env)", func(t *testing.T) {
		svc, ok := reg["footstrike-api"]
		if !ok {
			t.Fatal("footstrike-api missing from registry")
		}
		wantURLs := URLs{Staging: "https://api.staging.footstrike.run", Prod: "https://api.footstrike.run"}
		if svc.URLs != wantURLs {
			t.Errorf("URLs = %+v, want %+v", svc.URLs, wantURLs)
		}
		if svc.Preview == nil {
			t.Fatal("Preview = nil, want non-nil")
		}
		if svc.Preview.Neon == nil {
			t.Fatal("Preview.Neon = nil, want non-nil")
		}
		// Parent is footstrike-api's STAGING branch, not this project's Neon
		// default (`production`). Previews are cut from it so they don't
		// clone production data onto a schema that lags staging; see the
		// comment on this key in registry.yaml.
		wantNeon := NeonRef{
			Project:     "aged-river-81935268",
			Database:    "neondb",
			Role:        "app_user",
			MigrateRole: "neondb_owner",
			Parent:      "development",
		}
		if *svc.Preview.Neon != wantNeon {
			t.Errorf("Preview.Neon = %+v, want %+v", *svc.Preview.Neon, wantNeon)
		}
		// Stated separately from the struct compare above, because this is the
		// property that matters rather than an incidental field value: the app
		// must NOT connect as the owner. footstrike-api ran as neondb_owner
		// until 2026-08-04 — the app held DROP rights on production, and its
		// previews could not catch a migration that created a table without
		// granting the app access, because the app was the owner. Reverting
		// Role to neondb_owner would restore both problems while every other
		// assertion here still passed.
		if svc.Preview.Neon.Role == svc.Preview.Neon.MigrateRole {
			t.Errorf("Preview.Neon.Role = %q, same as MigrateRole: the app must connect as a lesser role than the one migrations use", svc.Preview.Neon.Role)
		}
		wantEnv := map[string]string{
			"ENV":                       "staging",
			"PUBLIC_API_BASE_URL":       "{{ url self }}",
			"PUBLIC_DASHBOARD_BASE_URL": "{{ url footstrike-dashboard }}",
			"IDENTITY_PROVIDER_URL":     "{{ internalUrl identity }}",
			"JWT_ISSUER":                "{{ url identity }}",
		}
		if !reflect.DeepEqual(svc.Preview.Env, wantEnv) {
			t.Errorf("Preview.Env = %v, want %v", svc.Preview.Env, wantEnv)
		}
		if len(svc.Preview.Required) != 0 {
			t.Errorf("Preview.Required = %v, want empty", svc.Preview.Required)
		}
		wantMigrate := []string{"alembic", "upgrade", "head"}
		if !reflect.DeepEqual(svc.Preview.Migrate, wantMigrate) {
			t.Errorf("Preview.Migrate = %v, want %v", svc.Preview.Migrate, wantMigrate)
		}
	})

	t.Run("footstrike-dashboard: urls, preview with no neon, required keys", func(t *testing.T) {
		svc, ok := reg["footstrike-dashboard"]
		if !ok {
			t.Fatal("footstrike-dashboard missing from registry")
		}
		wantURLs := URLs{Staging: "https://staging.footstrike.run", Prod: "https://app.footstrike.run"}
		if svc.URLs != wantURLs {
			t.Errorf("URLs = %+v, want %+v", svc.URLs, wantURLs)
		}
		if svc.Preview == nil {
			t.Fatal("Preview = nil, want non-nil")
		}
		if svc.Preview.Neon != nil {
			t.Errorf("Preview.Neon = %+v, want nil (dashboard has no database)", svc.Preview.Neon)
		}
		wantEnv := map[string]string{
			"APP_API_URL":         "{{ url footstrike-api }}",
			"APP_IDENTITY_URL":    "{{ url identity }}",
			"APP_OAUTH_CLIENT_ID": "{{ config previewOAuthClientID }}",
		}
		if !reflect.DeepEqual(svc.Preview.Env, wantEnv) {
			t.Errorf("Preview.Env = %v, want %v", svc.Preview.Env, wantEnv)
		}
		wantRequired := []string{"APP_API_URL", "APP_IDENTITY_URL", "APP_OAUTH_CLIENT_ID"}
		if !reflect.DeepEqual(svc.Preview.Required, wantRequired) {
			t.Errorf("Preview.Required = %v, want %v", svc.Preview.Required, wantRequired)
		}
		if svc.Preview.Migrate != nil {
			t.Errorf("Preview.Migrate = %v, want nil (dashboard has no migrate step)", svc.Preview.Migrate)
		}
	})

	t.Run("identity: urls and preview (neon + env)", func(t *testing.T) {
		svc, ok := reg["identity"]
		if !ok {
			t.Fatal("identity missing from registry")
		}
		wantURLs := URLs{Staging: "https://identity-staging.tailc06f30.ts.net", Prod: "https://identity.ethanswan.com"}
		if svc.URLs != wantURLs {
			t.Errorf("URLs = %+v, want %+v", svc.URLs, wantURLs)
		}
		if svc.Preview == nil {
			t.Fatal("Preview = nil, want non-nil")
		}
		// Same reasoning as footstrike-api's above: identity's staging
		// branch, not its Neon default (`production`).
		//
		// The two roles are the point of this one. `app` has no CREATE on
		// schema public and owns none of the tables, so while it served both
		// the app and the migrate initContainer, the first identity branch to
		// add a migration would have failed in that initContainer. It never
		// did only because a preview branch is cut from staging and starts on
		// staging's schema, making `migrate` a no-op. Role and MigrateRole
		// must stay DIFFERENT: collapsing them either way loses something —
		// both `app` re-breaks migrations, both `neondb_owner` hands the app
		// privileges it doesn't have in production, which is exactly the
		// class of bug previews exist to surface.
		wantNeon := NeonRef{Project: "plain-heart-27630935", Database: "neondb", Role: "app", MigrateRole: "neondb_owner", Parent: "development"}
		if *svc.Preview.Neon != wantNeon {
			t.Errorf("Preview.Neon = %+v, want %+v", *svc.Preview.Neon, wantNeon)
		}
		if svc.Preview.Neon.Role == svc.Preview.Neon.MigrateRole {
			t.Errorf("Role and MigrateRole are both %q; the app must keep its lesser privileges in a preview", svc.Preview.Neon.Role)
		}
		wantEnv := map[string]string{"JWT_ISSUER": "{{ url self }}"}
		if !reflect.DeepEqual(svc.Preview.Env, wantEnv) {
			t.Errorf("Preview.Env = %v, want %v", svc.Preview.Env, wantEnv)
		}
		// identity gained a `migrate` subcommand (identity#127): the
		// absolute path is deliberate, not a copy-paste slip from
		// footstrike-api's bare "alembic" -- see the comment beside this key
		// in registry.yaml for why identity's image needs it and
		// footstrike-api's doesn't.
		wantMigrate := []string{"/app/auth-service", "migrate"}
		if !reflect.DeepEqual(svc.Preview.Migrate, wantMigrate) {
			t.Errorf("Preview.Migrate = %v, want %v", svc.Preview.Migrate, wantMigrate)
		}
	})

	t.Run("gray: urls and preview (neon + migrate + env)", func(t *testing.T) {
		svc, ok := reg["gray"]
		if !ok {
			t.Fatal("gray missing from registry")
		}
		// eswan18/gray: the service's own name under the default owner.
		if got := reg.RepoFor("gray"); got != "gray" {
			t.Errorf("RepoFor = %q, want gray", got)
		}
		if got := reg.OwnerFor("gray", "eswan18"); got != "eswan18" {
			t.Errorf("OwnerFor = %q, want eswan18", got)
		}
		wantURLs := URLs{Staging: "https://staging.graytasks.com", Prod: "https://app.graytasks.com"}
		if svc.URLs != wantURLs {
			t.Errorf("URLs = %+v, want %+v", svc.URLs, wantURLs)
		}
		if svc.Preview == nil {
			t.Fatal("Preview = nil, want non-nil")
		}
		if svc.Preview.Neon == nil {
			t.Fatal("Preview.Neon = nil, want non-nil")
		}
		// `staging`, checked by endpoint (see registry.yaml). gray_app must
		// stay the app's role: gray's server refuses to start as a role that
		// bypasses row-level security, and neondb_owner does.
		wantNeon := NeonRef{
			Project:     "delicate-lake-93475504",
			Database:    "neondb",
			Role:        "gray_app",
			MigrateRole: "neondb_owner",
			Parent:      "staging",
		}
		if *svc.Preview.Neon != wantNeon {
			t.Errorf("Preview.Neon = %+v, want %+v", *svc.Preview.Neon, wantNeon)
		}
		if svc.Preview.Neon.Role == svc.Preview.Neon.MigrateRole {
			t.Errorf("Role and MigrateRole are both %q; the app must keep its lesser privileges in a preview", svc.Preview.Neon.Role)
		}
		// Every other key, including IDP_AUDIENCE and API_RESOURCE_URL, is
		// staging's from gray's own staging ConfigMap; DATABASE_URL_FILE must
		// never be set, because the Secret already gives DATABASE_URL and
		// `gray-server migrate` refuses both.
		wantEnv := map[string]string{
			"APP_BASE_URL":   "{{ url self }}",
			"IDP_BASE_URL":   "{{ internalUrl identity }}",
			"IDP_PUBLIC_URL": "{{ url identity }}",
		}
		if !reflect.DeepEqual(svc.Preview.Env, wantEnv) {
			t.Errorf("Preview.Env = %v, want %v", svc.Preview.Env, wantEnv)
		}
		if len(svc.Preview.Required) != 0 {
			t.Errorf("Preview.Required = %v, want empty", svc.Preview.Required)
		}
		if got, want := svc.Preview.K8sBaseDir()+","+svc.Preview.K8sStagingDir(), "base,staging"; got != want {
			t.Errorf("k8s dirs = %s, want the fleet's %s", got, want)
		}
		// Absolute: the image is distroless and has no /app on PATH.
		wantMigrate := []string{"/app/gray-server", "migrate"}
		if !reflect.DeepEqual(svc.Preview.Migrate, wantMigrate) {
			t.Errorf("Preview.Migrate = %v, want %v", svc.Preview.Migrate, wantMigrate)
		}
	})

	// Every declared required key must also appear in that service's preview
	// env -- parseRegistry enforces this, but assert it holds for the real
	// file too.
	for name, svc := range reg {
		if svc.Preview == nil {
			continue
		}
		for _, key := range svc.Preview.Required {
			if _, ok := svc.Preview.Env[key]; !ok {
				t.Errorf("%s: required key %q not present in preview env", name, key)
			}
		}
	}
}

func TestRegistryNames_Sorted(t *testing.T) {
	reg := Registry{
		"identity":       {},
		"asset-manager":  {},
		"footstrike-api": {},
	}
	got := reg.Names()
	want := []string{"asset-manager", "footstrike-api", "identity"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Names() = %v, want %v", got, want)
	}
}

func TestRegistryNames_Empty(t *testing.T) {
	reg := Registry{}
	if got := reg.Names(); len(got) != 0 {
		t.Errorf("Names() = %v, want empty", got)
	}
}

func TestPreviewNames(t *testing.T) {
	reg := Registry{
		"asset-manager":  {}, // no preview block
		"bifrost":        {}, // no preview block
		"footstrike-api": {Preview: &Preview{Env: map[string]string{"A": "b"}}},
		"identity":       {Preview: &Preview{Env: map[string]string{"A": "b"}}},
	}
	got := reg.PreviewNames()
	want := []string{"footstrike-api", "identity"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("PreviewNames() = %v, want %v", got, want)
	}
}

func TestPreviewNames_Empty(t *testing.T) {
	reg := Registry{"asset-manager": {}, "bifrost": {}}
	if got := reg.PreviewNames(); len(got) != 0 {
		t.Errorf("PreviewNames() = %v, want empty", got)
	}
}

func TestRepoFor(t *testing.T) {
	reg := Registry{
		"asset-manager": {Repo: "sensibility"},
		"bifrost":       {},
	}

	t.Run("override configured", func(t *testing.T) {
		if got := reg.RepoFor("asset-manager"); got != "sensibility" {
			t.Errorf("RepoFor(asset-manager) = %q, want sensibility", got)
		}
	})
	t.Run("no override: identity mapping", func(t *testing.T) {
		if got := reg.RepoFor("bifrost"); got != "bifrost" {
			t.Errorf("RepoFor(bifrost) = %q, want bifrost", got)
		}
	})
	t.Run("service absent from registry: identity mapping", func(t *testing.T) {
		if got := reg.RepoFor("unknown-service"); got != "unknown-service" {
			t.Errorf("RepoFor(unknown-service) = %q, want unknown-service", got)
		}
	})
}

func TestParseRegistry(t *testing.T) {
	t.Run("service with no preview block yields nil", func(t *testing.T) {
		reg, err := parseRegistry([]byte(`
foo:
  urls:
    staging: https://foo-staging.example.com
`))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if reg["foo"].Preview != nil {
			t.Errorf("Preview = %+v, want nil", reg["foo"].Preview)
		}
	})

	t.Run("service with no neon in preview yields nil neon", func(t *testing.T) {
		reg, err := parseRegistry([]byte(`
foo:
  preview:
    env:
      A: b
`))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if reg["foo"].Preview == nil {
			t.Fatal("Preview = nil, want non-nil")
		}
		if reg["foo"].Preview.Neon != nil {
			t.Errorf("Preview.Neon = %+v, want nil", reg["foo"].Preview.Neon)
		}
		if reg["foo"].Preview.Migrate != nil {
			t.Errorf("Preview.Migrate = %v, want nil (not declared)", reg["foo"].Preview.Migrate)
		}
	})

	t.Run("neon parent parses as a branch name", func(t *testing.T) {
		// A NAME, not an ID: registry.yaml is hand-edited and reviewed in a
		// diff, where `br-solitary-sun-ad74wwhf` would be unverifiable. The
		// name is resolved against the project's live branch list at
		// branch-creation time (internal/preview.ensureNeonBranch).
		reg, err := parseRegistry([]byte(`
foo:
  preview:
    neon:
      project: proj-1
      database: db
      role: owner
      parent: development
`))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := NeonRef{Project: "proj-1", Database: "db", Role: "owner", Parent: "development"}
		if *reg["foo"].Preview.Neon != want {
			t.Errorf("Preview.Neon = %+v, want %+v", *reg["foo"].Preview.Neon, want)
		}
	})

	t.Run("neon parent is empty when omitted", func(t *testing.T) {
		// The backwards-compatibility guarantee: an app that predates
		// parent: (or simply doesn't want one) parses to the empty string,
		// which internal/preview passes to Neon as "branch from the project
		// default". Anything else here would silently change where an
		// existing app's previews get their data.
		reg, err := parseRegistry([]byte(`
foo:
  preview:
    neon:
      project: proj-1
      database: db
      role: owner
`))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got := reg["foo"].Preview.Neon.Parent; got != "" {
			t.Errorf("Preview.Neon.Parent = %q, want \"\" when the key is omitted", got)
		}
	})

	t.Run("neon migrateRole parses alongside a distinct role", func(t *testing.T) {
		reg, err := parseRegistry([]byte(`
foo:
  preview:
    neon:
      project: proj-1
      database: db
      role: app
      migrateRole: owner
    migrate: ["migrate"]
`))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := NeonRef{Project: "proj-1", Database: "db", Role: "app", MigrateRole: "owner"}
		if *reg["foo"].Preview.Neon != want {
			t.Errorf("Preview.Neon = %+v, want %+v", *reg["foo"].Preview.Neon, want)
		}
	})

	t.Run("neon migrateRole is empty when omitted", func(t *testing.T) {
		// The backwards-compatibility guarantee, the same one parent: has
		// above: an entry that doesn't ask for a split role parses to "", and
		// "" is what makes internal/preview mint one URI, write one Secret
		// key, and render no env: on the initContainer — byte-for-byte what
		// it did before migrateRole existed.
		reg, err := parseRegistry([]byte(`
foo:
  preview:
    neon:
      project: proj-1
      database: db
      role: owner
    migrate: ["migrate"]
`))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got := reg["foo"].Preview.Neon.MigrateRole; got != "" {
			t.Errorf("Preview.Neon.MigrateRole = %q, want \"\" when the key is omitted", got)
		}
	})

	t.Run("neon migrateRole without migrate errors", func(t *testing.T) {
		// A meaningless combination, and rejected rather than ignored: with
		// no migrate: there is no initContainer for the role to apply to, so
		// accepting it would mint a live connection URI for a role nothing
		// reads and copy it into the preview's Secret, while the registry
		// line read as though migrations were configured.
		_, err := parseRegistry([]byte(`
foo:
  preview:
    neon:
      project: proj-1
      database: db
      role: app
      migrateRole: owner
`))
		if err == nil {
			t.Fatal("expected an error for migrateRole with no migrate:, got nil")
		}
	})

	t.Run("migrate without migrateRole is fine", func(t *testing.T) {
		// The other direction is the COMMON case (footstrike-api), not an
		// error: an app whose own role can already run its migrations needs
		// no second role. This pins that the check above is one-directional.
		if _, err := parseRegistry([]byte(`
foo:
  preview:
    neon:
      project: proj-1
      database: db
      role: owner
    migrate: ["alembic", "upgrade", "head"]
`)); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("unknown field nested inside neon: errors", func(t *testing.T) {
		// `parents:`/`parent_branch:` and friends must not be accepted and
		// then ignored: a typo'd key would leave the parent empty and send
		// previews back to the default (production) branch with nothing
		// saying so.
		_, err := parseRegistry([]byte(`
foo:
  preview:
    neon:
      project: proj-1
      database: db
      role: owner
      parent_branch: development
`))
		if err == nil {
			t.Fatal("expected an error for an unknown field nested inside neon:, got nil")
		}
	})

	t.Run("migrate field parses into an ordered command", func(t *testing.T) {
		reg, err := parseRegistry([]byte(`
foo:
  preview:
    env:
      A: b
    migrate: ["alembic", "upgrade", "head"]
`))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := []string{"alembic", "upgrade", "head"}
		if !reflect.DeepEqual(reg["foo"].Preview.Migrate, want) {
			t.Errorf("Preview.Migrate = %v, want %v", reg["foo"].Preview.Migrate, want)
		}
	})

	t.Run("malformed YAML errors", func(t *testing.T) {
		_, err := parseRegistry([]byte("not: [valid: yaml"))
		if err == nil {
			t.Fatal("expected an error for malformed YAML, got nil")
		}
	})

	t.Run("unknown top-level field in a service errors", func(t *testing.T) {
		_, err := parseRegistry([]byte(`
foo:
  urls:
    staging: https://foo.example.com
  bogus: true
`))
		if err == nil {
			t.Fatal("expected an error for an unknown field, got nil")
		}
	})

	t.Run("unknown field nested inside preview: errors", func(t *testing.T) {
		_, err := parseRegistry([]byte(`
foo:
  preview:
    env:
      A: b
    bogus: true
`))
		if err == nil {
			t.Fatal("expected an error for an unknown field nested inside preview:, got nil")
		}
	})

	t.Run("unknown field nested inside urls: errors", func(t *testing.T) {
		_, err := parseRegistry([]byte(`
foo:
  urls:
    staging: https://foo.example.com
    bogus: true
`))
		if err == nil {
			t.Fatal("expected an error for an unknown field nested inside urls:, got nil")
		}
	})

	t.Run("required key missing from preview env errors", func(t *testing.T) {
		_, err := parseRegistry([]byte(`
foo:
  preview:
    env:
      A: b
    required: [A, MISSING]
`))
		if err == nil {
			t.Fatal("expected an error for a required key absent from env, got nil")
		}
	})

	t.Run("valid minimal registry parses", func(t *testing.T) {
		reg, err := parseRegistry([]byte(`
foo:
  preview:
    env:
      A: b
    required: [A]
`))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(reg) != 1 {
			t.Fatalf("len(reg) = %d, want 1", len(reg))
		}
	})
}

func TestOwnerFor(t *testing.T) {
	reg := Registry{
		"footstrike-api": {Owner: "Footstrike"},
		"identity":       {},
	}
	if got := reg.OwnerFor("footstrike-api", "eswan18"); got != "Footstrike" {
		t.Errorf("override: got %q, want Footstrike", got)
	}
	if got := reg.OwnerFor("identity", "eswan18"); got != "eswan18" {
		t.Errorf("no override: got %q, want eswan18", got)
	}
	if got := reg.OwnerFor("unknown", "eswan18"); got != "eswan18" {
		t.Errorf("absent: got %q, want eswan18", got)
	}
}

func TestEmbeddedFootstrikeOwner(t *testing.T) {
	reg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, svc := range []string{"footstrike-api", "footstrike-dashboard"} {
		if got := reg.OwnerFor(svc, "eswan18"); got != "Footstrike" {
			t.Errorf("OwnerFor(%s) = %q, want Footstrike", svc, got)
		}
	}
	if got := reg.OwnerFor("identity", "eswan18"); got != "eswan18" {
		t.Errorf("OwnerFor(identity) = %q, want eswan18", got)
	}
}

// TestPreviewK8sDirs covers where a preview looks for a repo's manifests
// under k8s/: the fleet's base and staging unless the entry says otherwise.
// haruspex is why it can say otherwise -- see its entry in registry.yaml.
func TestPreviewK8sDirs(t *testing.T) {
	t.Run("default to the fleet's base and staging", func(t *testing.T) {
		reg, err := parseRegistry([]byte(`
foo:
  preview:
    env:
      A: b
`))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		p := reg["foo"].Preview
		if got := p.K8sBaseDir(); got != "base" {
			t.Errorf("K8sBaseDir() = %q, want %q", got, "base")
		}
		if got := p.K8sStagingDir(); got != "staging" {
			t.Errorf("K8sStagingDir() = %q, want %q", got, "staging")
		}
	})

	t.Run("baseDir and stagingDir override them, each on its own", func(t *testing.T) {
		reg, err := parseRegistry([]byte(`
both:
  preview:
    baseDir: both-base
    stagingDir: both-staging
onlyBase:
  preview:
    baseDir: elsewhere
`))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		both := reg["both"].Preview
		if got := both.K8sBaseDir(); got != "both-base" {
			t.Errorf("both: K8sBaseDir() = %q, want %q", got, "both-base")
		}
		if got := both.K8sStagingDir(); got != "both-staging" {
			t.Errorf("both: K8sStagingDir() = %q, want %q", got, "both-staging")
		}
		onlyBase := reg["onlyBase"].Preview
		if got := onlyBase.K8sBaseDir(); got != "elsewhere" {
			t.Errorf("onlyBase: K8sBaseDir() = %q, want %q", got, "elsewhere")
		}
		if got := onlyBase.K8sStagingDir(); got != "staging" {
			t.Errorf("onlyBase: K8sStagingDir() = %q, want the default %q", got, "staging")
		}
	})

	// A directory NAME, never a path. The value is joined onto k8s/ to pick
	// files out of a fetched tree, so anything with a separator or a dot
	// segment in it is a typo at best.
	for _, key := range []string{"baseDir", "stagingDir"} {
		for _, bad := range []string{"k8s/base", "base/", "/base", "..", ".", "../base"} {
			t.Run(key+" "+bad+" errors", func(t *testing.T) {
				_, err := parseRegistry([]byte("foo:\n  preview:\n    " + key + ": \"" + bad + "\"\n"))
				if err == nil {
					t.Fatalf("expected an error for %s: %q, got nil", key, bad)
				}
				if !strings.Contains(err.Error(), "foo") || !strings.Contains(err.Error(), key) {
					t.Errorf("error = %q, want it to name the service and the key", err.Error())
				}
			})
		}
	}
}
