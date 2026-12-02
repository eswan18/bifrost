package gcb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	cloudbuild "google.golang.org/api/cloudbuild/v1"
	"google.golang.org/api/option"
)

// build is a mainline (`{repo}-build` trigger) build, the kind the Apps tab
// exists to show.
func build(repo, sha, status string) *cloudbuild.Build {
	return &cloudbuild.Build{
		Status: status,
		LogUrl: "https://console.cloud.google.com/build/" + sha,
		Substitutions: map[string]string{
			"REPO_NAME": repo, "SHORT_SHA": sha, "TRIGGER_NAME": repo + "-build",
		},
	}
}

// previewBuild is the same thing from the `{repo}-preview-build` trigger:
// identical REPO_NAME, so only TRIGGER_NAME tells the two apart. Substitution
// names and values match what the Cloud Build API really returns for these
// triggers.
func previewBuild(repo, sha, status string) *cloudbuild.Build {
	b := build(repo, sha, status)
	b.Substitutions["TRIGGER_NAME"] = repo + "-preview-build"
	return b
}

func TestLatestByRepo(t *testing.T) {
	// Newest first, as the API returns them.
	builds := []*cloudbuild.Build{
		build("bifrost", "abc1234", "WORKING"),
		build("bifrost", "0ldbu1ld", "SUCCESS"), // older, must lose to WORKING
		build("identity", "def5678", "FAILURE"),
		{Status: "SUCCESS"}, // manual build, no substitutions → skipped
	}
	got := latestByRepo(builds)
	if len(got) != 2 {
		t.Fatalf("got %d repos, want 2: %v", len(got), got)
	}
	if b := got["bifrost"]; b.Status != "WORKING" || b.SHA != "abc1234" {
		t.Errorf("bifrost = %+v, want newest WORKING abc1234", b)
	}
	if b := got["identity"]; b.Status != "FAILURE" || b.SHA != "def5678" {
		t.Errorf("identity = %+v, want FAILURE def5678", b)
	}
}

// A failed preview build must not become its service's fleet build status:
// the Apps tab would otherwise read "✗ build failed" for a service whose
// main is perfectly healthy.
func TestLatestByRepoExcludesPreviewBuilds(t *testing.T) {
	builds := []*cloudbuild.Build{
		previewBuild("footstrike-api", "bad0000", "FAILURE"), // newest, someone's branch
		build("footstrike-api", "g00d123", "SUCCESS"),        // the real mainline state
		previewBuild("identity", "prev111", "SUCCESS"),       // only ever preview-built
	}
	got := latestByRepo(builds)

	b, ok := got["footstrike-api"]
	if !ok {
		t.Fatalf("footstrike-api missing from %v, want its mainline build", got)
	}
	if b.Status != "SUCCESS" || b.SHA != "g00d123" {
		t.Errorf("footstrike-api = %+v, want the mainline SUCCESS g00d123, not the failed preview build", b)
	}
	if _, ok := got["identity"]; ok {
		t.Errorf("identity = %+v, want no entry at all: its only build is a preview build", got["identity"])
	}
}

func TestStatePredicates(t *testing.T) {
	cases := []struct {
		status     string
		inProgress bool
		failed     bool
	}{
		{"QUEUED", true, false},
		{"PENDING", true, false},
		{"WORKING", true, false},
		{"SUCCESS", false, false},
		{"CANCELLED", false, false}, // deliberate, not a failure
		{"FAILURE", false, true},
		{"INTERNAL_ERROR", false, true},
		{"TIMEOUT", false, true},
		{"EXPIRED", false, true},
		{"", false, false}, // zero value: no recent build
	}
	for _, tc := range cases {
		b := BuildStatus{Status: tc.status}
		if b.InProgress() != tc.inProgress {
			t.Errorf("%q InProgress = %v, want %v", tc.status, b.InProgress(), tc.inProgress)
		}
		if b.Failed() != tc.failed {
			t.Errorf("%q Failed = %v, want %v", tc.status, b.Failed(), tc.failed)
		}
	}
}

// ---- FindSuccessfulBuild ----------------------------------------------------

// commitBuild is a preview build as the API really returns one: COMMIT_SHA
// (the full SHA, what the caller matches on) and SHORT_SHA (what it wants
// back) are separate substitutions, and are deliberately unrelated strings
// here so an implementation that derived one from the other cannot pass.
func commitBuild(commit, shortSHA, status string) *cloudbuild.Build {
	return &cloudbuild.Build{
		Status: status,
		Substitutions: map[string]string{
			"COMMIT_SHA": commit, "SHORT_SHA": shortSHA,
			"TRIGGER_NAME": "footstrike-api-preview-build",
		},
	}
}

// TestPriorBuildFilterPushesOnlyTriggerAndStatus pins which predicates go to
// the server, and — the load-bearing half — which one deliberately does not.
//
// trigger_id and status are honored by Cloud Build's filter grammar; the
// substitutions.* namespace is accepted but silently mis-evaluates `!=` as
// `=`, so the commit match is done client-side instead (see priorBuildFilter).
// A filter that quietly grew a substitutions clause would look like it worked
// — the server would accept it — while resting on an expression the API is not
// contractually evaluating.
func TestPriorBuildFilterPushesOnlyTriggerAndStatus(t *testing.T) {
	got := priorBuildFilter("2648d672-e8c9-490a-81e3-6831a1c24c56")
	want := `trigger_id="2648d672-e8c9-490a-81e3-6831a1c24c56" AND status="SUCCESS"`
	if got != want {
		t.Errorf("priorBuildFilter = %q, want %q", got, want)
	}
	if strings.Contains(got, "substitutions") {
		t.Errorf("priorBuildFilter = %q, want no substitutions clause: Cloud Build accepts those but does not reliably evaluate them", got)
	}
}

