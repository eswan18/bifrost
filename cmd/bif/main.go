// Command bif is the deploy CLI for the fleet: see what's running in staging
// versus prod, and promote staging to prod.
//
// `status` and `promote` are deliberately NOT clients of bifrost. `bif promote
// bifrost` is how bifrost gets recovered when bifrost is down — it went down on
// a spot-node preemption during the preview-environments work, and this is the
// path back. So they read the cluster directly through client-go, and
// internal/registry compiles the service list into the binary, so even the
// fleet list needs no network. Nothing on those paths may grow a dependency on
// bifrost's HTTP API, its bearer token, or its availability.
//
// The property is about that one server, not about the network. `bif status`
// has always spoken HTTPS to the Kubernetes API; it also reads Cloud Build
// through internal/gcb for the build column, and Artifact Registry through
// internal/oci for --attention's one content comparison. All three are third
// parties rather than the service being managed, and both extra reads are
// best-effort on top of that: a bounded timeout, a degraded answer (an
// "unavailable" column, a fall back to comparing tags), and no dependency of
// `bif promote bifrost` on any of it. See main_test.go's
// TestNoBifrostServerDependency.
//
// GitHub is the fourth, read through internal/commitlog by `bif promote` and
// `bif status -v/-vv` to say what a promotion would ship and which of it
// nobody has read. Same terms: a few seconds at most, one warning line on
// failure, and output identical to before when it cannot be reached.
//
// `bif preview` is the one exception, and is an HTTP client by design: the
// server owns preview orchestration — the busy set, the cluster write
// credentials, the Neon and Cloud Build tokens — so there is nothing there for
// the CLI to do locally. It is confined to preview.go and
// internal/previewclient so the exception stays an exception; see
// main_test.go's TestNoBifrostServerDependency, which enforces the boundary
// file by file.
//
// Ported from the Python `ib`, which was the reference implementation for the
// port and has since been deleted from the infra repo — the comments below that
// cite it are describing behaviour this file now owns, not a second CLI to go
// read. Argument handling is hand-rolled to match it: this is a three-command
// tool, and a CLI framework would be more machinery than the thing it drives.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/eswan18/bifrost/internal/commitlog"
	"github.com/eswan18/bifrost/internal/gcb"
	"github.com/eswan18/bifrost/internal/kube"
	"github.com/eswan18/bifrost/internal/oci"
	"github.com/eswan18/bifrost/internal/registry"
)

// usage mirrors ib.py's module docstring, which is what it prints when run
// with no arguments.
const usage = `Deployment status and promotion helper for GKE services.

Usage:
    bif status               # List out-of-sync services (* = mid-deploy)
    bif status <app>         # Exit 0 if in sync, 1 if not (minimal output)
    bif status <app> <app>   # Same, for several services (order given)
    bif status -v            # Table: state, staging/prod tags, latest build
    bif status -vv           # Everything: pods, readiness, image repo, build log
    bif status -a            # List everything noteworthy, and why (--attention)
    bif status <app> -a      # Same, for one service
    bif promote <app>        # Compare staging vs prod, offer to promote
    bif promote <app> <app>  # Same, for several services: one plan, one prompt
    bif promote <app> -y     # Promote without confirmation
    bif promote <app> --commits  # Also list every commit being promoted
    bif preview list                      # Table of preview environments, TTL remaining
    bif prev ls                           # Short for bif preview list (prev works with every subcommand)
    bif preview open <tag> [app]          # Open a preview in your browser
    bif preview info <tag>                # Show status, timestamps, app URLs and built commits
    bif preview up <branch>               # Create/update, show live progress, print URLs
    bif preview up <branch> --ttl 8h      # Same, but auto-expire after 8h
    bif preview up <branch> --no-wait     # Fire and return the tag
    bif preview up <branch> --auto-update # Same, but redeploy when the branch moves
    bif preview down <tag>                # Tear down (confirm unless -y/--yes)
    bif completion zsh|bash               # Print the tab-completion shim (see README)`

// argoNamespace is where the ArgoCD Applications live. `bif status` never
// touches them — it reads pods — but kube.New wants it, and `bif promote` will.
const argoNamespace = "argocd"

func main() {
	os.Exit(run(context.Background(), os.Args[1:], os.Stdin, os.Stdout, os.Stderr, dialCluster, dialBuilds, dialDigests, dialCommits, dialPreview))
}

