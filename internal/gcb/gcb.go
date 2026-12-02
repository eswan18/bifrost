// Package gcb reads recent Google Cloud Build history so the UI can show
// per-service build status ("building", "build failed"), and runs the preview
// build triggers.
//
// # Locations
//
// Cloud Build keeps triggers and builds per location. A 1st-gen trigger (a
// repository connected through the old GitHub App mapping) lives in "global",
// and so do the builds it starts. A 2nd-gen trigger (a repository linked to a
// regional repository connection) lives in its connection's region, and its
// builds run there. The legacy, location-less paths (projects/P/triggers,
// projects/P/builds) reach global and nothing else — the generated client says
// so of every one of them — so a regional trigger has to be run, and its
// builds read, through projects/P/locations/L/....
//
// So global keeps the legacy calls, request for request, and every other
// location uses the locations paths. A fleet configured with global alone
// talks to Cloud Build exactly as bifrost did before it knew about locations.
// Which locations to look in is configuration (CLOUD_BUILD_LOCATIONS, see
// ParseLocations), and each trigger carries the location it was found in, so
// every service can be in a different one and moving a service is a change to
// its trigger, not to bifrost.
package gcb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	cloudbuild "google.golang.org/api/cloudbuild/v1"
	"google.golang.org/api/option"
)

// Global is the location of every 1st-gen trigger and of the builds those
// triggers start: the only one the legacy paths reach.
const Global = "global"

// LocationsEnv is the environment variable that lists the Cloud Build
// locations to look in. bifrost's config and `bif` both read it, so pointing
// the two at the same locations is one setting, as GCP_PROJECT is.
const LocationsEnv = "CLOUD_BUILD_LOCATIONS"

// defaultLocations is what an unset LocationsEnv means: global, where every
// 1st-gen trigger is, and us-central1, the cluster's region, where 2nd-gen
// triggers go because a 2nd-gen trigger must be in its repository
// connection's region. Listing a location that holds nothing costs one empty
// list call per read and changes no answer.
var defaultLocations = []string{Global, "us-central1"}

// DefaultLocations returns the locations used when LocationsEnv is unset. A
// fresh slice each call, so no caller can change another's default.
func DefaultLocations() []string { return slices.Clone(defaultLocations) }

// locationName is the shape of a Cloud Build location: "global", or a region,
// which Google names area-direction-number ("us-central1", "europe-west2",
// "northamerica-northeast1").
var locationName = regexp.MustCompile(`^(global|[a-z]+-[a-z]+[0-9]+)$`)