func TestSuccessfulBuildFor(t *testing.T) {
	const commit = "c58881f6458cc5fd4ada8fd82bf1c8eaa8a7d9e2"
	cases := []struct {
		name   string
		builds []*cloudbuild.Build
		want   string
		found  bool
	}{
		{
			name:   "match",
			builds: []*cloudbuild.Build{commitBuild(commit, "c58881f", "SUCCESS")},
			want:   "c58881f", found: true,
		},
		{
			name:   "no build for this commit",
			builds: []*cloudbuild.Build{commitBuild("0000000000000000000000000000000000000000", "0000000", "SUCCESS")},
			want:   "", found: false,
		},
		{
			// The whole point of the SUCCESS test: a commit whose only build
			// FAILED has no image, and reusing its tag would apply a
			// Deployment naming something that was never pushed.
			name:   "only a failed build at this commit",
			builds: []*cloudbuild.Build{commitBuild(commit, "c58881f", "FAILURE")},
			want:   "", found: false,
		},
		{
			name: "a failed build does not shadow a successful one",
			builds: []*cloudbuild.Build{
				commitBuild(commit, "c58881f", "FAILURE"),
				commitBuild(commit, "c58881f", "SUCCESS"),
			},
			want: "c58881f", found: true,
		},
		{
			// In progress is not built yet either — no image has been pushed.
			name:   "still building",
			builds: []*cloudbuild.Build{commitBuild(commit, "c58881f", "WORKING")},
			want:   "", found: false,
		},
		{
			// Newest first is the API's ordering, so the first match wins.
			name: "newest match wins",
			builds: []*cloudbuild.Build{
				commitBuild(commit, "newest", "SUCCESS"),
				commitBuild(commit, "older", "SUCCESS"),
			},
			want: "newest", found: true,
		},
		{
			// The caller turns this straight into a `preview-<sha>` tag, so an
			// empty SHORT_SHA must read as not-found rather than as a match
			// naming an image that cannot exist.
			name:   "successful build with no short sha",
			builds: []*cloudbuild.Build{commitBuild(commit, "", "SUCCESS")},
			want:   "", found: false,
		},
		{name: "no builds at all", builds: nil, want: "", found: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, found := successfulBuildFor(tc.builds, commit)
			if got != tc.want || found != tc.found {
				t.Errorf("successfulBuildFor = (%q, %v), want (%q, %v)", got, found, tc.want, tc.found)
			}
		})
	}
}

// ---- a fake Cloud Build API ---------------------------------------------------

// testProject is the project every fake request is made in.
const testProject = "ethans-services"

// apiRequest is one request the fake received: what went over the wire.
type apiRequest struct {
	Method string
	// URI is the path and query exactly as sent, e.g.
	// "/v1/projects/ethans-services/builds?alt=json&pageSize=50&prettyPrint=false".
	// The client encodes queries with sorted keys, so it is deterministic.
	URI  string
	Body string
}

// fakeCloudBuild stands in for the Cloud Build API, on both the legacy paths
// (projects/P/builds, projects/P/triggers), which serve global only, and the
// locations paths (projects/P/locations/L/...), which serve any location. It
// records every request, so a test can assert exactly which calls were made
// and where, and answers from per-location data regardless of any filter —
// the server side is what's being observed here, not re-implemented.
type fakeCloudBuild struct {
	// builds and triggers are each location's data; builds newest first, as
	// the API returns them.
	builds   map[string][]*cloudbuild.Build
	triggers map[string][]*cloudbuild.BuildTrigger
	// failing locations answer every request with 403.
	failing map[string]bool
	// hanging locations never answer: the handler waits until the client
	// gives up on the request.
	hanging map[string]bool
	// nextPageToken, if set, is returned on every BUILD list: a caller that
	// paginates would come back for more, which is exactly what must not
	// happen.
	nextPageToken string
	// triggerPageSize, if set, serves each location's triggers that many to
	// a page, with a nextPageToken until the last; a caller that stops after
	// one page misses the rest.
	triggerPageSize int
	// runBuildID is the id of the build a trigger run starts.
	runBuildID string

	mu       sync.Mutex
	requests []apiRequest
}

func (f *fakeCloudBuild) recorded() []apiRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.requests)
}

