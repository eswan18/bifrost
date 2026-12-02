package main

import (
	"bytes"
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	// Embed the IANA timezone database: the alpine runtime image ships no
	// tzdata, so DISPLAY_TIMEZONE's time.LoadLocation would fail at startup
	// (crashloop, July 2026).
	_ "time/tzdata"

	"github.com/eswan18/bifrost/internal/auth"
	"github.com/eswan18/bifrost/internal/config"
	"github.com/eswan18/bifrost/internal/gcb"
	"github.com/eswan18/bifrost/internal/github"
	"github.com/eswan18/bifrost/internal/kube"
	"github.com/eswan18/bifrost/internal/neon"
	"github.com/eswan18/bifrost/internal/preview"
	"github.com/eswan18/bifrost/internal/registry"
	"github.com/eswan18/bifrost/internal/web"
)

// previewReapInterval is how often bifrost looks for previews past their
// bifrost/expires-at. Hourly because the deadline is soft by construction:
// nothing downstream breaks if a preview outlives its expiry by up to one
// sweep, and a tighter loop would only List the cluster more often to find
// nothing (most previews carry no expiry at all).
const previewReapInterval = time.Hour

// autoUpdateInterval is how often bifrost checks whether an opted-in
// preview's branch has new commits. Two minutes because this deadline is the
// opposite of the reaper's: the whole point is that a push turns into a
// running preview without anyone asking, and an hour of that would be worse
// than doing it by hand. It stays cheap because it costs one GitHub
// BranchSHA call per member of each preview that opted in — nothing at all
// for the previews (i.e. most of them) that didn't.
const autoUpdateInterval = 2 * time.Minute