// ParseLocations reads LocationsEnv: a comma-separated list such as
// "global,us-central1". Empty or unset means DefaultLocations. Spaces around a
// name and empty entries are ignored, and a repeated name counts once; the
// order is kept, because it is the order of preference between two regions
// (see Triggers.Pick).
//
// Each name must be "global" or shaped like a region, so most typos ("globl",
// "us-central", "us-centrall", "us-central-1") stop bifrost at start-up. The
// shape is all that is checked: a well-formed name for a region that does not
// exist, or holds nothing, passes here, and shows up instead as that
// location's error, or its count of zero triggers, in the start-up log.
//
// A list without "global" is accepted, for the day every service has moved to
// a regional trigger, but it hides every 1st-gen trigger and build; see
// NoGlobalWarning, which both bifrost and bif print.
func ParseLocations(s string) ([]string, error) {
	if strings.TrimSpace(s) == "" {
		return DefaultLocations(), nil
	}
	var out []string
	for _, part := range strings.Split(s, ",") {
		loc := strings.TrimSpace(part)
		if loc == "" {
			continue
		}
		if !locationName.MatchString(loc) {
			return nil, fmt.Errorf("%s: %q is not a Cloud Build location (want ids such as %q or %q)", LocationsEnv, loc, Global, "us-central1")
		}
		if !slices.Contains(out, loc) {
			out = append(out, loc)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%s=%q names no location", LocationsEnv, s)
	}
	return out, nil
}

// NoGlobalWarning is the warning to print when locations leaves out global,
// and "" when it does not. Leaving it out is allowed, but never silent: with
// it gone, every 1st-gen trigger and every build one starts is out of sight,
// so a service still on 1st-gen loses its badge, pipeline link and previews.
func NoGlobalWarning(locations []string) string {
	if slices.Contains(locations, Global) {
		return ""
	}
	return fmt.Sprintf("WARNING: %s=%s leaves out %s: 1st-gen triggers and their builds will not be found, so any service still on one has no build status, pipeline link or preview builds",
		LocationsEnv, strings.Join(locations, ","), Global)
}

// LocationTimeout bounds each location's part of a read that spans locations
// (LatestBuilds, Triggers), every page of it included. A location that does
// not answer in time becomes a LocationError like any other failure, so one
// hung region costs its own answer and this long, and never holds up the
// other locations, a page of the web UI, or bifrost's start-up. Five seconds
// is far above a healthy list call (well under a second) and below the
// deadlines of the requests that wait on it.
const LocationTimeout = 5 * time.Second

// isGlobal reports whether location is reached through the legacy paths. An
// empty location is global: it is what every trigger was before triggers
// carried a location, and the zero value of Trigger and BuildRef.
func isGlobal(location string) bool { return location == "" || location == Global }

// Trigger is one Cloud Build trigger and the location it lives in.
type Trigger struct {
	// ID is the trigger's id, a UUID: what the legacy run call takes and what
	// a builds.list trigger_id filter matches.
	ID string
	// Location is Global for a 1st-gen trigger, or a region such as
	// "us-central1" for a 2nd-gen one. Empty means Global.
	Location string
}

// BuildRef is one build and the location it runs in, which is always the
// location of the trigger that started it.
type BuildRef struct {
	ID       string
	Location string // as Trigger.Location
}

// BuildStatus is the most recent build for one repo.
type BuildStatus struct {
	// Status is Cloud Build's raw status: QUEUED, PENDING, WORKING, SUCCESS,
	// FAILURE, INTERNAL_ERROR, TIMEOUT, CANCELLED, EXPIRED.
	Status string
	SHA    string // short commit SHA the build is building
	// LogURL is Cloud Build's own console link to the build log. It is the
	// API's value, so for a regional build it already names the build's
	// region.
	LogURL string
	// StartTime is when the build began executing (zero while queued);
	// FinishTime is when it completed (zero while in progress).
	StartTime  time.Time
	FinishTime time.Time
}

// InProgress reports whether the build is still running.
func (b BuildStatus) InProgress() bool {
	switch b.Status {
	case "QUEUED", "PENDING", "WORKING":
		return true
	}
	return false
}

// Failed reports whether the build ended unsuccessfully. CANCELLED is not a
// failure: it was deliberate.
func (b BuildStatus) Failed() bool {
	switch b.Status {
	case "FAILURE", "INTERNAL_ERROR", "TIMEOUT", "EXPIRED":
		return true
	}
	return false
}

// Client provides the latest build per GitHub repo name, and runs and follows
// triggers in whatever location each one lives.
type Client interface {
	// LatestBuilds returns the newest mainline build per repo across every
	// configured location. When some locations could not be read it returns
	// what the others answered together with a LocationErrors naming the
	// missing ones; see LocationFailed.
	LatestBuilds(ctx context.Context) (map[string]BuildStatus, error)
	// RunTrigger starts trigger against branch, in the trigger's location,
	// and returns the build it started.
	RunTrigger(ctx context.Context, trigger Trigger, branch string) (BuildRef, error)
	// GetBuild fetches one build's current status from its location.
	GetBuild(ctx context.Context, build BuildRef) (BuildStatus, error)
	// FindSuccessfulBuild reports whether trigger has already built commit
	// successfully, and what short SHA that build produced. It looks in the
	// trigger's location.
	FindSuccessfulBuild(ctx context.Context, trigger Trigger, commit string) (shortSHA string, found bool, err error)
	// Triggers lists every build trigger in the configured locations, by
	// name. Like LatestBuilds it returns what the locations that answered
	// said, with a LocationErrors naming any that did not.
	Triggers(ctx context.Context) (Triggers, error)
}

type client struct {
	svc       *cloudbuild.Service
	project   string
	locations []string
	// timeout is LocationTimeout, a field so this package's tests can
	// shorten it.
	timeout time.Duration
}

// New returns a Client using Application Default Credentials (workload
// identity in-cluster, gcloud ADC locally). locations is where LatestBuilds
// and Triggers look (see ParseLocations); nil means DefaultLocations. opts
// are passed to the Cloud Build service, which is how a test points the
// client at a fake.
func New(ctx context.Context, project string, locations []string, opts ...option.ClientOption) (Client, error) {
	svc, err := cloudbuild.NewService(ctx, opts...)
	if err != nil {
		return nil, err
	}
	if len(locations) == 0 {
		locations = DefaultLocations()
	}
	return &client{svc: svc, project: project, locations: locations, timeout: LocationTimeout}, nil
}

// eachLocation runs read once per configured location, concurrently, each
// under its own LocationTimeout, and returns the locations' results in
// configured order plus a LocationErrors for those that failed or ran out of
// time.
func eachLocation[T any](ctx context.Context, c *client, read func(ctx context.Context, location string) (T, error)) ([]T, []bool, error) {
	results := make([]T, len(c.locations))
	errs := make([]error, len(c.locations))
	var wg sync.WaitGroup
	for i, loc := range c.locations {
		wg.Add(1)
		go func() {
			defer wg.Done()
			lctx, cancel := ctx, context.CancelFunc(func() {})
			if c.timeout > 0 {
				lctx, cancel = context.WithTimeout(ctx, c.timeout)
			}
			defer cancel()
			results[i], errs[i] = read(lctx, loc)
			// Say so when it was this location's own bound that ran out,
			// rather than the caller's: "no answer within 5s" is the
			// diagnosis, a bare deadline is not.
			if errs[i] != nil && lctx.Err() == context.DeadlineExceeded && ctx.Err() == nil {
				errs[i] = fmt.Errorf("no answer within %s: %w", c.timeout, errs[i])
			}
		}()
	}
	wg.Wait()

	answered := make([]bool, len(c.locations))
	var failed []LocationError
	for i, loc := range c.locations {
		if errs[i] != nil {
			failed = append(failed, LocationError{Location: loc, Err: errs[i]})
			continue
		}
		answered[i] = true
	}
	return results, answered, joinLocationErrors(failed)
}

// locationPath is a location's resource name, the parent of its triggers and
// builds.
func locationPath(project, location string) string {
	return "projects/" + project + "/locations/" + location
}

// ---- locations that could not be read --------------------------------------

// LocationError is one location's failure in a read that spans locations.
type LocationError struct {
	Location string
	Err      error
}

func (e LocationError) Error() string {
	return "cloud build location " + e.Location + ": " + e.Err.Error()
}

func (e LocationError) Unwrap() error { return e.Err }

// LocationErrors is what LatestBuilds and ListTriggers return when some of
// the configured locations could not be read. Both still return what the
// other locations answered, so it records which part of the answer is
// missing, and lets each caller decide whether a partial answer is usable.
type LocationErrors []LocationError

func (e LocationErrors) Error() string {
	msgs := make([]string, len(e))
	for i, le := range e {
		msgs[i] = le.Error()
	}
	return strings.Join(msgs, "; ")
}

func (e LocationErrors) Unwrap() []error {
	errs := make([]error, len(e))
	for i, le := range e {
		errs[i] = le
	}
	return errs
}

// joinLocationErrors is nil for no failures, so a caller's err != nil check
// works; a nil LocationErrors held in an error interface would not be nil.
func joinLocationErrors(errs []LocationError) error {
	if len(errs) == 0 {
		return nil
	}
	return LocationErrors(errs)
}

// LocationFailed reports whether err, from LatestBuilds or ListTriggers,
// leaves location's part of the answer unknown. A nil err leaves nothing
// unknown. An error that names no locations — anything but a LocationErrors —
// could have hidden any location, so it counts as every one failing.
func LocationFailed(err error, location string) bool {
	if err == nil {
		return false
	}
	var le LocationErrors
	if !errors.As(err, &le) {
		return true
	}
	if location == "" {
		location = Global
	}
	return slices.ContainsFunc(le, func(e LocationError) bool { return e.Location == location })
}

// ---- triggers ----------------------------------------------------------------

// Triggers is every build trigger found in the configured locations, by
// name. A name found in more than one location has one entry per location,
// in the order the locations are configured; Pick decides between them.
type Triggers map[string][]Trigger

// Triggers lists the build triggers in every configured location. bifrost
// calls it once at start-up, to know which trigger to run for a preview and
// which build history each service card links to; `bif status` calls it to
// know where each service builds.
//
// global is listed with the legacy call, every other location with the
// locations call, concurrently, each to its last page and under its own
// LocationTimeout. A location that fails or runs out of time does not stop the
// others: the result holds what was found, and the error is a LocationErrors
// naming what was not.
func (c *client) Triggers(ctx context.Context) (Triggers, error) {
	lists, answered, err := eachLocation(ctx, c, c.triggersIn)
	out := Triggers{}
	for i, loc := range c.locations {
		if !answered[i] {
			continue
		}
		for _, t := range lists[i] {
			if t.Name != "" && t.Id != "" {
				out[t.Name] = append(out[t.Name], Trigger{ID: t.Id, Location: loc})
			}
		}
	}
	return out, err
}

// triggersIn is every trigger in one location, page by page. The first
// page's request is exactly the one bifrost has always sent for global; only
// the pages after it carry a pageToken.
func (c *client) triggersIn(ctx context.Context, location string) ([]*cloudbuild.BuildTrigger, error) {
	var all []*cloudbuild.BuildTrigger
	token := ""
	for {
		var resp *cloudbuild.ListBuildTriggersResponse
		var err error
		if isGlobal(location) {
			call := c.svc.Projects.Triggers.List(c.project)
			if token != "" {
				call = call.PageToken(token)
			}
			resp, err = call.Context(ctx).Do()
		} else {
			call := c.svc.Projects.Locations.Triggers.List(locationPath(c.project, location))
			if token != "" {
				call = call.PageToken(token)
			}
			resp, err = call.Context(ctx).Do()
		}
		if err != nil {
			return nil, err
		}
		all = append(all, resp.Triggers...)
		if resp.NextPageToken == "" {
			return all, nil
		}
		if resp.NextPageToken == token {
			return nil, fmt.Errorf("trigger list returned the page token %q twice", token)
		}
		token = resp.NextPageToken
	}
}

// Pick returns the trigger bifrost uses for each of names that exists
// anywhere, keyed by name. A name that exists nowhere is simply absent, as it
// always was.
//
// A name can exist in two locations while a service moves from a 1st-gen
// trigger to a 2nd-gen one: the new regional trigger is made before the old
// global one is deleted, so the service is never without one. The regional
// trigger wins. The move only ever goes from global to a region, so the
// regional trigger is the new one — the one its owner has just made and means
// to keep — and preferring it means deleting the old one later changes
// nothing bifrost does. Between two regions, which no planned move produces,
// the one listed first in CLOUD_BUILD_LOCATIONS wins.
//
// For each such name warn gets one line naming every location the name was
// found in and the one that won, so a duplicate left behind is visible in the
// start-up log rather than silent.
func (t Triggers) Pick(names []string, warn func(string)) map[string]Trigger {
	out := make(map[string]Trigger, len(names))
	for _, name := range names {
		found := t[name]
		if len(found) == 0 {
			continue
		}
		use := found[0]
		for _, f := range found {
			if !isGlobal(f.Location) {
				use = f
				break
			}
		}
		out[name] = use
		if len(found) > 1 && warn != nil {
			where := make([]string, len(found))
			for i, f := range found {
				where[i] = fmt.Sprintf("%s (id %s)", f.Location, f.ID)
			}
			warn(fmt.Sprintf("cloud build trigger %s exists in %s; using the one in %s (a regional trigger wins over a global one). Delete the other once the move is done.",
				name, strings.Join(where, " and "), use.Location))
		}
	}
	return out
}

// ---- latest builds -----------------------------------------------------------

// latestBuildsPageSize is how many builds LatestBuilds reads per location.
// One page is plenty: the page covers far more builds than there are
// services, and a service whose last build fell off the page simply shows no
// build badge.
const latestBuildsPageSize = 50

// LatestBuilds lists each location's recent builds (newest first), merges
// them newest first, and keeps the newest one per repo.
//
// The locations are read concurrently, one list call each, whatever the
// number of services: with the default configuration that is two calls where
// there used to be one, and with global alone it is exactly the one call it
// always was. A location that fails does not take the others' answers with
// it — they are returned together with a LocationErrors — because whether a
// partial answer is usable depends on the caller: the Apps tab keeps it for
// the services whose trigger lives in a location that answered (see
// web.Handlers.buildFor), while `bif status` cannot tell which services a
// missing location would have changed and reads the whole column as
// unavailable.
func (c *client) LatestBuilds(ctx context.Context) (map[string]BuildStatus, error) {
	lists, answered, err := eachLocation(ctx, c, func(ctx context.Context, loc string) ([]*cloudbuild.Build, error) {
		return c.listBuilds(ctx, loc, "", latestBuildsPageSize)
	})
	var merged [][]*cloudbuild.Build
	for i := range lists {
		if answered[i] {
			merged = append(merged, lists[i])
		}
	}
	return latestByRepo(newestFirst(merged)), err
}

// listBuilds is one page of one location's build history, newest first (the
// API's ordering). global uses the legacy call with exactly the parameters
// bifrost always sent; an empty filter sends none.
func (c *client) listBuilds(ctx context.Context, location, filter string, pageSize int64) ([]*cloudbuild.Build, error) {
	var resp *cloudbuild.ListBuildsResponse
	var err error
	if isGlobal(location) {
		call := c.svc.Projects.Builds.List(c.project).PageSize(pageSize)
		if filter != "" {
			call = call.Filter(filter)
		}
		resp, err = call.Context(ctx).Do()
	} else {
		call := c.svc.Projects.Locations.Builds.List(locationPath(c.project, location)).PageSize(pageSize)
		if filter != "" {
			call = call.Filter(filter)
		}
		resp, err = call.Context(ctx).Do()
	}
	if err != nil {
		return nil, err
	}
	return resp.Builds, nil
}

// newestFirst merges per-location build lists, each already newest first,
// into one list ordered newest first by CreateTime. One list is returned as
// it came, so a single location's answer is exactly the API's ordering, as it
// was before there were locations to merge. The sort is stable, so builds
// with equal (or unparseable) create times keep their locations' order.
func newestFirst(lists [][]*cloudbuild.Build) []*cloudbuild.Build {
	if len(lists) == 1 {
		return lists[0]
	}
	var all []*cloudbuild.Build
	for _, l := range lists {
		all = append(all, l...)
	}
	sort.SliceStable(all, func(i, j int) bool {
		return parseTime(all[i].CreateTime).After(parseTime(all[j].CreateTime))
	})
	return all
}

// parseTime parses Cloud Build's RFC3339 timestamps; zero time on empty or
// malformed input.
func parseTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

// previewTriggerSuffix is what every preview build's trigger is named with
// ("{service}-preview-build"). The convention is not incidental: the preview
// orchestrator looks its triggers up by exactly this name (see
// preview.Orchestrator.Triggers and main.go's previewTriggers), and
// docs/preview-environments.md's onboarding steps require it, so a preview
// trigger that didn't match this would already be broken for other reasons.
const previewTriggerSuffix = "-preview-build"

// isPreviewBuild reports whether b came from a service's preview-build
// trigger rather than its mainline one.
//
// TRIGGER_NAME is a default substitution Cloud Build sets on every
// trigger-invoked build and returns in the Build resource, so this needs no
// extra API call and no trigger-ID plumbing. A build without it (a
// manually-submitted one) is not a preview build — but those carry no
// REPO_NAME either, so latestByRepo has already dropped them.
func isPreviewBuild(b *cloudbuild.Build) bool {
	return strings.HasSuffix(b.Substitutions["TRIGGER_NAME"], previewTriggerSuffix)
}

// latestByRepo maps repo name → newest build. Builds must be ordered newest
// first (the API's default ordering, or newestFirst's merge); the first build
// seen per repo wins.
//
// Preview builds are excluded outright, not merely ranked below mainline
// ones. They share their service's REPO_NAME with the mainline builds, so
// without this a failed preview build — someone's branch that doesn't
// compile — would become the newest build for that repo and light the
// service's Apps-tab BUILD cell up as "✗ build failed" while `main` was
// perfectly healthy: a preview failure masquerading as a fleet failure. The
// Apps tab is a view of the fleet, and a preview build is not a fleet fact;
// where it does belong is the Previews tab, which reads the build through the
// orchestrator (bifrost/error, log URL and all) rather than through here.
func latestByRepo(builds []*cloudbuild.Build) map[string]BuildStatus {
	out := map[string]BuildStatus{}
	for _, b := range builds {
		repo := b.Substitutions["REPO_NAME"]
		if repo == "" {
			continue // manually-submitted build, not from a trigger
		}
		if isPreviewBuild(b) {
			continue
		}
		if _, ok := out[repo]; ok {
			continue
		}
		out[repo] = statusOf(b)
	}
	return out
}

func statusOf(b *cloudbuild.Build) BuildStatus {
	return BuildStatus{
		Status:     b.Status,
		SHA:        b.Substitutions["SHORT_SHA"],
		LogURL:     b.LogUrl,
		StartTime:  parseTime(b.StartTime),
		FinishTime: parseTime(b.FinishTime),
	}
}

// ---- running a trigger and following its build -------------------------------

// buildIDFromOperation extracts the created build's ID from a trigger-run
// Operation's metadata (a cloudbuild.BuildOperationMetadata JSON blob). The
// legacy and the regional run calls both answer with this shape.
func buildIDFromOperation(meta []byte) (string, error) {
	var m struct {
		Build struct {
			Id string `json:"id"`
		} `json:"build"`
	}
	if err := json.Unmarshal(meta, &m); err != nil {
		return "", err
	}
	if m.Build.Id == "" {
		return "", errors.New("operation metadata has no build id")
	}
	return m.Build.Id, nil
}

// RunTrigger runs trigger for branch in the trigger's own location.
//
// A global trigger keeps the legacy call, whose body is the RepoSource
// itself. A regional one must be run through the locations path ("the POST
// request that does not include the location endpoint in the path can only be
// used when running global triggers"), whose body is a RunBuildTriggerRequest
// carrying the branch in Source; its projectId and triggerId repeat what the
// path says, as the API documents them as required. The build runs where its
// trigger does, so that is the location the returned BuildRef names.
func (c *client) RunTrigger(ctx context.Context, trigger Trigger, branch string) (BuildRef, error) {
	var op *cloudbuild.Operation
	var err error
	if isGlobal(trigger.Location) {
		op, err = c.svc.Projects.Triggers.Run(c.project, trigger.ID,
			&cloudbuild.RepoSource{BranchName: branch}).Context(ctx).Do()
	} else {
		op, err = c.svc.Projects.Locations.Triggers.Run(
			locationPath(c.project, trigger.Location)+"/triggers/"+trigger.ID,
			&cloudbuild.RunBuildTriggerRequest{
				ProjectId: c.project,
				TriggerId: trigger.ID,
				Source:    &cloudbuild.RepoSource{BranchName: branch},
			}).Context(ctx).Do()
	}
	if err != nil {
		return BuildRef{}, err
	}
	id, err := buildIDFromOperation(op.Metadata)
	if err != nil {
		return BuildRef{}, err
	}
	return BuildRef{ID: id, Location: trigger.Location}, nil
}

// GetBuild reads one build from its own location: the legacy call for
// global, the locations call otherwise.
func (c *client) GetBuild(ctx context.Context, build BuildRef) (BuildStatus, error) {
	var b *cloudbuild.Build
	var err error
	if isGlobal(build.Location) {
		b, err = c.svc.Projects.Builds.Get(c.project, build.ID).Context(ctx).Do()
	} else {
		b, err = c.svc.Projects.Locations.Builds.Get(
			locationPath(c.project, build.Location) + "/builds/" + build.ID).Context(ctx).Do()
	}
	if err != nil {
		return BuildStatus{}, err
	}
	return statusOf(b), nil
}

// ---- finding an earlier build of a commit ------------------------------------

// priorBuildPageSize bounds FindSuccessfulBuild's single List call. There is
// deliberately NO pagination: this is an optimization, and a commit whose
// successful build has fallen off the first page of its own trigger's history
// simply reads as "not built", which costs one rebuild and never a wrong
// answer. 100 is far more than the handful of preview builds a trigger
// accumulates between a teardown and the recreate this exists to serve —
// every preview trigger in this project has 13 successful builds in its
// entire history — while staying one page of one API call.
const priorBuildPageSize = 100

// priorBuildFilter is the server-side filter FindSuccessfulBuild sends: the
// build's trigger, and a terminal SUCCESS.
//
// Only these two fields are pushed to the server, and the omission of the
// commit is the interesting part. Cloud Build's filter grammar was probed
// against this project's real build history, and it splits into three tiers:
//
//   - trigger_id and status are honored, individually and ANDed together.
//     (`trigger_id=<api trigger> AND substitutions.COMMIT_SHA=<a bifrost
//     commit>` correctly returns nothing, so both halves really are applied.)
//   - the substitutions.* namespace is accepted and, for `=`, appears to work
//     — but it is NOT trustworthy. `substitutions.COMMIT_SHA!="<sha>"` returns
//     exactly the one build WITH that SHA: the API silently evaluates `!=` as
//     `=` rather than rejecting it. A grammar that answers a supported-looking
//     expression with the opposite of the truth is not one to push a
//     correctness-relevant predicate into.
//   - other shapes are rejected outright (`substitutions["KEY"]="v"`, `status
//     IN (...)`) or silently match nothing (`substitutions.COMMIT_SHA:"70c8"`).
//
// So the commit match happens CLIENT-SIDE, over the bounded page this filter
// returns (see successfulBuildFor). The server-side half is what keeps that
// page small and relevant; the client-side half is what makes the answer
// correct.
//
// That probing was of the global, legacy list. A regional trigger's builds
// are listed through the locations path with the same filter.
func priorBuildFilter(triggerID string) string {
	return fmt.Sprintf("trigger_id=%q AND status=%q", triggerID, "SUCCESS")
}

// FindSuccessfulBuild answers "has trigger already built commit
// successfully, and what image tag did that build produce?", looking in the
// trigger's own location, where its builds run.
//
// found=false with a nil error is the ORDINARY answer, not a failure: most
// commits have never been built. The three states callers must tell apart are
// therefore (shortSHA, true, nil) — reuse this tag; ("", false, nil) — no such
// build, go build one; and ("", false, err) — could not tell, which callers
// should also treat as "go build one" rather than as fatal.
//
// This answers "did a build for this commit succeed?", which is a PROXY for
// "does the image exist?". The two diverge only if the image is deleted after
// being built, and asking Artifact Registry directly would cost a new client,
// a new IAM grant and an infra deploy — where this reuses the Cloud Build
// service and viewer role bifrost already has. The exposure is identical to
// the one bifrost's namespace-annotation reuse path already carries and
// already documents: there is no Artifact Registry cleanup policy today, and
// if one is added, either path fails the same clean way (ImagePullBackOff,
// caught by the preview's readiness wait).
func (c *client) FindSuccessfulBuild(ctx context.Context, trigger Trigger, commit string) (string, bool, error) {
	if trigger.ID == "" || commit == "" {
		return "", false, nil
	}
	builds, err := c.listBuilds(ctx, trigger.Location, priorBuildFilter(trigger.ID), priorBuildPageSize)
	if err != nil {
		return "", false, err
	}
	shortSHA, found := successfulBuildFor(builds, commit)
	return shortSHA, found, nil
}

// successfulBuildFor returns the short SHA of the first build in builds that
// succeeded at commit. Builds arrive newest first (the API's default
// ordering), so the first match is the most recent one — which matters only
// for picking a tag among identical candidates, since every successful build
// of the same commit produces the same $SHORT_SHA.
//
// Status is re-checked here rather than trusted from the server-side filter,
// and a build with no SHORT_SHA is passed over rather than returned empty: the
// caller turns this string straight into a `preview-<sha>` image tag, so
// "" would name an image that cannot exist. Every rejection lands on the same
// side — not found, therefore build it — which is the safe direction.
func successfulBuildFor(builds []*cloudbuild.Build, commit string) (string, bool) {
	for _, b := range builds {
		if b.Status != "SUCCESS" || b.Substitutions["COMMIT_SHA"] != commit {
			continue
		}
		if shortSHA := b.Substitutions["SHORT_SHA"]; shortSHA != "" {
			return shortSHA, true
		}
	}
	return "", false
}