// run is main with the process edges passed in — argv, the input and output
// streams, the exit status as a return value, and the five connections as
// functions — so tests can drive whole commands end to end, including
// promote's confirmation prompt, without any of them reaching a real service.
//
// The five are separate parameters rather than one bundle because they are
// five different relationships. `connect` is the cluster, and everything
// reachable through it works with bifrost down. `connectBuilds` is Cloud
// Build: a third party `bif status` reads for information, whose failure
// degrades one column and nothing else (see fetchBuilds). `connectDigests` is
// Artifact Registry, read by `bif status --attention` alone and only when a
// build tag and a staging tag differ, to tell a new tag apart from new content;
// its failure falls back to comparing tags and warning. `connectCommits` is
// GitHub, read for the commits a promotion would ship: status gets only its
// reads (readOnlyCommits), promote also gets the one label removal, and its
// failure is one warning line and the output this CLI printed before it
// existed. `connectPreview` is bifrost itself, which nothing but the preview
// branch below is handed.
func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, connect func() (promoter, error), connectBuilds func(context.Context) (buildLister, error), connectDigests func(context.Context) (digestResolver, error), connectCommits func(context.Context) (commitReader, error), connectPreview func() previewAPI) int {
	if len(args) == 0 {
		outln(stdout, usage)
		return 1
	}

	// The three commands that wait on the network get a wait indicator
	// (spinner.go), decided against stderr. completion and __complete get
	// none, and not by a flag: they are never handed a spinEnv, because the
	// shell runs __complete on TAB and anything it drew would land in the
	// operator's command line.
	switch cmd := args[0]; cmd {
	case "status":
		// status gets the read-only view of the connection, not the one
		// promote uses. See readOnly. It is also the only command handed the
		// Cloud Build and Artifact Registry connections, and its view of
		// GitHub is narrowed the same way the cluster's is.
		return statusCmd(ctx, args[1:], stdout, stderr, defaultSpinEnv(stderr), readOnly(connect), connectBuilds, connectDigests, readOnlyCommits(connectCommits))
	case "promote":
		// promote's one third party is GitHub, and only as decoration on a
		// decision already made from the cluster — see promoteCmd.
		return promoteCmd(ctx, args[1:], stdin, stdout, stderr, defaultSpinEnv(stderr), connect, connectCommits)
	case "preview", "prev":
		return previewCmd(ctx, args[1:], stdin, stdout, stderr, defaultSpinEnv(stderr), connectPreview)
	case "completion":
		return completionCmd(args[1:], stdout)
	case "__complete":
		// The hidden half of tab-completion: the shims `bif completion`
		// prints call this, nothing else does, and so it is absent from the
		// usage above and from the listing below. It gets the preview
		// connection because `bif preview down <TAB>` completes live tags;
		// see previewNames for the deadline and the silence that keeps that
		// from ever costing the shell anything.
		return completeCmd(ctx, args[1:], stdout, connectPreview)
	default:
		outf(stdout, "Unknown command: %s\n", cmd)
		outf(stdout, "Available commands: %s\n", strings.Join(topLevelCommands, ", "))
		return 1
	}
}

// readOnly narrows a cluster connection down to the pod reads `bif status`
// makes. The wider seam exists for exactly one caller — promote, which patches
// an ArgoCD Application — and this keeps it out of reach of the other: nothing
// on the status path can grow a write without changing this line first.
func readOnly(connect func() (promoter, error)) func() (podLister, error) {
	return func() (podLister, error) { return connect() }
}

// dialCluster opens a direct connection to the Kubernetes API — in-cluster
// config when there is one, otherwise ~/.kube/config. Note what is absent: no
// bifrost URL, no bearer token, no HTTP client for the service this tool
// manages.
func dialCluster() (promoter, error) {
	c, err := kube.New(argoNamespace)
	if err != nil {
		return nil, err
	}
	return c, nil
}

// defaultGCPProject is the project whose Cloud Build history `bif status`
// reads, overridable through GCP_PROJECT — the same variable bifrost's own
// config reads, so an operator pointing the two at one project sets one name.
// A constant default, like previewclient.DefaultBaseURL: one fleet, one
// project, and requiring the variable would mean the build column silently
// never appeared for anyone who hadn't heard of it.
const defaultGCPProject = "ethans-services"

// dialBuilds opens the Cloud Build client, using Application Default
// Credentials (gcloud ADC locally). Its failure is not the command's failure:
// statusCmd renders the column as unavailable and carries on, so an operator
// with no gcloud login still gets the deployment status they came for.
//
// The Cloud Build locations to read come from CLOUD_BUILD_LOCATIONS, the
// variable bifrost's own config reads, with the same default (global, where
// 1st-gen triggers build, and us-central1, where 2nd-gen ones do); see
// buildLocations. A value that does not parse is a dial failure like any
// other: the column reads unavailable and stderr says why.
func dialBuilds(ctx context.Context) (buildLister, error) {
	project := os.Getenv("GCP_PROJECT")
	if project == "" {
		project = defaultGCPProject
	}
	locations, err := buildLocations(os.Getenv)
	if err != nil {
		return nil, err
	}
	c, err := gcb.New(ctx, project, locations)
	if err != nil {
		return nil, err
	}
	return locatedBuilds{Client: c, locations: locations}, nil
}

// locatedBuilds is the Cloud Build client together with the locations it
// reads, which `bif status` needs to tell some locations failing from all of
// them failing (see fetchBuilds).
type locatedBuilds struct {
	gcb.Client
	locations []string
}

func (l locatedBuilds) Locations() []string { return l.locations }

// buildLocations reads CLOUD_BUILD_LOCATIONS through getenv, so a test can
// hand it an environment without touching the process's.
func buildLocations(getenv func(string) string) ([]string, error) {
	return gcb.ParseLocations(getenv(gcb.LocationsEnv))
}