func main() {
	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("config: %v", err)
	}

	tmplDir := os.Getenv("TEMPLATES_DIR")
	if tmplDir == "" {
		tmplDir = "templates"
	}
	staticDir := os.Getenv("STATIC_DIR")
	if staticDir == "" {
		staticDir = "static"
	}

	rend, err := web.LoadTemplates(tmplDir)
	if err != nil {
		log.Fatalf("templates: %v", err)
	}
	rend.SetCSSVersion(web.CSSVersion(staticDir))

	kc, err := kube.New(cfg.ArgoCDNamespace)
	if err != nil {
		log.Fatalf("kube: %v", err)
	}

	// registry.yaml is embedded, so a parse failure here is a build-time
	// invariant violation (a bad commit to the registry itself), not a
	// runtime/environment condition — fail loudly rather than silently
	// disabling the preview control plane. Loaded unconditionally (not just
	// when GCPProject/preview deps are present) since it's also the source
	// of which services are previewable at all, used below.
	fleet, err := registry.Load()
	if err != nil {
		log.Fatalf("registry: %v", err)
	}
	// reg narrows the fleet-wide registry down to the previewable subset —
	// the shape the preview control plane below expects. Other fleet-wide
	// consumers of the full registry (build badges, service cards, ...) are
	// wired up right here in this file, off `fleet` directly.
	reg := preview.FromFleet(fleet)

	// 75s leaves headroom over auth's own ~46s discovery-doc retry budget
	// (internal/auth.defaultDiscoveryRetry): identity can be briefly
	// unreachable at startup after a co-restart (e.g. a spot-node
	// preemption reschedules every pod at once), and that retry loop is
	// what actually bounds the wait — this context is just a backstop so a
	// hung (rather than refused) connection can't wedge startup past that
	// budget.
	oidcCtx, oidcCancel := context.WithTimeout(context.Background(), 75*time.Second)
	oidcClient, err := auth.NewOIDC(oidcCtx,
		cfg.OIDCIssuerExternal, cfg.OIDCIssuerInternal,
		cfg.OIDCClientID, cfg.OIDCClientSecret,
		cfg.BaseURL+"/auth/callback",
	)
	oidcCancel()
	if err != nil {
		log.Fatalf("oidc: %v", err)
	}

	// renderError renders the themed error page; auth handlers use it to show
	// sign-in failures (e.g. an error redirect from the IdP) as a real page
	// instead of a bare 502 that Cloudflare would mask as "Bad Gateway".
	renderError := func(w http.ResponseWriter, status int, message string) {
		var buf bytes.Buffer
		if err := rend.Render(&buf, "error", map[string]any{"Title": "Bifrost", "Theme": "light", "Message": message}); err != nil {
			log.Printf("render error page failed: %v", err)
			http.Error(w, message, status)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(status)
		_, _ = w.Write(buf.Bytes())
	}

	// Build badges and pipeline links are an optional enhancement: no project
	// configured or no credentials shouldn't keep the rest of the app from
	// starting.
	var builds gcb.Client
	// triggers is each service's mainline trigger, keyed by service name, for
	// the Apps tab. previewTriggers feeds the preview orchestrator: keyed by
	// the FULL "{service}-preview-build" trigger name (matching
	// preview.Orchestrator.Triggers' own lookup key), not the bare service
	// name. Both are resolved from the same trigger list, just filtered
	// differently, and each trigger carries the Cloud Build location it was
	// found in, which is where it is run and its builds are read.
	var triggers map[string]gcb.Trigger
	var previewTriggers map[string]gcb.Trigger
	if cfg.GCPProject != "" {
		builds, err = gcb.New(context.Background(), cfg.GCPProject, cfg.CloudBuildLocations)
		if err != nil {
			log.Printf("cloud build client unavailable, build badges disabled: %v", err)
			builds = nil
		}
		// Triggers are infra; resolve them once, by the "{service}-build" and
		// "{service}-preview-build" names, in every configured location. Once
		// means a trigger created, deleted or moved to another location while
		// bifrost runs is not seen until bifrost restarts — which is why
		// moving a service's triggers ends with a restart (see
		// docs/adding-a-service.md, "Moving a service to a 2nd-gen trigger").
		found, err := gcb.ListTriggers(context.Background(), cfg.GCPProject, cfg.CloudBuildLocations)
		switch {
		case err != nil && len(found) == 0:
			log.Printf("cloud build triggers unavailable, pipeline links and preview builds disabled: %v", err)
		case err != nil:
			// The locations that answered are still used; a service whose
			// trigger is in one that did not reads as having none, until a
			// restart lists it again.
			log.Printf("cloud build triggers partly unavailable, triggers there are missing until bifrost restarts: %v", err)
		}
		if len(found) > 0 {
			warn := func(msg string) { log.Print(msg) }
			names := fleet.Names()
			mainline := make([]string, len(names))
			for i, svc := range names {
				mainline[i] = svc + "-build"
			}
			picked := found.Pick(mainline, warn)
			triggers = make(map[string]gcb.Trigger, len(picked))
			for _, svc := range names {
				if t, ok := picked[svc+"-build"]; ok {
					triggers[svc] = t
				}
			}
			previewNames := make([]string, 0, len(reg))
			for _, svc := range reg.Names() {
				previewNames = append(previewNames, svc+"-preview-build")
			}
			previewTriggers = found.Pick(previewNames, warn)
		}
	}

	// GitHub/Neon clients back the preview orchestrator; each is optional
	// per the "empty disables" contract already used for GCPProject above —
	// an empty token means that dependency (and so the whole orchestrator)
	// is off, not misconfigured.
	var ghClient github.Client
	if cfg.GitHubToken != "" {
		ghClient = github.New(cfg.GitHubToken, cfg.GitHubOwnerTokens)
	}
	var neonClient neon.Client
	if cfg.NeonAPIKey != "" {
		neonClient = neon.New(cfg.NeonAPIKey)
	}

	sm := auth.NewSessionManager(cfg.SessionSecret, 12*time.Hour)
	authH := &auth.Handlers{OIDC: oidcClient, Session: sm, RenderError: renderError}
	webH := &web.Handlers{Cfg: cfg, Registry: fleet, Kube: kc, Builds: builds, Triggers: triggers, Renderer: rend}

	// What a promotion would ship, and which of it nobody has read
	// (internal/commitlog), from the same GitHub tokens the preview control
	// plane uses. nil without any token, which switches the feature off.
	// Reading needs only read access; clearing the `unreviewed` label after a
	// promotion needs the token to have write access to pull requests, and
	// without it the promotion still succeeds and says the label stayed.
	webH.Commits = web.NewGitHubCommits(cfg.GitHubToken, cfg.GitHubOwnerTokens)

	// The preview orchestrator needs every one of its dependencies present —
	// partial config (e.g. a GitHub token but no Neon key, or an empty
	// registry) leaves webH.Orch nil, and the mutating preview endpoints
	// answer 503 rather than running a half-wired flow.
	//
	// Held concretely as well as through webH.Orch: that field is the narrow
	// Up/Down/Busy interface the handlers are tested against, and the expiry
	// sweep below is not a handler concern to widen it with.
	var orch *preview.Orchestrator
	if kc != nil && builds != nil && ghClient != nil && neonClient != nil && len(reg) > 0 {
		orch = &preview.Orchestrator{
			Cfg:      cfg,
			Kube:     kc,
			GitHub:   ghClient,
			Neon:     neonClient,
			Builds:   builds,
			Triggers: previewTriggers,
			Registry: reg,
			Fleet:    fleet,
		}
		webH.Orch = orch
	}

	requireAuth := auth.RequireAuth(sm, cfg.AllowedEmail, "/auth/login")
	requirePreviewAuth := auth.RequireSessionOrBearer(sm, cfg.AllowedEmail, "/auth/login", cfg.PreviewAPIToken)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("GET /auth/login", authH.Login)
	mux.HandleFunc("GET /auth/callback", authH.Callback)
	mux.HandleFunc("POST /auth/logout", authH.Logout)
	// no-cache = revalidate before reuse (304 when unchanged). Without it,
	// browsers heuristically cache /static/style.css and serve a stale
	// stylesheet after deploys that add new CSS classes.
	staticFiles := http.StripPrefix("/static/", http.FileServer(http.Dir(staticDir)))
	mux.Handle("GET /static/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		staticFiles.ServeHTTP(w, r)
	}))
	// Tabs are real routes; each has a polling fragment endpoint that renders
	// just the swappable tab body.
	mux.Handle("GET /", requireAuth(http.HandlerFunc(webH.Overview)))
	mux.Handle("GET /apps", requireAuth(http.HandlerFunc(webH.Apps)))
	mux.Handle("GET /jobs", requireAuth(http.HandlerFunc(webH.Jobs)))
	mux.Handle("GET /previews", requireAuth(http.HandlerFunc(webH.Previews)))
	// The per-preview detail page. Session auth (requireAuth), NOT the
	// bearer-tolerant requirePreviewAuth the /api/previews endpoints use: this
	// is a dashboard page reached by clicking a row, and the CLI has the JSON
	// API for the same data.
	mux.Handle("GET /previews/{tag}", requireAuth(http.HandlerFunc(webH.Preview)))
	mux.Handle("GET /partial/overview", requireAuth(http.HandlerFunc(webH.OverviewFragment)))
	mux.Handle("GET /partial/apps", requireAuth(http.HandlerFunc(webH.AppsFragment)))
	mux.Handle("GET /partial/jobs", requireAuth(http.HandlerFunc(webH.JobsFragment)))
	mux.Handle("GET /partial/previews", requireAuth(http.HandlerFunc(webH.PreviewsFragment)))
	mux.Handle("GET /partial/previews/{tag}", requireAuth(http.HandlerFunc(webH.PreviewFragment)))
	mux.Handle("GET /services/{name}/status", requireAuth(http.HandlerFunc(webH.StatusJSON)))
	mux.Handle("POST /services/{name}/promote", requireAuth(http.HandlerFunc(webH.Promote)))
	mux.Handle("POST /services/{name}/rollback", requireAuth(http.HandlerFunc(webH.Rollback)))
	mux.Handle("GET /api/previews", requirePreviewAuth(http.HandlerFunc(webH.PreviewsListJSON)))
	mux.Handle("GET /api/previews/{tag}", requirePreviewAuth(http.HandlerFunc(webH.PreviewJSON)))
	mux.Handle("POST /api/previews", requirePreviewAuth(http.HandlerFunc(webH.CreatePreviewJSON)))
	mux.Handle("DELETE /api/previews/{tag}", requirePreviewAuth(http.HandlerFunc(webH.DeletePreviewJSON)))

	srv := &http.Server{
		Addr:              cfg.HTTPAddress,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	// Staging restarts on every auto-deploy and bifrost promotes itself in
	// prod — drain in-flight requests on SIGTERM instead of dropping them.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Reclaim expired previews in the background, on the same ctx the signal
	// handler cancels so a SIGTERM stops the loop along with the server. Only
	// when the orchestrator is wired (the same condition that decides whether
	// webH.Orch is set): without one there is no Down to call.
	//
	// Prod runs a single bifrost replica, so this loop exists once. A second
	// replica would double-fire it — harmless, since teardown is idempotent
	// and both would go through the same busy set — but nothing here elects a
	// leader, so that is an observation, not a guarantee.
	//
	// The auto-update watcher rides alongside it on the same gate and the
	// same ctx, for the same reasons: without an orchestrator there is no Up
	// to re-run, and a SIGTERM should stop the loop with the server. It is a
	// separate goroutine rather than another pass inside the sweep because
	// the two run at wildly different cadences (two minutes vs. an hour).
	if orch != nil {
		go orch.RunReaper(ctx, previewReapInterval)
		go orch.RunAutoUpdates(ctx, autoUpdateInterval)
	}

	errCh := make(chan error, 1)
	go func() {
		log.Printf("bifrost (%s) listening on %s", cfg.Env, cfg.HTTPAddress)
		errCh <- srv.ListenAndServe()
	}()

	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("serve: %v", err)
		}
	case <-ctx.Done():
		log.Printf("signal received, shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			log.Printf("shutdown: %v", err)
		}
	}
}
