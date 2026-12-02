# Adding a service to the fleet

Bifrost's Apps/Jobs tabs, promote/rollback, and build-status badges are all
driven off one file: `internal/registry/registry.yaml`. Adding a service
there is bifrost's entire side of onboarding — a single YAML entry, no Go
code changes. That file is compiled into the binary (`//go:embed
registry.yaml` in `internal/registry/registry.go`), not read from disk at
runtime, so a merged entry only takes effect through bifrost's normal
deploy lifecycle: bifrost's own CI builds a new image from the merged
commit, staging picks it up automatically via ArgoCD Image Updater, and
prod picks it up once someone runs `bif promote bifrost`. Restarting a
*live* pod on an unchanged image does nothing — it comes back up with the
same embedded (old) registry. Everything else — the app's own CI, its
Kubernetes manifests, its GCP identity/secrets, and its ArgoCD
`Application`s — is plumbing that lives outside this repo. This doc draws
that line explicitly so a future onboarding doesn't have to rediscover it.

## 1. The registry entry (bifrost owns this)

Add a top-level key to `internal/registry/registry.yaml`, named exactly what
you want the service called everywhere in the UI (Apps tab, Jobs tab,
`<name>-staging`/`<name>-prod` namespace lookups, GitHub links, Cloud Build
trigger lookups):

```yaml
my-service:
  repo: my_service            # optional — see below
  urls:
    staging: https://my-service-staging.tailc06f30.ts.net
    prod: https://my-service.ethanswan.com
  preview:                     # optional — omit unless onboarding to previews too
    ...
```

Fields, per `internal/registry/registry.go`'s `Service`/`URLs`/`Preview`
types:

- **`repo`** (optional) — the GitHub repo name, when it differs from the
  service name (asset-manager's was `asset_manager` until it became sensibility). Omit it and
  the service name is used unchanged. This feeds `Registry.RepoFor`, which
  bifrost uses to build the "view commit" link next to a deployed SHA — get
  it wrong and that link 404s. For a non-previewable service that's the only
  effect; for a previewable one, `RepoFor` is also how the preview
  orchestrator finds `branch` for membership (`BranchSHA`,
  `orchestrator.go`'s `resolveMembers`) and fetches k8s manifests
  (`FetchK8s`, `renderAndApply`) — get it wrong there and the service either
  never joins a preview or fails to render one.
- **`owner`** (optional) — the GitHub user/org that owns the repo, when it
  differs from the default owner (`GITHUB_ORG`, default `eswan18`). Fine-grained
  tokens are scoped to one owner, so a non-default owner also needs a token in
  the `GITHUB_TOKEN_<OWNER>` env var (owner uppercased, e.g.
  `GITHUB_TOKEN_FOOTSTRIKE`); otherwise the default `GITHUB_TOKEN` is used.
- **`urls.staging`** / **`urls.prod`** (both optional) — the public URL for
  the "open ↗" link on that environment's card. Leave a field (or the whole
  `urls:` block) empty for a service with no ingress on that environment —
  `comms`, a background worker, has neither.
- **`preview`** (optional, entirely separate concern) — present only if the
  service should be part of `bif preview up`. See
  [`docs/preview-environments.md`](preview-environments.md) for its
  `neon` (including `neon.parent`, which decides where a preview's data comes
  from, and `neon.migrateRole`, which decides who runs the
  migrations)/`env`/`required`/`migrate` fields and the env-template
  resolution cascade; a service with no `preview:` block simply isn't a
  preview candidate, and everything above still works without it.

That's it on bifrost's side. Once a new image carrying this entry is
running — staging automatically, prod after `bif promote bifrost` — the
service appears in the Apps tab (`Registry.Names()` drives that list
directly) and in the Jobs tab, reading `<name>-staging`/`<name>-prod` — even
before any of the infrastructure below exists, just with pods/images showing
as unknown/absent until it does.

If you also want a Cloud Build status badge and pipeline link on the card,
GCP builds must find a Cloud Build trigger literally named `<name>-build`
(the registry key, not `repo` — see `resolveTriggers` in
`cmd/bifrost/triggers.go`), in one of the Cloud Build locations bifrost looks
in — one of the "outside bifrost" pieces below, and either a 1st-gen trigger
in `global` or a 2nd-gen one in a region; see "Build triggers: 1st-gen and
2nd-gen" below. This only applies at all if `GCP_PROJECT` is set
(`k8s/base/configmap.yaml`); leave it unset fleet-wide to disable build badges
entirely.

The badge shows the newest **mainline** build only, from whichever location
it ran in: `gcb.latestByRepo` drops
builds whose `TRIGGER_NAME` ends in `-preview-build`. A preview build carries
the same `REPO_NAME` as its service's mainline builds, so without that a
failed preview of someone's branch would light the service's card up as
"✗ build failed" while `main` was fine. Preview build state belongs to the
Previews tab, which reads it from the preview orchestrator instead.

## 2. Everything else (bifrost doesn't own this)

Bifrost assumes conventions rather than configuring around them (see the
README's "Architecture" section): each service deploys to `<name>-staging`
and `<name>-prod` namespaces, its ArgoCD `Application`s are named
`<name>-staging`/`<name>-prod` and pin images via
`spec.source.kustomize.images`, and images are tagged by commit SHA. None of
that is generated by bifrost — it has to already be true in the new
service's own repo and cluster footprint before its registry entry means
anything beyond an empty card. This repo's own `k8s/` tree
(`k8s/base`, `k8s/staging`, `k8s/prod`, `k8s/argocd`) is the reference
pattern; bifrost's manifests carry some bifrost-specific extras (its own
`rbac.yaml` grants it cluster-wide pod/Application read+patch access — that
is *not* a convention every service needs, it's what bifrost itself
requires to be the fleet's dashboard).

Concretely, per service, outside this repo:

- **A Cloud Build trigger** (`<name>-build`) in the app's own repo, wired to
  its `cloudbuild.yaml`, pushing SHA-tagged images to Artifact Registry.
  Named to match the registry key (see above) if you want the CI-build
  column to populate. 1st-gen (global) or 2nd-gen (regional) — see below;
  a new service should start on 2nd-gen, as gray does, since the rest of the
  fleet is moving there.
- **A `k8s/` tree in the app's own repo** — `base`/`staging`/`prod` overlays
  and an `argocd/applications.yaml` following the namespace/Application
  naming convention above. Someone still has to
  `kubectl apply -f k8s/argocd/...` once to bootstrap those `Application`
  objects into the `argocd` namespace — ArgoCD doesn't discover new repos on
  its own.
- **ArgoCD Image Updater** config (an `argocd-image-updater.argoproj.io`
  annotation or `ImageUpdater` resource, per `k8s/argocd/image-updater.yaml`
  for the pattern) so staging auto-bumps to the newest build; prod stays
  manually promoted through bifrost.
- **Pulumi (a separate infra repo)** provisions the GCP side: the workload
  identity service account (`<name>-staging-sa@...`/`<name>-prod-sa@...`,
  referenced by the k8s `ServiceAccount`'s `iam.gke.io/gcp-service-account`
  annotation), any Secret Manager secrets the app needs plus the
  `SecretProviderClass` wiring to mount them, and the Cloud Build trigger
  itself.
- **OAuth client registration** with the identity provider, if the service
  authenticates users.
- **The public hostname** — a Cloudflare Tunnel entry, in this deployment —
  for anything with a `urls.staging`/`urls.prod` link above to actually
  resolve.

If the service is also going to be previewable, add a `preview:` sub-block
per step 1 above, then follow "Onboarding a new previewable app" in
[`docs/preview-environments.md`](preview-environments.md#onboarding-a-new-previewable-app)
for the two additional preview-only pieces (a `cloudbuild-preview.yaml` and
a `<name>-preview-build` trigger). That's strictly additive to everything
above — a service is a normal fleet member first, previewable second.

**If the service has a database, decide about `migrate:` deliberately.** A
preview gets its own Neon branch, cut from the branch its `neon.parent` names
(staging's, for every service that sets it — omit the key and you get the
project's Neon *default*, which is production), so it starts on whatever
schema that branch was cut from — a branch carrying new migrations needs them
applied before the app starts. `migrate:` supplies the command to run as an initContainer, right
after the database is branched. Whether you need it depends on what the app
does at startup: footstrike-api *verifies* migrations and refuses to boot on a
mismatch (a deliberate prod safety property), so without `migrate:` every
preview of a branch with a new migration crash-loops. An app that runs its own
migrations at startup doesn't need the key. An app that neither runs nor
verifies them will start happily against the wrong schema, which is worse than
crash-looping — set `migrate:` for that case too.

**And if you set `migrate:`, check what the app's Neon role can actually do.**
The migration runs as `neon.role` unless you also set `neon.migrateRole`, and
an app role that can't `CREATE` in schema `public` can't run a migration that
adds a table — the failure lands in the initContainer, and it stays hidden
until the first branch that carries a real migration. All three apps onboarded
today need `migrateRole:` — footstrike-api was the lone exception until
2026-08-04, when its app role was narrowed from `neondb_owner` to a DML-only
`app_user` — so assume you need it rather than that you're the next exception.
Do **not** solve it by promoting `role:` to the owner: previews are supposed to
catch a migration that creates a table and forgets to grant the app access, and
they can only do that if the app connects with the privileges it really has.
See "`migrateRole:`" in
[`docs/preview-environments.md`](preview-environments.md).

## Build triggers: 1st-gen and 2nd-gen

Cloud Build keeps triggers per location. A **1st-gen** trigger — a repository
connected through the old Cloud Build GitHub App mapping, which is how every
service but gray builds today — lives in `global`, and so do the builds it
starts. A **2nd-gen** trigger — a repository linked to a regional repository
connection — lives in its connection's region, and its builds run there.
Here that region is `us-central1`: a connection cannot be global, and a
trigger has to be in its repository's region. Cloud Build's older,
location-less API paths reach `global` only.

bifrost finds both kinds by name, as it always has: `<name>-build` for the
badge and pipeline link, `<name>-preview-build` for previews. It looks in
every location listed in **`CLOUD_BUILD_LOCATIONS`**, comma-separated, which
`k8s/base/configmap.yaml` sets for staging and prod and `bif` reads from your
shell. Unset, it is `global,us-central1`. Each trigger keeps the location it
was found in, and everything bifrost does with it happens there: running it
for a preview branch, waiting on that build, looking for an earlier build of
the same commit, and the pipeline link, which opens the console on the
trigger's region. A build's own link is the log URL Cloud Build returns,
which already names its region. Each service can be in a different location,
and a new region is an edit to that one setting, not to code.

A `global` trigger is reached with exactly the API calls bifrost made before
it knew about locations, so nothing changes for a service that stays 1st-gen;
every other location goes through `projects/<p>/locations/<l>/...`.

Each name in `CLOUD_BUILD_LOCATIONS` must be `global` or shaped like a region
(`us-central1`, `europe-west2`). Anything else — a misspelt `globl`, a
`us-central` missing its number — stops bifrost at start-up, and makes
`bif status` report the build column unavailable. Only the shape is checked:
a well-formed name for the wrong region passes, and shows up in bifrost's
start-up log as that location's error or as `0 found`. Leaving `global` out
is allowed, for the day every service has moved, but never quiet: bifrost
logs a warning at start-up and `bif` prints one on stderr every time it reads
builds, because every 1st-gen trigger and its builds drop out of sight.

**`bif` reads `CLOUD_BUILD_LOCATIONS` from your own shell**, not from the
cluster. While the deployed value is the default there is nothing to do. If
it is ever changed in `k8s/base/configmap.yaml`, set the same value wherever
you run `bif`, or `bif status` will read different locations from bifrost.

The badge reads one list of recent builds per location, concurrently — two
calls by default where there used to be one, and one with `global` alone —
matched to services by `REPO_NAME` and merged newest first. Each location has
its own 5-second bound (`gcb.LocationTimeout`), so a region that hangs costs
its own answer and nothing more, rather than stalling every page.

When a location fails or runs out of time, the other locations' builds are
kept for the services whose trigger is in a location that answered. A
service whose trigger is in the missing location shows no build (the Apps
tab's ordinary empty cell; `(build status unavailable)` in `bif status`):
a service that moved to a region still has old builds in `global`, and
showing one of those as its latest would be wrong. A service with no
`<name>-build` trigger at all counts as global. `bif status` learns where
each service builds by listing triggers alongside the builds — the call
bifrost makes at start-up, one more list per location, run at the same time
inside its 3-second budget — and there a trigger-less service counts as
global only if every location's trigger list answered. It names the missing
location on stderr; `--attention` names it, and the services that lost their
two build checks, on stdout, and is never an all-clear while a location is
missing.

### A trigger in both locations

While a service moves, its trigger can exist in `global` and in a region at
once. bifrost then uses the **regional** one, and logs one line at start-up
naming both:

    cloud build trigger haruspex-build exists in global (id …) and us-central1 (id …); using the one in us-central1 (a regional trigger wins over a global one). Delete the other once the move is done.

A move only ever goes from global to a region, so the regional trigger is the
new one, and preferring it means deleting the old one afterwards changes
nothing bifrost does. Refusing to start, or dropping the name, would leave the
service without a trigger in the middle of its move, which is what the order
below exists to prevent. Between two regions, which no planned move produces,
the one listed first in `CLOUD_BUILD_LOCATIONS` wins. While both exist, both
mainline triggers fire on a push to `main` and push the same tag twice:
harmless, but wasteful, so keep that window short.

### bifrost reads triggers once, at start-up

Triggers are listed when bifrost starts and not again. One created, deleted or
moved while bifrost runs is not seen until it restarts: a new trigger gets no
pipeline link and no preview builds, and deleting the trigger bifrost picked
makes preview builds fail with Cloud Build's not-found error. The badge itself
does not depend on this — it reads builds, not triggers — except when a
location fails, as above. Restart both environments to pick a change up:

    kubectl rollout restart deployment/bifrost -n bifrost-staging
    kubectl rollout restart deployment/bifrost -n bifrost-prod

At start-up bifrost logs how many triggers it found in each location
(`cloud build triggers in us-central1: 2 found`). A location that fails, or
does not answer within its 5 seconds, is logged instead —
`cloud build triggers in us-central1 unavailable, so services whose triggers
are there have no pipeline link and no preview builds until bifrost
restarts: …` — and bifrost starts anyway, with the other locations'
triggers. `global` failing is no different, and is what bifrost always did
when its one trigger list failed: start without those triggers and say why.
Restart once the location is back. (Retrying in the background was weighed
and left out: the trigger maps would become state that changes under every
request, for a failure that is logged and that a restart mends.)

### Moving a service to a 2nd-gen trigger

In this order, which never leaves the service without a working trigger.
**Do steps 2 to 4 in one sitting.** Once the regional triggers exist, *any*
restart of bifrost adopts them — including the automatic staging redeploy
that every merge to bifrost's `main` causes, and a spot-node preemption — so
do not leave them created but unchecked.

1. **Link the repository** to the regional 2nd-gen connection: a
   `cloudbuildv2.Repository` under it in infra's Pulumi (gray's is the
   pattern).
2. **Create the regional triggers** under the same names, `<name>-build`
   (push to `main`) and, if the service is previewable, `<name>-preview-build`
   (manual), in the connection's region, building the same files as the same
   service account. `pulumi up`. Leave the global triggers alone. Check the
   region is in `CLOUD_BUILD_LOCATIONS`; `us-central1` is by default.
3. **Check that both regional triggers build**, and see each succeed and
   push its image:

       gcloud builds triggers run <name>-build --region=us-central1 --branch=main
       gcloud builds triggers run <name>-preview-build --region=us-central1 --branch=<a pushed branch>

   The second only for a previewable service; its image is tagged
   `preview-<short sha>`.
4. **Restart bifrost**, staging and prod. The log line above names the
   duplicate, and from now on bifrost runs the regional preview trigger and
   links to the regional history. For a previewable service, one
   `bif preview up <branch>` then proves bifrost runs the regional preview
   trigger itself.
5. **Delete the global triggers** — only once step 3 has seen both regional
   ones succeed — and the 1st-gen repository mapping if nothing else uses it.
   bifrost was already using the regional triggers, so nothing it does
   changes; the warning goes at its next restart.

## Gotcha: the CLI has its own copy of this file

The deploy CLI used to be `infra/ib.py`, which kept a hard-coded `SERVICES`
list independent of this registry — deliberately, since it has to keep working
when bifrost itself is down, but it meant onboarding a service took a second,
manual edit in another repo. That list is gone: `ib.py` is retired and the CLI
is now `cmd/bif` in this repo, reading the same `//go:embed`ed
`registry.yaml`, which needs no network and so keeps the bifrost-is-down
property without the duplicate.

What survives is weaker but real: **`bif` carries the registry that was
embedded when its binary was built.** So a newly added service isn't known to
`bif status`/`bif promote` — `validateApp` refuses it as an unknown service —
until you rebuild from a commit containing the entry (`make install`). That is
the same embedding caveat as the deployed bifrost above, applied to whatever
binary is on your `PATH` rather than to the one in the cluster.

`bif preview up` is unaffected: it never checks the name against the registry,
and preview membership is resolved by prod bifrost, so it depends on the
*deployed* bifrost carrying the entry, not on your local binary.