// dialDigests opens the Artifact Registry reader `bif status --attention` uses
// to tell a new TAG apart from new CONTENT, on the same Application Default
// Credentials dialBuilds reads Cloud Build with — no shelling out to gcloud,
// and one token per invocation rather than one per service (internal/oci.New).
//
// Its failure is not the command's failure, and it is not an all-clear either:
// the attention check falls back to comparing tags and warns, which is exactly
// what it did before this existed. A registry that cannot be read must never be
// able to make a real stalled sync disappear.
func dialDigests(ctx context.Context) (digestResolver, error) {
	r, err := oci.New(ctx)
	if err != nil {
		return nil, err
	}
	return r, nil
}

// dialCommits builds the GitHub reader `bif promote` and `bif status -v/-vv`
// describe commits with. It is only called when there is a range to describe.
//
// Finding a token is the CLI's job and happens here (discoverGitHubToken);
// internal/commitlog takes one as an argument and reads no environment. No
// token is not an error: public repos read anonymously, and a private one
// answers 404, which the callers report in one line and otherwise ignore.
func dialCommits(ctx context.Context) (commitReader, error) {
	return commitlog.New(discoverGitHubToken(ctx, os.Getenv, ghAuthToken)), nil
}

// loadEmbeddedRegistry is registry.Load, as a variable so a test can run the
// commands against a registry the embedded one cannot provide (see
// withRepoOverride in status_test.go).
var loadEmbeddedRegistry = registry.Load

// loadRegistry returns the embedded fleet registry, reporting a load failure
// on stderr. go:embed means this needs no network, which is what lets it
// retire ib.py's hand-maintained SERVICES without costing the
// works-when-bifrost-is-down property.
func loadRegistry(stderr io.Writer) (registry.Registry, bool) {
	reg, err := loadEmbeddedRegistry()
	if err != nil {
		outf(stderr, "Error: loading the service registry: %v\n", err)
		return nil, false
	}
	return reg, true
}

// validateApp mirrors ib.py's validate_app, including printing to stdout. Both
// status and promote call it before connecting, so a typo'd service name fails
// the same way whether or not the cluster is reachable — and, for promote,
// before anything could possibly be written.
func validateApp(stdout io.Writer, apps []string, app string) bool {
	if slices.Contains(apps, app) {
		return true
	}
	outf(stdout, "Unknown service: %s\n", app)
	outf(stdout, "Known services: %s\n", strings.Join(apps, ", "))
	return false
}

// resolveApps turns the positional arguments of `bif status` and `bif promote`
// into the list of services to act on. Both commands take one or more names.
//
// EVERY name is validated before ANY of them is returned, and both callers run
// this before dialling the cluster. So a typo in the third argument fails
// before the first cluster read, and — for promote — before anything could
// possibly be written. Validating lazily, service by service, would have
// `bif promote bifrost comsm` promote bifrost first and complain afterwards,
// which is the shape of mistake this command must not make. Only the first bad
// name is reported: the second one's message would repeat the same
// known-services list, and the operator is going to re-read their argv either
// way.
//
// Names are DEDUPED, keeping the first occurrence, and the order is the ORDER
// GIVEN rather than registry order. Both follow from what the argument list is:
// the operator typed a sequence, so the output reads back in the sequence they
// typed, and `bif promote bifrost bifrost` names one service twice rather than
// asking for two promotions of it. Deduping here also means neither command has
// to be re-checked for what a repeated name would do to it — promote would
// otherwise plan the same write twice and report the second one against a prod
// tag the first had already moved.
func resolveApps(stdout io.Writer, known, args []string) ([]string, bool) {
	for _, app := range args {
		if !validateApp(stdout, known, app) {
			return nil, false
		}
	}
	seen := make(map[string]struct{}, len(args))
	out := make([]string, 0, len(args))
	for _, app := range args {
		if _, dup := seen[app]; dup {
			continue
		}
		seen[app] = struct{}{}
		out = append(out, app)
	}
	return out, true
}

// outf and outln write to a command's output stream and deliberately discard
// the write error. A CLI's stdout write fails for one reason worth naming —
// EPIPE, from `bif status -q | head -1` — and the right answer to a closed pipe
// is to finish quietly, not to report a problem with the cluster. Discarding
// it once here beats an unread error at every call site.
func outf(w io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(w, format, args...)
}

func outln(w io.Writer, args ...any) {
	_, _ = fmt.Fprintln(w, args...)
}

// takeFlag removes every occurrence of the given aliases from args and reports
// whether any was present. This reproduces ib.py's `"-q" in args`-then-filter
// idiom, which accepts the flag anywhere in the argument list — `bif status -q
// bifrost` and `bif status bifrost -q` are the same command, and scripts rely
// on both.
func takeFlag(args []string, aliases ...string) ([]string, bool) {
	found := false
	out := make([]string, 0, len(args))
	for _, arg := range args {
		matched := false
		for _, alias := range aliases {
			if arg == alias {
				matched = true
				break
			}
		}
		if matched {
			found = true
			continue
		}
		out = append(out, arg)
	}
	return out, found
}