// serve routes a request by its path. Legacy paths name no location and are
// global; a locations path names its location. Anything else is a 404, so a
// call to a path the real API does not have fails the test loudly.
func (f *fakeCloudBuild) serve(t *testing.T, w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.requests = append(f.requests, apiRequest{Method: r.Method, URI: r.URL.RequestURI(), Body: strings.TrimSpace(string(body))})
	f.mu.Unlock()

	rest, ok := strings.CutPrefix(r.URL.Path, "/v1/projects/"+testProject+"/")
	if !ok {
		http.NotFound(w, r)
		return
	}
	loc := Global
	if after, ok := strings.CutPrefix(rest, "locations/"); ok {
		loc, rest, _ = strings.Cut(after, "/")
	}
	if f.hanging[loc] {
		<-r.Context().Done()
		return
	}
	if f.failing[loc] {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"error":{"code":403,"message":"caller lacks cloudbuild.builds.list in `+loc+`","status":"PERMISSION_DENIED"}}`)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	switch {
	case r.Method == http.MethodGet && rest == "builds":
		_ = enc.Encode(cloudbuild.ListBuildsResponse{Builds: f.builds[loc], NextPageToken: f.nextPageToken})
	case r.Method == http.MethodGet && strings.HasPrefix(rest, "builds/"):
		id := strings.TrimPrefix(rest, "builds/")
		for _, b := range f.builds[loc] {
			if b.Id == id {
				_ = enc.Encode(b)
				return
			}
		}
		http.NotFound(w, r)
	case r.Method == http.MethodGet && rest == "triggers":
		_ = enc.Encode(f.triggerPage(loc, r.URL.Query().Get("pageToken")))
	case r.Method == http.MethodPost && strings.HasPrefix(rest, "triggers/") && strings.HasSuffix(rest, ":run"):
		meta, _ := json.Marshal(map[string]any{"build": map[string]string{"id": f.runBuildID}})
		_ = enc.Encode(cloudbuild.Operation{Name: "operations/run-1", Metadata: meta})
	default:
		t.Errorf("fake Cloud Build: no such endpoint %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	}
}

// triggerPage is one page of loc's triggers: all of them unless
// triggerPageSize is set, and then the page token names the first index.
func (f *fakeCloudBuild) triggerPage(loc, token string) cloudbuild.ListBuildTriggersResponse {
	all := f.triggers[loc]
	if f.triggerPageSize == 0 {
		return cloudbuild.ListBuildTriggersResponse{Triggers: all}
	}
	start := 0
	if token != "" {
		start, _ = strconv.Atoi(strings.TrimPrefix(token, "from-"))
	}
	end := min(start+f.triggerPageSize, len(all))
	resp := cloudbuild.ListBuildTriggersResponse{Triggers: all[start:end]}
	if end < len(all) {
		resp.NextPageToken = fmt.Sprintf("from-%d", end)
	}
	return resp
}

// service starts the fake and returns a Cloud Build service pointed at it.
func (f *fakeCloudBuild) service(t *testing.T) *cloudbuild.Service {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { f.serve(t, w, r) }))
	t.Cleanup(srv.Close)
	svc, err := cloudbuild.NewService(context.Background(),
		option.WithEndpoint(srv.URL), option.WithoutAuthentication())
	if err != nil {
		t.Fatalf("cloudbuild.NewService: %v", err)
	}
	return svc
}

// client is the real client, configured for locations, talking to the fake.
func (f *fakeCloudBuild) client(t *testing.T, locations ...string) *client {
	t.Helper()
	if len(locations) == 0 {
		locations = []string{Global}
	}
	return &client{svc: f.service(t), project: testProject, locations: locations, timeout: LocationTimeout}
}

// requestLines is every request as one "METHOD URI BODY" string, sorted:
// reads of several locations run concurrently, so their order is not part of
// what is asserted.
func requestLines(reqs []apiRequest) []string {
	out := make([]string, len(reqs))
	for i, r := range reqs {
		out[i] = strings.TrimSpace(r.Method + " " + r.URI + " " + r.Body)
	}
	slices.Sort(out)
	return out
}

// at stamps a build with a create time, which is what merging locations
// orders by.
func at(b *cloudbuild.Build, createTime string) *cloudbuild.Build {
	b.CreateTime = createTime
	return b
}

// ---- FindSuccessfulBuild --------------------------------------------------------

// globalTrigger is a 1st-gen preview trigger, as every existing service's is.
var globalTrigger = Trigger{ID: "trig-api", Location: Global}

// TestFindSuccessfulBuildQueriesAndMatches is the end-to-end check on the real
// client: what it sends (the filter, a bounded page size) and what it does
// with the answer (match the commit locally). The wire-level assertions are
// the reason this goes through a real service rather than calling
// successfulBuildFor directly — nothing else can see that the filter was
// actually attached to the request, or that the page is bounded.
func TestFindSuccessfulBuildQueriesAndMatches(t *testing.T) {
	const commit = "c58881f6458cc5fd4ada8fd82bf1c8eaa8a7d9e2"
	f := &fakeCloudBuild{builds: map[string][]*cloudbuild.Build{Global: {
		commitBuild("0000000000000000000000000000000000000000", "0000000", "SUCCESS"),
		commitBuild(commit, "c58881f", "SUCCESS"),
	}}}

	got, found, err := f.client(t).FindSuccessfulBuild(context.Background(), globalTrigger, commit)
	if err != nil {
		t.Fatalf("FindSuccessfulBuild: %v", err)
	}
	if !found || got != "c58881f" {
		t.Errorf("FindSuccessfulBuild = (%q, %v), want (%q, true)", got, found, "c58881f")
	}
	reqs := f.recorded()
	if len(reqs) != 1 {
		t.Fatalf("builds.list called %d times, want exactly 1", len(reqs))
	}
	// Spelled out literally rather than via priorBuildFilter: a test that
	// compared the wire against the same function that built it would agree
	// with any filter at all, including one that stopped narrowing.
	q := mustQuery(t, reqs[0].URI)
	if want := `trigger_id="trig-api" AND status="SUCCESS"`; q.Get("filter") != want {
		t.Errorf("filter sent = %q, want %q — the server-side narrowing is what keeps the page small", q.Get("filter"), want)
	}
	if q.Get("pageSize") == "" {
		t.Error("no pageSize sent: the lookup must bound how much history it pulls")
	}
}

func mustQuery(t *testing.T, uri string) url.Values {
	t.Helper()
	u, err := url.Parse(uri)
	if err != nil {
		t.Fatalf("parse %q: %v", uri, err)
	}
	return u.Query()
}

// TestFindSuccessfulBuildNotFoundIsNotAnError pins the distinction the whole
// return signature exists for: a commit nobody has built is the ORDINARY
// answer, and must be reported as (found=false, err=nil) rather than as a
// failure — the caller treats an error as "could not tell" and logs it, which
// would turn every first-ever build into a warning.
func TestFindSuccessfulBuildNotFoundIsNotAnError(t *testing.T) {
	f := &fakeCloudBuild{builds: map[string][]*cloudbuild.Build{Global: {
		commitBuild("0000000000000000000000000000000000000000", "0000000", "SUCCESS"),
	}}}
	got, found, err := f.client(t).FindSuccessfulBuild(context.Background(), globalTrigger, "beef99887766554433")
	if err != nil {
		t.Errorf("err = %v, want nil: a commit with no build is not a failure", err)
	}
	if found || got != "" {
		t.Errorf("FindSuccessfulBuild = (%q, %v), want (\"\", false)", got, found)
	}
}

// TestFindSuccessfulBuildDoesNotPaginate holds the work bounded. The server
// hands back a nextPageToken on every response, so a caller that followed it
// would loop forever; one page is the deliberate limit, since a commit whose
// build has fallen off it merely reads as "not built" and costs one rebuild.
func TestFindSuccessfulBuildDoesNotPaginate(t *testing.T) {
	f := &fakeCloudBuild{
		builds:        map[string][]*cloudbuild.Build{Global: {commitBuild("0000", "0000", "SUCCESS")}},
		nextPageToken: "there-is-always-more",
	}
	if _, _, err := f.client(t).FindSuccessfulBuild(context.Background(), globalTrigger, "nope"); err != nil {
		t.Fatalf("FindSuccessfulBuild: %v", err)
	}
	if n := len(f.recorded()); n != 1 {
		t.Errorf("builds.list called %d times, want exactly 1 — the lookup must not follow nextPageToken", n)
	}
}

// TestFindSuccessfulBuildSkipsTheCallWhenItCannotAnswer: with no trigger or no
// commit there is nothing to ask about, and the API call would be wasted.
func TestFindSuccessfulBuildSkipsTheCallWhenItCannotAnswer(t *testing.T) {
	for _, tc := range []struct {
		name    string
		trigger Trigger
		commit  string
	}{
		{"no trigger", Trigger{}, "c58881f6458cc5fd4ada8fd82bf1c8eaa8a7d9e2"},
		{"no trigger id in a region", Trigger{Location: "us-central1"}, "c58881f6458cc5fd4ada8fd82bf1c8eaa8a7d9e2"},
		{"no commit", globalTrigger, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeCloudBuild{}
			got, found, err := f.client(t).FindSuccessfulBuild(context.Background(), tc.trigger, tc.commit)
			if err != nil || found || got != "" {
				t.Errorf("FindSuccessfulBuild = (%q, %v, %v), want (\"\", false, nil)", got, found, err)
			}
			if n := len(f.recorded()); n != 0 {
				t.Errorf("builds.list called %d times, want 0", n)
			}
		})
	}
}

// ---- global only: exactly today's requests -------------------------------------

// todaysFleet is Cloud Build as the existing fleet has it: every trigger and
// build global, nothing anywhere else.
func todaysFleet() *fakeCloudBuild {
	return &fakeCloudBuild{
		builds: map[string][]*cloudbuild.Build{Global: {
			{Id: "b1", Status: "SUCCESS", Substitutions: map[string]string{"REPO_NAME": "bifrost", "SHORT_SHA": "abc1234", "TRIGGER_NAME": "bifrost-build"}},
		}},
		triggers: map[string][]*cloudbuild.BuildTrigger{Global: {
			{Id: "trig-bifrost", Name: "bifrost-build"},
		}},
		runBuildID: "b2",
	}
}

// makeEveryCall makes each call bifrost makes, once, for a global trigger:
// the fleet's latest builds, a lookup of an earlier build, a run, a poll of
// the build it started, and the start-up trigger list.
func makeEveryCall(t *testing.T, c *client) {
	t.Helper()
	ctx := context.Background()
	if _, err := c.LatestBuilds(ctx); err != nil {
		t.Fatalf("LatestBuilds: %v", err)
	}
	if _, _, err := c.FindSuccessfulBuild(ctx, Trigger{ID: "trig-api", Location: Global}, "c58881f6458cc5fd4ada8fd82bf1c8eaa8a7d9e2"); err != nil {
		t.Fatalf("FindSuccessfulBuild: %v", err)
	}
	ref, err := c.RunTrigger(ctx, Trigger{ID: "trig-api", Location: Global}, "my-branch")
	if err != nil {
		t.Fatalf("RunTrigger: %v", err)
	}
	if want := (BuildRef{ID: "b2", Location: Global}); ref != want {
		t.Errorf("RunTrigger = %+v, want %+v", ref, want)
	}
	if _, err := c.GetBuild(ctx, BuildRef{ID: "b1", Location: Global}); err != nil {
		t.Fatalf("GetBuild: %v", err)
	}
	if _, err := c.Triggers(ctx); err != nil {
		t.Fatalf("Triggers: %v", err)
	}
}

// originMainRequests is what origin/main's gcb (before locations) sent for
// makeEveryCall's calls, recorded by running that code against this fake. It
// is spelled out literally: a list derived from the new code would agree with
// whatever the new code did.
var originMainRequests = []string{
	"GET /v1/projects/ethans-services/builds?alt=json&pageSize=50&prettyPrint=false",
	"GET /v1/projects/ethans-services/builds?alt=json&filter=trigger_id%3D%22trig-api%22+AND+status%3D%22SUCCESS%22&pageSize=100&prettyPrint=false",
	`POST /v1/projects/ethans-services/triggers/trig-api:run?alt=json&prettyPrint=false {"branchName":"my-branch"}`,
	"GET /v1/projects/ethans-services/builds/b1?alt=json&prettyPrint=false",
	"GET /v1/projects/ethans-services/triggers?alt=json&prettyPrint=false",
}

// TestGlobalOnlyMakesTodaysRequests pins the promise to the existing fleet:
// configured with global alone, and with every trigger global, bifrost sends
// Cloud Build exactly the requests it sent before it knew about locations —
// the legacy paths, the same parameters, the same bodies, and nothing else.
func TestGlobalOnlyMakesTodaysRequests(t *testing.T) {
	f := todaysFleet()
	makeEveryCall(t, f.client(t, Global))

	var got []string
	for _, r := range f.recorded() {
		got = append(got, strings.TrimSpace(r.Method+" "+r.URI+" "+r.Body))
	}
	if !slices.Equal(got, originMainRequests) {
		t.Errorf("requests:\n got %q\nwant %q", got, originMainRequests)
	}
}

// TestDefaultLocationsAddOnlyTheRegionalLists: under the DEFAULT locations,
// today's all-global fleet gets exactly origin/main's requests plus the two
// documented regional reads — us-central1's latest builds and, at start-up,
// its triggers — which find nothing and change no answer. Everything that
// acts on a trigger or a build (run, poll, lookup) is untouched.
func TestDefaultLocationsAddOnlyTheRegionalLists(t *testing.T) {
	f := todaysFleet()
	makeEveryCall(t, f.client(t, DefaultLocations()...))

	want := append(slices.Clone(originMainRequests),
		"GET /v1/projects/ethans-services/locations/us-central1/builds?alt=json&pageSize=50&prettyPrint=false",
		"GET /v1/projects/ethans-services/locations/us-central1/triggers?alt=json&prettyPrint=false",
	)
	slices.Sort(want)
	if got := requestLines(f.recorded()); !slices.Equal(got, want) {
		t.Errorf("requests:\n got %q\nwant %q", got, want)
	}
}

// A trigger or build with no location is global: the zero value must keep
// working, and keep using the legacy paths.
func TestEmptyLocationIsGlobal(t *testing.T) {
	f := &fakeCloudBuild{runBuildID: "b9", builds: map[string][]*cloudbuild.Build{Global: {{Id: "b9", Status: "WORKING"}}}}
	c := f.client(t)
	ref, err := c.RunTrigger(context.Background(), Trigger{ID: "trig-api"}, "main")
	if err != nil {
		t.Fatalf("RunTrigger: %v", err)
	}
	if _, err := c.GetBuild(context.Background(), ref); err != nil {
		t.Fatalf("GetBuild: %v", err)
	}
	for _, r := range f.recorded() {
		if strings.Contains(r.URI, "/locations/") {
			t.Errorf("request %s %s uses a locations path; an empty location is global", r.Method, r.URI)
		}
	}
}

// ---- a regional trigger -----------------------------------------------------------

// TestRegionalTriggerUsesTheLocationsPathsOnly: a 2nd-gen trigger in
// us-central1 is run, and its build found and followed, entirely through
// projects/P/locations/us-central1/... — the legacy paths cannot reach it. The
// run carries the branch in a RunBuildTriggerRequest's Source, which is the
// regional call's body, and the build it returns is in the same location.
func TestRegionalTriggerUsesTheLocationsPathsOnly(t *testing.T) {
	const commit = "c58881f6458cc5fd4ada8fd82bf1c8eaa8a7d9e2"
	gray := Trigger{ID: "trig-gray", Location: "us-central1"}
	f := &fakeCloudBuild{
		builds: map[string][]*cloudbuild.Build{"us-central1": {
			{Id: "build-1", Status: "WORKING", LogUrl: "https://console.cloud.google.com/cloud-build/builds;region=us-central1/build-1?project=754418346661"},
			commitBuild(commit, "c58881f", "SUCCESS"),
		}},
		runBuildID: "build-1",
	}
	c := f.client(t, Global, "us-central1")
	ctx := context.Background()

	ref, err := c.RunTrigger(ctx, gray, "feat/regional")
	if err != nil {
		t.Fatalf("RunTrigger: %v", err)
	}
	if want := (BuildRef{ID: "build-1", Location: "us-central1"}); ref != want {
		t.Errorf("RunTrigger = %+v, want %+v: the build runs where its trigger does", ref, want)
	}
	status, err := c.GetBuild(ctx, ref)
	if err != nil {
		t.Fatalf("GetBuild: %v", err)
	}
	if status.Status != "WORKING" || !strings.Contains(status.LogURL, "region=us-central1") {
		t.Errorf("GetBuild = %+v, want the regional build as the API returned it", status)
	}
	shortSHA, found, err := c.FindSuccessfulBuild(ctx, gray, commit)
	if err != nil || !found || shortSHA != "c58881f" {
		t.Errorf("FindSuccessfulBuild = (%q, %v, %v), want (c58881f, true, nil)", shortSHA, found, err)
	}

	reqs := f.recorded()
	if len(reqs) != 3 {
		t.Fatalf("got %d requests, want 3 (run, get, list): %q", len(reqs), reqs)
	}
	if want := "/v1/projects/ethans-services/locations/us-central1/triggers/trig-gray:run?alt=json&prettyPrint=false"; reqs[0].Method != "POST" || reqs[0].URI != want {
		t.Errorf("run = %s %s, want POST %s", reqs[0].Method, reqs[0].URI, want)
	}
	var body cloudbuild.RunBuildTriggerRequest
	if err := json.Unmarshal([]byte(reqs[0].Body), &body); err != nil {
		t.Fatalf("run body %q: %v", reqs[0].Body, err)
	}
	if body.Source == nil || body.Source.BranchName != "feat/regional" || body.ProjectId != testProject || body.TriggerId != "trig-gray" {
		t.Errorf("run body = %s, want projectId, triggerId and source.branchName", reqs[0].Body)
	}
	if want := "/v1/projects/ethans-services/locations/us-central1/builds/build-1?alt=json&prettyPrint=false"; reqs[1].URI != want {
		t.Errorf("get = %s, want %s", reqs[1].URI, want)
	}
	if want := "/v1/projects/ethans-services/locations/us-central1/builds?alt=json&filter=trigger_id%3D%22trig-gray%22+AND+status%3D%22SUCCESS%22&pageSize=100&prettyPrint=false"; reqs[2].URI != want {
		t.Errorf("list = %s, want %s", reqs[2].URI, want)
	}
	for _, r := range reqs {
		if !strings.HasPrefix(r.URI, "/v1/projects/ethans-services/locations/us-central1/") {
			t.Errorf("%s %s does not go through the trigger's location", r.Method, r.URI)
		}
	}
}

// ---- LatestBuilds across locations ------------------------------------------------

// TestLatestBuildsMergesLocations: a mixed fleet, as it will be while services
// move one at a time. Each location is listed once — global through the legacy
// path, us-central1 through the locations path — and the merge is newest first
// across both, so a repo's newest build wins wherever it ran: gray's only
// builds are regional, bifrost's only global, and haruspex, mid-move, has an
// older global build and a newer regional one. Preview builds are still
// excluded after the merge.
func TestLatestBuildsMergesLocations(t *testing.T) {
	f := &fakeCloudBuild{builds: map[string][]*cloudbuild.Build{
		Global: {
			at(build("haruspex", "old0001", "FAILURE"), "2026-12-01T10:00:00Z"),
			at(build("bifrost", "bif0001", "SUCCESS"), "2026-12-01T09:00:00Z"),
		},
		"us-central1": {
			at(previewBuild("gray", "prev001", "FAILURE"), "2026-12-01T12:00:00Z"),
			at(build("haruspex", "new0001", "SUCCESS"), "2026-12-01T11:00:00Z"),
			at(build("gray", "gray001", "WORKING"), "2026-12-01T08:00:00Z"),
		},
	}}
	got, err := f.client(t, Global, "us-central1").LatestBuilds(context.Background())
	if err != nil {
		t.Fatalf("LatestBuilds: %v", err)
	}
	for repo, sha := range map[string]string{"bifrost": "bif0001", "gray": "gray001", "haruspex": "new0001"} {
		if got[repo].SHA != sha {
			t.Errorf("%s = %+v, want its newest mainline build %s", repo, got[repo], sha)
		}
	}
	if len(got) != 3 {
		t.Errorf("got %d repos, want 3: %v", len(got), got)
	}

	var uris []string
	for _, r := range f.recorded() {
		uris = append(uris, r.URI)
	}
	slices.Sort(uris) // the two lists run concurrently
	want := []string{
		"/v1/projects/ethans-services/builds?alt=json&pageSize=50&prettyPrint=false",
		"/v1/projects/ethans-services/locations/us-central1/builds?alt=json&pageSize=50&prettyPrint=false",
	}
	if !slices.Equal(uris, want) {
		t.Errorf("requests = %q, want one list per location: %q", uris, want)
	}
}

// TestNewestFirstKeepsOneLocationsOrder: with one location there is nothing
// to merge, and the API's own ordering is kept as it came — the same list
// latestByRepo always saw.
func TestNewestFirstKeepsOneLocationsOrder(t *testing.T) {
	a := at(build("x", "a", "SUCCESS"), "2026-12-01T08:00:00Z")
	b := at(build("x", "b", "SUCCESS"), "2026-12-01T09:00:00Z")
	if got := newestFirst([][]*cloudbuild.Build{{a, b}}); !slices.Equal(got, []*cloudbuild.Build{a, b}) {
		t.Errorf("newestFirst reordered a single location's list")
	}
}

// TestLatestBuildsOneLocationFailing: one location answering with an error
// does not take the other's answer with it. LatestBuilds returns what global
// said, and an error that names us-central1 — and only us-central1 — so a
// caller can tell which services' builds are unknown.
func TestLatestBuildsOneLocationFailing(t *testing.T) {
	f := &fakeCloudBuild{
		builds: map[string][]*cloudbuild.Build{
			Global:        {build("bifrost", "bif0001", "SUCCESS")},
			"us-central1": {build("gray", "gray001", "SUCCESS")},
		},
		failing: map[string]bool{"us-central1": true},
	}
	got, err := f.client(t, Global, "us-central1").LatestBuilds(context.Background())
	if err == nil {
		t.Fatal("err = nil, want an error naming the location that failed")
	}
	if !strings.Contains(err.Error(), "us-central1") {
		t.Errorf("err = %q, want it to name us-central1", err)
	}
	if !LocationFailed(err, "us-central1") || LocationFailed(err, Global) {
		t.Errorf("LocationFailed(us-central1, global) = (%v, %v), want (true, false)",
			LocationFailed(err, "us-central1"), LocationFailed(err, Global))
	}
	if got["bifrost"].SHA != "bif0001" {
		t.Errorf("bifrost = %+v, want global's answer kept", got["bifrost"])
	}
	if _, ok := got["gray"]; ok {
		t.Errorf("gray = %+v, want nothing: its location did not answer", got["gray"])
	}
}

func TestLatestBuildsEveryLocationFailing(t *testing.T) {
	f := &fakeCloudBuild{failing: map[string]bool{Global: true, "us-central1": true}}
	got, err := f.client(t, Global, "us-central1").LatestBuilds(context.Background())
	if !LocationFailed(err, Global) || !LocationFailed(err, "us-central1") {
		t.Errorf("err = %v, want both locations named", err)
	}
	if len(got) != 0 {
		t.Errorf("got %v, want no builds", got)
	}
}

func TestLocationFailed(t *testing.T) {
	regional := LocationErrors{{Location: "us-central1", Err: errors.New("boom")}}
	globalErr := LocationErrors{{Location: Global, Err: errors.New("boom")}}
	cases := []struct {
		name     string
		err      error
		location string
		want     bool
	}{
		{"no error", nil, Global, false},
		{"the location failed", regional, "us-central1", true},
		{"another location failed", regional, Global, false},
		{"wrapped", fmt.Errorf("listing: %w", regional), "us-central1", true},
		{"an empty location is global", globalErr, "", true},
		// An error that names no location could have hidden any of them.
		{"an error that names no location", errors.New("no credentials"), Global, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := LocationFailed(tc.err, tc.location); got != tc.want {
				t.Errorf("LocationFailed(%v, %q) = %v, want %v", tc.err, tc.location, got, tc.want)
			}
		})
	}
}

// ---- triggers ---------------------------------------------------------------------

// TestListTriggersAcrossLocations: every location is listed — global through
// the legacy path, us-central1 through the locations path — and each trigger
// carries the location it was found in.
func TestListTriggersAcrossLocations(t *testing.T) {
	f := &fakeCloudBuild{triggers: map[string][]*cloudbuild.BuildTrigger{
		Global: {
			{Id: "g-bifrost", Name: "bifrost-build"},
			{Id: "g-haruspex", Name: "haruspex-build"},
			{Id: "g-haruspex-preview", Name: "haruspex-preview-build"},
			{Name: "nameless-id"}, // no id: skipped, as before
		},
		"us-central1": {
			{Id: "r-gray", Name: "gray-build"},
			{Id: "r-gray-preview", Name: "gray-preview-build"},
			{Id: "r-haruspex", Name: "haruspex-build"},
		},
	}}
	got, err := f.client(t, Global, "us-central1").Triggers(context.Background())
	if err != nil {
		t.Fatalf("Triggers: %v", err)
	}
	want := Triggers{
		"bifrost-build":          {{ID: "g-bifrost", Location: Global}},
		"haruspex-build":         {{ID: "g-haruspex", Location: Global}, {ID: "r-haruspex", Location: "us-central1"}},
		"haruspex-preview-build": {{ID: "g-haruspex-preview", Location: Global}},
		"gray-build":             {{ID: "r-gray", Location: "us-central1"}},
		"gray-preview-build":     {{ID: "r-gray-preview", Location: "us-central1"}},
	}
	if len(got) != len(want) {
		t.Errorf("got %d names, want %d: %v", len(got), len(want), got)
	}
	for name, w := range want {
		if !slices.Equal(got[name], w) {
			t.Errorf("%s = %v, want %v", name, got[name], w)
		}
	}
	if want := []string{
		"GET /v1/projects/ethans-services/locations/us-central1/triggers?alt=json&prettyPrint=false",
		"GET /v1/projects/ethans-services/triggers?alt=json&prettyPrint=false",
	}; !slices.Equal(requestLines(f.recorded()), want) {
		t.Errorf("requests = %q, want %q", requestLines(f.recorded()), want)
	}
}

// TestTriggersPagesThrough: a location with more triggers than one page holds
// is read to the end, in every location. The first page's request is exactly
// the one bifrost always sent; only the later pages carry a pageToken.
func TestTriggersPagesThrough(t *testing.T) {
	f := &fakeCloudBuild{
		triggerPageSize: 2,
		triggers: map[string][]*cloudbuild.BuildTrigger{
			Global: {
				{Id: "g1", Name: "a-build"}, {Id: "g2", Name: "b-build"}, {Id: "g3", Name: "c-build"},
				{Id: "g4", Name: "d-build"}, {Id: "g5", Name: "e-build"},
			},
			"us-central1": {{Id: "r1", Name: "f-build"}, {Id: "r2", Name: "g-build"}, {Id: "r3", Name: "h-build"}},
		},
	}
	got, err := f.client(t, Global, "us-central1").Triggers(context.Background())
	if err != nil {
		t.Fatalf("Triggers: %v", err)
	}
	if len(got) != 8 {
		t.Errorf("found %d trigger names, want all 8 across every page: %v", len(got), got)
	}
	if !slices.Equal(got["e-build"], []Trigger{{ID: "g5", Location: Global}}) || !slices.Equal(got["h-build"], []Trigger{{ID: "r3", Location: "us-central1"}}) {
		t.Errorf("the last page's triggers are missing or misplaced: %v", got)
	}
	want := []string{
		"GET /v1/projects/ethans-services/locations/us-central1/triggers?alt=json&pageToken=from-2&prettyPrint=false",
		"GET /v1/projects/ethans-services/locations/us-central1/triggers?alt=json&prettyPrint=false",
		"GET /v1/projects/ethans-services/triggers?alt=json&pageToken=from-2&prettyPrint=false",
		"GET /v1/projects/ethans-services/triggers?alt=json&pageToken=from-4&prettyPrint=false",
		"GET /v1/projects/ethans-services/triggers?alt=json&prettyPrint=false",
	}
	if got := requestLines(f.recorded()); !slices.Equal(got, want) {
		t.Errorf("requests:\n got %q\nwant %q", got, want)
	}
}

// ---- a location that never answers ---------------------------------------------

// TestLatestBuildsHungLocationTimesOut: a location that never answers costs
// its own answer and LocationTimeout, and nothing else. Without a bound of its
// own, one hung region would hold every page built from the fleet view until
// the request itself gave up.
func TestLatestBuildsHungLocationTimesOut(t *testing.T) {
	f := &fakeCloudBuild{
		builds:  map[string][]*cloudbuild.Build{Global: {build("bifrost", "bif0001", "SUCCESS")}},
		hanging: map[string]bool{"us-central1": true},
	}
	c := f.client(t, Global, "us-central1")
	c.timeout = 50 * time.Millisecond

	start := time.Now()
	got, err := c.LatestBuilds(context.Background())
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("LatestBuilds took %s with a hung location, want about its timeout", took)
	}
	if !LocationFailed(err, "us-central1") || LocationFailed(err, Global) {
		t.Errorf("err = %v, want a LocationErrors naming us-central1 alone", err)
	}
	if got["bifrost"].SHA != "bif0001" {
		t.Errorf("bifrost = %+v, want global's answer kept", got["bifrost"])
	}
}

func TestTriggersHungLocationTimesOut(t *testing.T) {
	f := &fakeCloudBuild{
		triggers: map[string][]*cloudbuild.BuildTrigger{Global: {{Id: "g-bifrost", Name: "bifrost-build"}}},
		hanging:  map[string]bool{"us-central1": true},
	}
	c := f.client(t, Global, "us-central1")
	c.timeout = 50 * time.Millisecond

	start := time.Now()
	got, err := c.Triggers(context.Background())
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("Triggers took %s with a hung location, want about its timeout", took)
	}
	if !LocationFailed(err, "us-central1") || LocationFailed(err, Global) {
		t.Errorf("err = %v, want a LocationErrors naming us-central1 alone", err)
	}
	if _, ok := got["bifrost-build"]; !ok {
		t.Errorf("bifrost-build missing from %v: global answered", got)
	}
}

// New bounds each location by LocationTimeout, five seconds.
func TestNewBoundsEachLocation(t *testing.T) {
	if LocationTimeout != 5*time.Second {
		t.Errorf("LocationTimeout = %s, want 5s", LocationTimeout)
	}
	c, err := New(context.Background(), testProject, nil, option.WithEndpoint("http://127.0.0.1:0"), option.WithoutAuthentication())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if got := c.(*client).timeout; got != LocationTimeout {
		t.Errorf("client timeout = %s, want LocationTimeout", got)
	}
	if got := c.(*client).locations; !slices.Equal(got, DefaultLocations()) {
		t.Errorf("client locations = %q, want the default", got)
	}
}

// TestListTriggersOneLocationFailing: a location that cannot be listed costs
// only its own triggers. The rest are returned, with an error naming it.
func TestListTriggersOneLocationFailing(t *testing.T) {
	f := &fakeCloudBuild{
		triggers: map[string][]*cloudbuild.BuildTrigger{
			Global:        {{Id: "g-bifrost", Name: "bifrost-build"}},
			"us-central1": {{Id: "r-gray", Name: "gray-build"}},
		},
		failing: map[string]bool{"us-central1": true},
	}
	got, err := f.client(t, Global, "us-central1").Triggers(context.Background())
	if !LocationFailed(err, "us-central1") || LocationFailed(err, Global) {
		t.Errorf("err = %v, want one naming us-central1 alone", err)
	}
	if _, ok := got["bifrost-build"]; !ok {
		t.Errorf("bifrost-build missing from %v: global answered", got)
	}
	if _, ok := got["gray-build"]; ok {
		t.Errorf("gray-build = %v, want absent: its location did not answer", got["gray-build"])
	}
}

// TestPickMixedFleet resolves a fleet as it will be mid-transition: bifrost
// global only, gray regional only, haruspex in both (its regional trigger
// made, its global one not yet deleted), and a service with no trigger
// anywhere. The regional trigger wins, and the one line logged names both
// locations and which one is used. A name in one location logs nothing.
func TestPickMixedFleet(t *testing.T) {
	found := Triggers{
		"bifrost-build":  {{ID: "g-bifrost", Location: Global}},
		"gray-build":     {{ID: "r-gray", Location: "us-central1"}},
		"haruspex-build": {{ID: "g-haruspex", Location: Global}, {ID: "r-haruspex", Location: "us-central1"}},
	}
	var warnings []string
	got := found.Pick([]string{"bifrost-build", "gray-build", "haruspex-build", "comms-build"}, func(s string) { warnings = append(warnings, s) })

	want := map[string]Trigger{
		"bifrost-build":  {ID: "g-bifrost", Location: Global},
		"gray-build":     {ID: "r-gray", Location: "us-central1"},
		"haruspex-build": {ID: "r-haruspex", Location: "us-central1"},
	}
	if len(got) != len(want) {
		t.Errorf("Pick = %v, want %v (a trigger that exists nowhere is absent)", got, want)
	}
	for name, w := range want {
		if got[name] != w {
			t.Errorf("%s = %+v, want %+v", name, got[name], w)
		}
	}
	if len(warnings) != 1 {
		t.Fatalf("warnings = %q, want exactly one, for haruspex-build", warnings)
	}
	for _, part := range []string{"haruspex-build", "global (id g-haruspex)", "us-central1 (id r-haruspex)", "using the one in us-central1"} {
		if !strings.Contains(warnings[0], part) {
			t.Errorf("warning %q does not say %q", warnings[0], part)
		}
	}
}

// TestPickRegionalWinsWhateverTheOrder: the rule is regional over global, not
// first listed — CLOUD_BUILD_LOCATIONS may name the region first. Between two
// regions, the first listed wins.
func TestPickRegionalWinsWhateverTheOrder(t *testing.T) {
	found := Triggers{
		"a-build": {{ID: "r", Location: "us-central1"}, {ID: "g", Location: Global}},
		"b-build": {{ID: "g", Location: Global}, {ID: "east", Location: "us-east1"}, {ID: "central", Location: "us-central1"}},
	}
	got := found.Pick([]string{"a-build", "b-build"}, nil)
	if got["a-build"].ID != "r" {
		t.Errorf("a-build = %+v, want the regional trigger", got["a-build"])
	}
	if got["b-build"].ID != "east" {
		t.Errorf("b-build = %+v, want the first region listed", got["b-build"])
	}
}

// ---- configuration ------------------------------------------------------------------

func TestParseLocations(t *testing.T) {
	cases := []struct {
		in      string
		want    []string
		wantErr bool
	}{
		{in: "", want: []string{"global", "us-central1"}},
		{in: "   ", want: []string{"global", "us-central1"}},
		{in: "global", want: []string{"global"}},
		{in: "us-central1", want: []string{"us-central1"}},
		{in: " global , us-central1 ,global,", want: []string{"global", "us-central1"}},
		{in: "us-central1,global,europe-west2", want: []string{"us-central1", "global", "europe-west2"}},
		{in: "US-CENTRAL1", wantErr: true},
		{in: "us central1", wantErr: true},
		{in: "global;us-central1", wantErr: true},
		{in: "projects/p/locations/us-central1", wantErr: true},
		{in: ",", wantErr: true},
		{in: "northamerica-northeast1,asia-southeast2", want: []string{"northamerica-northeast1", "asia-southeast2"}},
		// Typos that would otherwise pass for a location: a misspelt global,
		// and region names missing their number or their dash.
		{in: "globl", wantErr: true},
		{in: "Global", wantErr: true},
		{in: "global,us-central", wantErr: true},
		{in: "us-centrall", wantErr: true},
		{in: "uscentral1", wantErr: true},
		{in: "us-central-1", wantErr: true},
		{in: "-us-central1", wantErr: true},
	}
	for _, tc := range cases {
		got, err := ParseLocations(tc.in)
		if (err != nil) != tc.wantErr {
			t.Errorf("ParseLocations(%q) err = %v, wantErr %v", tc.in, err, tc.wantErr)
			continue
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("ParseLocations(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// Leaving global out is allowed — the day the whole fleet has moved — but
// never silent: every 1st-gen trigger and its builds would vanish from view.
func TestNoGlobalWarning(t *testing.T) {
	if w := NoGlobalWarning([]string{"global", "us-central1"}); w != "" {
		t.Errorf("NoGlobalWarning(with global) = %q, want none", w)
	}
	w := NoGlobalWarning([]string{"us-central1"})
	for _, part := range []string{"CLOUD_BUILD_LOCATIONS", "us-central1", "global", "1st-gen"} {
		if !strings.Contains(w, part) {
			t.Errorf("NoGlobalWarning = %q, want it to mention %q", w, part)
		}
	}
}

// The default is handed out by copy: one caller appending to it must not
// change it for the next.
func TestDefaultLocationsIsACopy(t *testing.T) {
	a := DefaultLocations()
	a[0] = "mutated"
	if b := DefaultLocations(); b[0] != Global {
		t.Errorf("DefaultLocations()[0] = %q after a caller changed its copy", b[0])
	}
}

func TestBuildIDFromOperation(t *testing.T) {
	cases := []struct {
		name    string
		meta    string
		want    string
		wantErr bool
	}{
		{"normal", `{"build":{"id":"abc-123"}}`, "abc-123", false},
		{"missing build", `{}`, "", true},
		{"empty id", `{"build":{"id":""}}`, "", true},
		{"malformed", `not-json`, "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := buildIDFromOperation([]byte(tc.meta))
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Errorf("id = %q, want %q", got, tc.want)
			}
		})
	}
}
