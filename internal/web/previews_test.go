package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/eswan18/bifrost/internal/auth"
	"github.com/eswan18/bifrost/internal/kube"
	"github.com/eswan18/bifrost/internal/preview"
	"github.com/eswan18/bifrost/internal/previewapi"
)

func nsInfo(name, branch, apps, phase string) kube.NamespaceInfo {
	ann := map[string]string{}
	if branch != "" {
		ann["bifrost/branch"] = branch
	}
	if apps != "" {
		ann["bifrost/apps"] = apps
	}
	if phase != "" {
		ann["bifrost/phase"] = phase
	}
	return kube.NamespaceInfo{
		Name: name, Labels: map[string]string{"bifrost/preview": "true"},
		Annotations: ann, CreatedAt: time.Date(2026, 7, 27, 12, 0, 0, 0, time.UTC), Phase: "Active",
	}
}

func TestRecordFromNamespace(t *testing.T) {
	r := recordFromNamespace(nsInfo("preview-hae-cadence", "hae-cadence", "footstrike-api,footstrike-dashboard", "ready"))
	if r.Tag != "hae-cadence" || r.Branch != "hae-cadence" || r.Phase != "ready" {
		t.Errorf("record = %+v", r)
	}
	if len(r.Apps) != 2 || r.Apps[0] != "footstrike-api" {
		t.Errorf("apps = %v", r.Apps)
	}
	if r.URLs["footstrike-api"] != "https://footstrike-api-hae-cadence.preview.footstrike.run" {
		t.Errorf("urls = %v", r.URLs)
	}
}

func TestRecordFromNamespaceTrailingComma(t *testing.T) {
	r := recordFromNamespace(nsInfo("preview-x", "x", "footstrike-api,", "ready"))
	if len(r.Apps) != 1 || r.Apps[0] != "footstrike-api" {
		t.Fatalf("trailing comma must not produce a phantom app, got apps=%v", r.Apps)
	}
	if len(r.URLs) != 1 || r.URLs["footstrike-api"] != "https://footstrike-api-x.preview.footstrike.run" {
		t.Errorf("trailing comma must not produce a bogus URL, got urls=%v", r.URLs)
	}
}

func TestRecordFromNamespaceDefaults(t *testing.T) {
	r := recordFromNamespace(nsInfo("preview-x", "", "", ""))
	if r.Phase != "unknown" {
		t.Errorf("absent phase must read unknown, got %q", r.Phase)
	}
	if len(r.Apps) != 0 {
		t.Errorf("absent apps must be empty, got %v", r.Apps)
	}
}

func TestRecordFromNamespaceTerminating(t *testing.T) {
	ns := nsInfo("preview-x", "x", "", "ready")
	ns.Phase = "Terminating"
	if r := recordFromNamespace(ns); r.Phase != "terminating" {
		t.Errorf("terminating namespace must override phase, got %q", r.Phase)
	}
}

// TestRecordFromNamespaceTerminatingSuppressesStepAndError covers tearing
// down a FAILED preview — the common case, since a failed preview is usually
// the next thing an operator runs `bif preview down` on. Its annotations still
// carry the retained last step and error (deliberately, for as long as it
// exists), but once the namespace is Terminating that run is over: rendering
// them would read as "terminating · building footstrike-api (1/1) — build
// ended with status FAILURE", i.e. as though a build were still in flight.
func TestRecordFromNamespaceTerminatingSuppressesStepAndError(t *testing.T) {
	ns := nsInfo("preview-x", "x", "footstrike-api", "failed")
	ns.Annotations["bifrost/step"] = "building footstrike-api (1/1)"
	ns.Annotations["bifrost/step-since"] = "2026-07-27T12:34:56Z"
	ns.Annotations["bifrost/error"] = "build ended with status FAILURE"
	ns.Phase = "Terminating"

	r := recordFromNamespace(ns)
	if r.Phase != "terminating" {
		t.Fatalf("Phase = %q, want terminating", r.Phase)
	}
	if r.Step != "" {
		t.Errorf("Step = %q, want suppressed while terminating", r.Step)
	}
	if !r.StepSince.IsZero() {
		t.Errorf("StepSince = %v, want zero while terminating", r.StepSince)
	}
	if r.Error != "" {
		t.Errorf("Error = %q, want suppressed while terminating", r.Error)
	}
}

// TestRecordFromNamespaceStep pins the step-reporting contract added for
// preview progress: bifrost/step, bifrost/step-since, and bifrost/error all
// surface onto previewapi.Record verbatim (the timestamp parsed, not just
// copied).
func TestRecordFromNamespaceStep(t *testing.T) {
	ns := nsInfo("preview-hae-cadence", "hae-cadence", "footstrike-api", "creating")
	ns.Annotations["bifrost/step"] = "building footstrike-api (1/2)"
	ns.Annotations["bifrost/step-since"] = "2026-07-27T12:34:56Z"

	r := recordFromNamespace(ns)
	if r.Step != "building footstrike-api (1/2)" {
		t.Errorf("Step = %q", r.Step)
	}
	wantSince := time.Date(2026, 7, 27, 12, 34, 56, 0, time.UTC)
	if !r.StepSince.Equal(wantSince) {
		t.Errorf("StepSince = %v, want %v", r.StepSince, wantSince)
	}
}

// TestRecordFromNamespaceReadyReportsEmptyStep asserts the "ready clears
// step" half of the contract: a ready preview (no bifrost/step annotation,
// since Up wipes it on success) must not display a stale step.
func TestRecordFromNamespaceReadyReportsEmptyStep(t *testing.T) {
	ns := nsInfo("preview-x", "x", "footstrike-api", "ready")
	r := recordFromNamespace(ns)
	if r.Step != "" {
		t.Errorf("Step = %q, want empty for a ready preview", r.Step)
	}
	if !r.StepSince.IsZero() {
		t.Errorf("StepSince = %v, want zero for a ready preview", r.StepSince)
	}
}

// TestRecordFromNamespaceFailedRetainsStepAndError asserts the "failed
// preview keeps its last step" diagnostic contract, plus that bifrost/error
// surfaces onto the record.
func TestRecordFromNamespaceFailedRetainsStepAndError(t *testing.T) {
	ns := nsInfo("preview-x", "x", "footstrike-api", "failed")
	ns.Annotations["bifrost/step"] = "building footstrike-api (1/2)"
	ns.Annotations["bifrost/step-since"] = "2026-07-27T12:34:56Z"
	ns.Annotations["bifrost/error"] = "build ended with status FAILURE"

	r := recordFromNamespace(ns)
	if r.Step != "building footstrike-api (1/2)" {
		t.Errorf("Step = %q, want the retained last step", r.Step)
	}
	if r.Error != "build ended with status FAILURE" {
		t.Errorf("Error = %q", r.Error)
	}
}

// TestRecordFromNamespaceInvalidStepSinceIgnored guards against a malformed
// (or absent) bifrost/step-since annotation crashing or poisoning the
// record: it should just leave StepSince zero rather than propagating a
// parse error anywhere visible.
func TestRecordFromNamespaceInvalidStepSinceIgnored(t *testing.T) {
	ns := nsInfo("preview-x", "x", "footstrike-api", "creating")
	ns.Annotations["bifrost/step"] = "branching databases"
	ns.Annotations["bifrost/step-since"] = "not-a-timestamp"

	r := recordFromNamespace(ns)
	if !r.StepSince.IsZero() {
		t.Errorf("StepSince = %v, want zero for an unparseable annotation", r.StepSince)
	}
}

// TestRecordFromNamespaceExpiresAt pins the whole bifrost/expires-at read
// contract, which is bifrost/step-since's contract exactly: the timestamp is
// parsed (not just copied), and absent/empty/malformed all degrade to the
// zero time rather than failing the read.
//
// The three degrading cases are deliberately table rows alongside the "set"
// row rather than tests of their own: on their own they would pass even with
// the parse in recordFromNamespace deleted (an unset field is zero either
// way), so they only discriminate as guards against a *future* change — a
// default TTL, or treating an unreadable expiry as "expired" — with the set
// row as the control that fails the moment the parse itself regresses.
func TestRecordFromNamespaceExpiresAt(t *testing.T) {
	cases := []struct {
		name       string
		annotation string
		setAnn     bool
		want       time.Time
	}{
		{"set", "2026-07-27T20:34:56Z", true, time.Date(2026, 7, 27, 20, 34, 56, 0, time.UTC)},
		{"absent", "", false, time.Time{}},
		{"cleared by a no-TTL re-run", "", true, time.Time{}},
		{"unparseable", "not-a-timestamp", true, time.Time{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ns := nsInfo("preview-hae-cadence", "hae-cadence", "footstrike-api", "ready")
			if tc.setAnn {
				ns.Annotations["bifrost/expires-at"] = tc.annotation
			}
			if got := recordFromNamespace(ns).ExpiresAt; !got.Equal(tc.want) {
				t.Errorf("ExpiresAt = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestRecordFromNamespaceAutoUpdate pins the bifrost/auto-update read: only
// the literal "true" turns it on, and every other reading of the annotation —
// absent, "" (what an Up that didn't ask for it writes, since that write
// merges), and any other value — is off. The negative rows discriminate here
// in a way the expires-at table's do not: a `!= ""` or `strconv.ParseBool`
// reading of this annotation would pass the "true" row and fail these.
func TestRecordFromNamespaceAutoUpdate(t *testing.T) {
	cases := []struct {
		name       string
		annotation string
		setAnn     bool
		want       bool
	}{
		{"opted in", "true", true, true},
		{"absent", "", false, false},
		{"cleared by a re-run that didn't ask for it", "", true, false},
		{"false", "false", true, false},
		{"garbage", "yes", true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ns := nsInfo("preview-hae-cadence", "hae-cadence", "footstrike-api", "ready")
			if tc.setAnn {
				ns.Annotations["bifrost/auto-update"] = tc.annotation
			}
			if got := recordFromNamespace(ns).AutoUpdate; got != tc.want {
				t.Errorf("AutoUpdate = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestRecordFromNamespaceBuiltImages pins the bifrost/built-images read: a
// well-formed annotation surfaces per-member commit/shortSha pairs, an absent
// annotation degrades to the field's clean zero value (nil map, matching an
// older preview that predates this annotation entirely) rather than an
// error, and a malformed one drops only the entries it can't parse — same
// fail-safe shape as internal/preview's parseBuiltImages, pinned directly by
// TestBuiltImagesAnnotationRoundTrips in that package.
func TestRecordFromNamespaceBuiltImages(t *testing.T) {
	t.Run("populated", func(t *testing.T) {
		ns := nsInfo("preview-hae-cadence", "hae-cadence", "footstrike-api,footstrike-dashboard", "ready")
		ns.Annotations["bifrost/built-images"] = "footstrike-api=deadbeef0123456789:deadbee,footstrike-dashboard=c0ffee1122334455:c0ffee1"

		got := recordFromNamespace(ns).BuiltImages
		want := map[string]previewapi.BuiltImage{
			"footstrike-api":       {Commit: "deadbeef0123456789", ShortSHA: "deadbee"},
			"footstrike-dashboard": {Commit: "c0ffee1122334455", ShortSHA: "c0ffee1"},
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("BuiltImages = %+v, want %+v", got, want)
		}
	})

	t.Run("absent annotation yields a clean zero value", func(t *testing.T) {
		ns := nsInfo("preview-x", "x", "footstrike-api", "ready")
		if got := recordFromNamespace(ns).BuiltImages; got != nil {
			t.Errorf("BuiltImages = %+v, want nil for an absent annotation", got)
		}
	})

	t.Run("malformed entries are dropped, not errored", func(t *testing.T) {
		ns := nsInfo("preview-x", "x", "footstrike-api,footstrike-dashboard", "ready")
		// footstrike-api's entry is well-formed; footstrike-dashboard's is
		// missing its short SHA and must not appear at all.
		ns.Annotations["bifrost/built-images"] = "footstrike-api=deadbeef0123456789:deadbee,footstrike-dashboard=c0ffee1122334455:"

		got := recordFromNamespace(ns).BuiltImages
		want := map[string]previewapi.BuiltImage{"footstrike-api": {Commit: "deadbeef0123456789", ShortSHA: "deadbee"}}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("BuiltImages = %+v, want %+v", got, want)
		}
	})

	t.Run("wholly unparseable annotation yields the same zero value as absent", func(t *testing.T) {
		ns := nsInfo("preview-x", "x", "footstrike-api", "ready")
		ns.Annotations["bifrost/built-images"] = "garbage"
		if got := recordFromNamespace(ns).BuiltImages; got != nil {
			t.Errorf("BuiltImages = %+v, want nil for an unparseable annotation", got)
		}
	})
}

// TestPreviewJSONOmitsBuiltImagesWhenAbsent pins the wire shape: an absent
// annotation must not render as `"builtImages":{}` or `"builtImages":null` —
// omitempty must drop the key entirely, same contract as autoUpdate/busy
// above, so an old preview's JSON is byte-for-byte what it always was.
func TestPreviewJSONOmitsBuiltImagesWhenAbsent(t *testing.T) {
	h := &Handlers{Kube: &fakeKube{namespaces: []kube.NamespaceInfo{
		nsInfo("preview-x", "x", "footstrike-api", "ready"),
	}}}
	rec := httptest.NewRecorder()
	h.PreviewsListJSON(rec, httptest.NewRequest("GET", "/api/previews", nil))
	if body := rec.Body.String(); strings.Contains(body, "builtImages") {
		t.Errorf("body = %q, want builtImages omitted for a preview with no such annotation", body)
	}
}

// TestPreviewJSONOmitsAutoUpdateWhenOff pins the wire shape both directions:
// present as `"autoUpdate":true` for an opted-in preview, and omitted
// entirely (omitempty) for every other one, so no existing consumer sees a
// new key on a preview that behaves exactly as it always did.
func TestPreviewJSONOmitsAutoUpdateWhenOff(t *testing.T) {
	on := nsInfo("preview-on", "on", "footstrike-api", "ready")
	on.Annotations["bifrost/auto-update"] = "true"
	off := nsInfo("preview-off", "off", "footstrike-api", "ready")

	for _, tc := range []struct {
		name string
		ns   kube.NamespaceInfo
		want bool
	}{{"on", on, true}, {"off", off, false}} {
		t.Run(tc.name, func(t *testing.T) {
			h := &Handlers{Kube: &fakeKube{namespaces: []kube.NamespaceInfo{tc.ns}}}
			rec := httptest.NewRecorder()
			h.PreviewsListJSON(rec, httptest.NewRequest("GET", "/api/previews", nil))
			body := rec.Body.String()
			if got := strings.Contains(body, `"autoUpdate":true`); got != tc.want {
				t.Errorf("body %q contains autoUpdate = %v, want %v", body, got, tc.want)
			}
			if strings.Contains(body, `"autoUpdate":false`) {
				t.Errorf("body = %q, want the field omitted rather than rendered false", body)
			}
		})
	}
}

// --- busy visibility ---------------------------------------------------------

// TestPreviewRecordCarriesBusyFlag pins the flag itself: a tag the
// orchestrator holds is reported as busy on its record, on both the list and
// the single-preview read, and a tag nobody holds is not.
func TestPreviewRecordCarriesBusyFlag(t *testing.T) {
	fk := &fakeKube{namespaces: []kube.NamespaceInfo{
		nsInfo("preview-a", "a", "footstrike-api", "creating"),
		nsInfo("preview-b", "b", "footstrike-api", "ready"),
	}}
	h := &Handlers{Kube: fk, Orch: &fakeOrchestration{busyTags: map[string]bool{"a": true}}}

	recs, err := h.assemblePreviews(context.Background())
	if err != nil {
		t.Fatalf("assemblePreviews: %v", err)
	}
	if len(recs) != 2 || recs[0].Tag != "a" || recs[1].Tag != "b" {
		t.Fatalf("records = %+v, want [a b]", recs)
	}
	if !recs[0].Busy {
		t.Error("a is claimed by the orchestrator but its record reports busy=false")
	}
	if recs[1].Busy {
		t.Error("b is claimed by nobody but its record reports busy=true")
	}
	// The flag must survive into the JSON, since the CLI and the Previews
	// tab are the consumers this exists for.
	rec := httptest.NewRecorder()
	h.PreviewsListJSON(rec, httptest.NewRequest("GET", "/api/previews", nil))
	if body := rec.Body.String(); !strings.Contains(body, `"busy":true`) {
		t.Errorf("list body = %q, want it to carry \"busy\":true", body)
	}

	// Same flag on GET /api/previews/{tag}, which polls one tag rather than
	// listing.
	got, found, err := h.previewByTag(context.Background(), "a")
	if err != nil || !found {
		t.Fatalf("previewByTag(a) = (_, %v, %v)", found, err)
	}
	if !got.Busy {
		t.Error("previewByTag dropped the busy flag")
	}
}

// TestPreviewsListSynthesizesABusyTagWithNoNamespace is the state that made
// the production incident baffling: `bif preview list` said "No preview
// environments" while `bif preview up` said "That preview is busy", and
// neither was the whole truth. A tag can be claimed with no namespace behind
// it — Down holds it after deleting the namespace while it works through the
// Neon branches, Up holds it during membership resolution before the
// namespace exists — and a listing that can only see namespaces cannot show
// that at all.
func TestPreviewsListSynthesizesABusyTagWithNoNamespace(t *testing.T) {
	h := &Handlers{
		Kube: &fakeKube{},
		Orch: &fakeOrchestration{busyTags: map[string]bool{"training-plans": true}},
	}

	recs, err := h.assemblePreviews(context.Background())
	if err != nil {
		t.Fatalf("assemblePreviews: %v", err)
	}
	if len(recs) != 1 {
		t.Fatalf("records = %+v, want exactly the one synthesized record", recs)
	}
	got := recs[0]
	if got.Tag != "training-plans" {
		t.Errorf("Tag = %q, want training-plans", got.Tag)
	}
	if !got.Busy {
		t.Error("Busy = false on a synthesized record, want true")
	}
	if got.Phase != "busy" {
		t.Errorf("Phase = %q, want busy — the claim is all that's known, so the phase must not guess", got.Phase)
	}
	if got.Apps == nil || got.URLs == nil {
		t.Errorf("Apps/URLs = %v/%v, want non-nil so they marshal as [] and {}", got.Apps, got.URLs)
	}

	rec := httptest.NewRecorder()
	h.PreviewsListJSON(rec, httptest.NewRequest("GET", "/api/previews", nil))
	body := rec.Body.String()
	if !strings.Contains(body, `"tag":"training-plans"`) || !strings.Contains(body, `"phase":"busy"`) {
		t.Errorf("body = %q, want the synthesized record to appear with phase busy", body)
	}
	// "terminating" is reserved for a namespace whose Kubernetes phase really
	// is Terminating. There is no namespace here, so claiming it would be a
	// guess — and half the time the wrong one, since Up holds the tag too.
	if strings.Contains(body, "terminating") {
		t.Errorf("body = %q, want no terminating claim for a tag with no namespace", body)
	}
}

// TestPreviewsListInventsNoPhantomRecords is the negative control for the
// synthesis above: it must add a record only for a claimed tag that has
// nothing else describing it, never a duplicate alongside a real record and
// never anything at all for a tag nobody holds.
func TestPreviewsListInventsNoPhantomRecords(t *testing.T) {
	for _, tc := range []struct {
		name string
		busy map[string]bool
	}{
		// The busy tag DOES have a namespace, so it already has a real
		// record; synthesizing on top would show the same preview twice.
		{"claimed tag that has a namespace", map[string]bool{"a": true}},
		// Nothing claimed at all — the overwhelmingly common case.
		{"nothing claimed", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fk := &fakeKube{namespaces: []kube.NamespaceInfo{nsInfo("preview-a", "a", "footstrike-api", "ready")}}
			h := &Handlers{Kube: fk, Orch: &fakeOrchestration{busyTags: tc.busy}}

			recs, err := h.assemblePreviews(context.Background())
			if err != nil {
				t.Fatalf("assemblePreviews: %v", err)
			}
			if len(recs) != 1 || recs[0].Tag != "a" {
				t.Fatalf("records = %+v, want exactly one record for a", recs)
			}
			if recs[0].Phase != "ready" {
				t.Errorf("Phase = %q, want the namespace's own phase, not a synthesized one", recs[0].Phase)
			}
		})
	}
}

// TestPreviewsListOmitsBusyWhenFalse holds the field to the same JSON
// convention autoUpdate follows: absent, not rendered false, for the
// preview nobody is touching — so a consumer reads a missing key as false.
func TestPreviewsListOmitsBusyWhenFalse(t *testing.T) {
	fk := &fakeKube{namespaces: []kube.NamespaceInfo{nsInfo("preview-a", "a", "footstrike-api", "ready")}}
	h := &Handlers{Kube: fk, Orch: &fakeOrchestration{}}

	rec := httptest.NewRecorder()
	h.PreviewsListJSON(rec, httptest.NewRequest("GET", "/api/previews", nil))
	if body := rec.Body.String(); strings.Contains(body, `"busy"`) {
		t.Errorf("body = %q, want the busy key omitted entirely rather than rendered false", body)
	}
}

// TestAssemblePreviewsWithoutAnOrchestrator covers the previews-not-configured
// wiring (main.go leaves Handlers.Orch nil when the preview control plane
// isn't set up): the read path must still work, reporting nothing busy rather
// than panicking on a nil interface.
func TestAssemblePreviewsWithoutAnOrchestrator(t *testing.T) {
	fk := &fakeKube{namespaces: []kube.NamespaceInfo{nsInfo("preview-a", "a", "footstrike-api", "ready")}}
	h := &Handlers{Kube: fk}

	recs, err := h.assemblePreviews(context.Background())
	if err != nil {
		t.Fatalf("assemblePreviews: %v", err)
	}
	if len(recs) != 1 || recs[0].Busy {
		t.Fatalf("records = %+v, want one record reporting busy=false", recs)
	}
	if _, found, err := h.previewByTag(context.Background(), "a"); err != nil || !found {
		t.Fatalf("previewByTag = (_, %v, %v), want it to work with a nil Orch", found, err)
	}
}

func TestAssemblePreviews(t *testing.T) {
	fk := &fakeKube{namespaces: []kube.NamespaceInfo{
		nsInfo("preview-b", "b", "footstrike-api", "ready"),
		nsInfo("preview-a", "a", "footstrike-api", "creating"),
	}}
	h := &Handlers{Kube: fk}
	got, err := h.assemblePreviews(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 2 || got[0].Tag != "a" || got[1].Tag != "b" {
		t.Fatalf("want sorted by tag [a b], got %+v", got)
	}
}

func TestPreviewByTagMissing(t *testing.T) {
	h := &Handlers{Kube: &fakeKube{}}
	_, found, err := h.previewByTag(context.Background(), "nope")
	if err != nil || found {
		t.Fatalf("want (zero,false,nil), got found=%v err=%v", found, err)
	}
}

func TestPreviewsListJSON(t *testing.T) {
	fk := &fakeKube{namespaces: []kube.NamespaceInfo{nsInfo("preview-a", "a", "footstrike-api", "ready")}}
	h := &Handlers{Kube: fk}
	req := httptest.NewRequest("GET", "/api/previews", nil)
	rec := httptest.NewRecorder()
	h.PreviewsListJSON(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q", ct)
	}
	var body struct {
		Previews []previewapi.Record `json:"previews"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(body.Previews) != 1 || body.Previews[0].Tag != "a" {
		t.Errorf("body = %+v", body)
	}
}

func TestPreviewJSONNotFound(t *testing.T) {
	h := &Handlers{Kube: &fakeKube{}}
	req := httptest.NewRequest("GET", "/api/previews/nope", nil)
	req.SetPathValue("tag", "nope")
	rec := httptest.NewRecorder()
	h.PreviewJSON(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
}

func TestPreviewsListJSONKubeError(t *testing.T) {
	h := &Handlers{Kube: &fakeKube{namespacesErr: errors.New("boom")}}
	req := httptest.NewRequest("GET", "/api/previews", nil)
	rec := httptest.NewRecorder()
	h.PreviewsListJSON(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	if body := rec.Body.String(); !strings.Contains(body, `"error"`) {
		t.Errorf("body = %q, want it to contain \"error\"", body)
	}
}

// TestPreviewsListJSONEmpty pins the JSON contract for an empty previews
// list: the field must marshal as [] (via the non-nil make() slice in
// assemblePreviews), never null.
func TestPreviewsListJSONEmpty(t *testing.T) {
	h := &Handlers{Kube: &fakeKube{}}
	req := httptest.NewRequest("GET", "/api/previews", nil)
	rec := httptest.NewRecorder()
	h.PreviewsListJSON(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"previews":[]`) {
		t.Errorf("body = %q, want it to contain \"previews\":[]", body)
	}
}

// --- home page: Previews section ---------------------------------------------

// previewHandlers is newTestHandlers with an orchestrator, so previews are
// configured and the home page lists them.
func previewHandlers(t *testing.T, k *fakeKube) (*Handlers, *auth.Session) {
	t.Helper()
	h, sess := newTestHandlers(t, k)
	h.Orch = newFakeOrchestration()
	return h, sess
}

func homeOf(t *testing.T, h *Handlers, sess *auth.Session) string {
	t.Helper()
	rec := httptest.NewRecorder()
	h.Home(rec, authed(t, "GET", "/", "", sess))
	if rec.Code != http.StatusOK {
		t.Fatalf("code = %d", rec.Code)
	}
	return rec.Body.String()
}

// previewRow isolates one preview's row, so an assertion about it cannot be
// satisfied by text elsewhere on the page (a dialog, another row).
func previewRow(t *testing.T, body, tag string) string {
	t.Helper()
	for _, chunk := range strings.Split(body, `<div class="row"><div class="line pv-line">`)[1:] {
		end := strings.Index(chunk, "</div></div>")
		if end == -1 {
			continue
		}
		if row := chunk[:end]; strings.Contains(row, `<a href="/previews/`+tag+`" class="name mono">`) {
			return row
		}
	}
	t.Fatalf("no preview row for %q in body", tag)
	return ""
}

// previewNote is the row's note span.
func previewNote(t *testing.T, row string) string {
	t.Helper()
	start := strings.Index(row, `<span class="note">`)
	end := strings.Index(row, `<span class="pv-links">`)
	if start == -1 || end == -1 {
		t.Fatalf("row has no note: %q", row)
	}
	return strings.TrimSpace(row[start:end])
}

// countGridCells counts a row's top-level grid children. The phone layout
// places a pv-line's four children by position (style.css's nth-child rules),
// so a row that renders a fifth, or drops one, silently misplaces the rest.
// Nesting depth is tracked, so the note's own spans are not counted.
func countGridCells(row string) int {
	cells, depth := 0, 0
	for {
		i := strings.IndexByte(row, '<')
		if i < 0 {
			return cells
		}
		row = row[i+1:]
		j := strings.IndexByte(row, '>')
		if j < 0 {
			return cells
		}
		tag := row[:j]
		row = row[j+1:]
		if strings.HasPrefix(tag, "/") {
			depth--
			continue
		}
		if depth == 0 {
			cells++
		}
		if !strings.HasSuffix(tag, "/") {
			depth++
		}
	}
}

// noDanglingSeparator fails when a note has two separators with nothing
// between them, the mistake an unconditional " · {{.Field}}" makes for an
// empty field.
func noDanglingSeparator(t *testing.T, note string) {
	t.Helper()
	for _, bad := range []string{"· ·", "·  ·", "· </span>", "— <span class=\"c-red\"></span>"} {
		if strings.Contains(note, bad) {
			t.Errorf("note %q has a dangling separator (%q)", note, bad)
		}
	}
}

func TestHomeListsPreviews(t *testing.T) {
	creating := nsInfo("preview-x", "x", "footstrike-api", "creating")
	creating.Annotations["bifrost/step"] = "building footstrike-api (1/2)"
	h, sess := previewHandlers(t, &fakeKube{namespaces: []kube.NamespaceInfo{
		nsInfo("preview-hae-cadence", "hae-cadence", "foo", "ready"),
		creating,
	}})
	body := homeOf(t, h, sess)

	// The creating preview's step is narrated next to its phase.
	if note := previewNote(t, previewRow(t, body, "x")); !strings.HasPrefix(note, `<span class="note"><span class="c-blu">creating</span> · building footstrike-api (1/2) · `) {
		t.Errorf("creating note = %q", note)
	}
	// The ready preview (no step) renders its bare phase, then straight on to
	// the rest of the note: no step decoration, no stray separator.
	note := previewNote(t, previewRow(t, body, "hae-cadence"))
	if !strings.HasPrefix(note, `<span class="note">ready · `) {
		t.Errorf("ready note = %q", note)
	}
	noDanglingSeparator(t, note)
}

// The "older preview, no step annotation" case: Step is "" but Phase is still
// "creating", and the note must go straight from the phase to the age.
func TestHomePreviewCreatingWithoutStepRendersClean(t *testing.T) {
	h, sess := previewHandlers(t, &fakeKube{namespaces: []kube.NamespaceInfo{
		nsInfo("preview-x", "x", "footstrike-api", "creating"),
	}})
	note := previewNote(t, previewRow(t, homeOf(t, h, sess), "x"))
	if !strings.HasPrefix(note, `<span class="note"><span class="c-blu">creating</span> · <span title="2026-07-27 12:00 UTC">`) {
		t.Errorf("note = %q, want the bare phase followed by the age", note)
	}
	noDanglingSeparator(t, note)
}

// The create dialog. Not the plain <form method="POST"> promote and rollback
// use: POST /api/previews reads the X-CSRF-Token HEADER (verifyMutationCSRF)
// and takes a JSON body, so the submit must be intercepted — hence the
// js-preview-create hook pinned alongside the fields themselves.
func TestHomeShowsPreviewCreateForm(t *testing.T) {
	h, sess := previewHandlers(t, &fakeKube{namespaces: []kube.NamespaceInfo{nsInfo("preview-x", "x", "footstrike-api", "ready")}})
	body := homeOf(t, h, sess)

	for _, want := range []string{
		// A :target dialog (style.css's .modal:target), so it opens with no
		// JS at all — only the POST itself needs fetch().
		`<a href="#modal-preview-create" class="btn ghost small">New preview</a>`,
		`<div id="modal-preview-create" class="modal"`,
		`<a href="#close" class="modal-backdrop"`,
		// The fetch() hook and the endpoint it targets.
		`class="js-preview-create"`,
		`action="/api/previews"`,
		// Branch (required), TTL (optional), auto-update (optional).
		`<input type="text" name="branch"`,
		`<input type="text" name="ttl"`,
		`<input type="checkbox" name="autoUpdate">`,
		`<button type="submit" class="btn" data-csrf=`,
		// Where a 400's or 409's server-owned message is written. Without it
		// every failure would be invisible.
		`js-preview-error`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("create form is missing %s", want)
		}
	}

	// Branch is required on the input: the browser's validation is what stops
	// an empty submit before the fetch runs.
	start := strings.Index(body, `<input type="text" name="branch"`)
	if start == -1 {
		t.Fatal("no branch input to inspect")
	}
	if branchInput := body[start : start+strings.Index(body[start:], ">")]; !strings.Contains(branchInput, "required") {
		t.Errorf("branch input = %q, want it marked required", branchInput)
	}
	// TTL must NOT be required — a preview with no TTL never expires.
	start = strings.Index(body, `<input type="text" name="ttl"`)
	if ttlInput := body[start : start+strings.Index(body[start:], ">")]; strings.Contains(ttlInput, "required") {
		t.Errorf("ttl input = %q, want it optional", ttlInput)
	}
}

// The token the fetch()-driven controls send as X-CSRF-Token. The browser
// always has a session, so a control without the token can only 403.
func TestHomePreviewControlsCarryCSRFToken(t *testing.T) {
	h, sess := previewHandlers(t, &fakeKube{namespaces: []kube.NamespaceInfo{nsInfo("preview-x", "x", "footstrike-api", "ready")}})
	token := csrf(h, sess)
	body := homeOf(t, h, sess)

	// data-csrf specifically: the promote/rollback forms' hidden "csrf"
	// inputs carry the same value, so a bare Contains(token) would pass with
	// the preview controls carrying nothing.
	if !strings.Contains(body, `data-csrf="`+token+`"`) {
		t.Error("preview controls do not carry the session's CSRF token as data-csrf")
	}
	if strings.Contains(body, `data-csrf=""`) {
		t.Error("a preview control rendered an empty CSRF token, which can only 403")
	}

	// The fragment must carry it too: the controls live inside #live, which
	// the background poll replaces wholesale.
	frag := httptest.NewRecorder()
	h.HomeFragment(frag, authed(t, "GET", "/partial/home", "", sess))
	if frag.Code != http.StatusOK {
		t.Fatalf("fragment code = %d", frag.Code)
	}
	if !strings.Contains(frag.Body.String(), `data-csrf="`+token+`"`) {
		t.Error("the polled fragment drops the CSRF token, so controls would stop working after the first refresh")
	}
}

func TestHomeShowsPreviewTeardownControl(t *testing.T) {
	h, sess := previewHandlers(t, &fakeKube{namespaces: []kube.NamespaceInfo{
		nsInfo("preview-hae-cadence", "hae-cadence", "footstrike-api", "ready"),
	}})
	body := homeOf(t, h, sess)

	row := previewRow(t, body, "hae-cadence")
	if !strings.Contains(row, `<span class="act"><a href="#modal-preview-down-hae-cadence" class="btn ghost small">Tear down</a></span>`) {
		t.Errorf("row = %q, want a Tear down button in its action cell", row)
	}
	if n := countGridCells(row); n != 4 {
		t.Errorf("row has %d top-level grid cells, want exactly 4", n)
	}
	if n := strings.Count(body, `href="#modal-preview-down-hae-cadence"`); n != 1 {
		t.Errorf("teardown trigger rendered %d times, want 1 (one responsive row)", n)
	}
	if n := strings.Count(body, `id="modal-preview-down-hae-cadence"`); n != 1 {
		t.Errorf("teardown dialog rendered %d times, want exactly 1", n)
	}
	// The confirm is a <button> carrying the tag and the header token, not a
	// form: HTML forms cannot issue DELETE, and the endpoint will not read a
	// form-encoded csrf value.
	if !strings.Contains(body, `<button type="button" class="btn danger js-preview-down" data-tag="hae-cadence" data-csrf="`+csrf(h, sess)+`">`) {
		t.Error("teardown confirm is not a js-preview-down button carrying the tag and CSRF token")
	}
	if !strings.Contains(body, "js-preview-error") {
		t.Error("teardown dialog has no slot for the server's 404/409 message")
	}
}

// The record assemblePreviews synthesizes for a tag the orchestrator holds
// with NO namespace behind it (busyRecord): phase "busy" and almost nothing
// else. It must offer no teardown — DELETE looks the tag up through
// previewByTag, which does not synthesize, so it would answer 404.
func TestHomeBusyPreviewRendersWithoutTeardown(t *testing.T) {
	h, sess := newTestHandlers(t, &fakeKube{})
	h.Orch = &fakeOrchestration{busyTags: map[string]bool{"training-plans": true}}
	body := homeOf(t, h, sess)

	if strings.Contains(body, "<no value>") {
		t.Error("synthesized busy record rendered '<no value>' (a nil field reference)")
	}
	if strings.Contains(body, "modal-preview-down-training-plans") {
		t.Error("a busy tag with no namespace must not offer teardown — the DELETE would 404")
	}
	row := previewRow(t, body, "training-plans")
	if n := countGridCells(row); n != 4 {
		t.Errorf("busy row has %d top-level grid cells, want exactly 4: %q", n, row)
	}
	if !strings.Contains(row, `<span class="act"></span>`) {
		t.Errorf("busy row = %q, want an empty action cell", row)
	}
	note := previewNote(t, row)
	if note != `<span class="note"><span class="c-blu">busy</span></span>` {
		t.Errorf("busy note = %q, want only the synthesized phase", note)
	}
	// A zero CreatedAt renders no age, and so no empty tooltip either.
	if strings.Contains(body, `title=""`) {
		t.Error("zero CreatedAt left an empty title attribute behind")
	}
	// The create form is still there.
	if !strings.Contains(body, `<div id="modal-preview-create" class="modal"`) {
		t.Error("create form missing from a page whose only record is synthesized")
	}
}

// A preview created with --ttl shows the remaining time, not the instant.
func TestHomePreviewFutureExpiryShowsRemainingTime(t *testing.T) {
	ns := nsInfo("preview-x", "x", "footstrike-api", "ready")
	ns.Annotations["bifrost/expires-at"] = time.Now().Add(6*time.Hour + 5*time.Minute).UTC().Format(time.RFC3339)
	h, sess := previewHandlers(t, &fakeKube{namespaces: []kube.NamespaceInfo{ns}})
	if note := previewNote(t, previewRow(t, homeOf(t, h, sess), "x")); !strings.Contains(note, "</span> · expires in 6h") {
		t.Errorf("note = %q, want the remaining time after the age", note)
	}
}

// The common case — no --ttl, never expires — shows no expiry and no dangling
// separator where it would have been.
func TestHomePreviewNoExpiryRendersClean(t *testing.T) {
	h, sess := previewHandlers(t, &fakeKube{namespaces: []kube.NamespaceInfo{
		nsInfo("preview-x", "x", "footstrike-api", "ready"),
	}})
	note := previewNote(t, previewRow(t, homeOf(t, h, sess), "x"))
	if strings.Contains(note, "expir") {
		t.Errorf("note = %q, want no expiry text for a preview with no TTL", note)
	}
	noDanglingSeparator(t, note)
}

// Auto-update is marked on the row that has it and on no other.
func TestHomePreviewShowsAutoUpdate(t *testing.T) {
	auto := nsInfo("preview-auto", "auto-branch", "footstrike-api", "ready")
	auto.Annotations["bifrost/auto-update"] = "true"
	manual := nsInfo("preview-manual", "manual-branch", "footstrike-api", "ready")
	h, sess := previewHandlers(t, &fakeKube{namespaces: []kube.NamespaceInfo{auto, manual}})
	body := homeOf(t, h, sess)

	if note := previewNote(t, previewRow(t, body, "auto")); !strings.HasSuffix(note, " · auto-updates</span>") {
		t.Errorf("auto-update note = %q", note)
	}
	note := previewNote(t, previewRow(t, body, "manual"))
	if strings.Contains(note, "auto") {
		t.Errorf("a preview that doesn't auto-update must not say so: %q", note)
	}
	noDanglingSeparator(t, note)
}

// Past its expiry but not yet reclaimed by the hourly sweep: "expired", never
// a negative duration.
func TestHomePreviewPastDueExpiryReadsAsExpired(t *testing.T) {
	ns := nsInfo("preview-x", "x", "footstrike-api", "ready")
	ns.Annotations["bifrost/expires-at"] = time.Now().Add(-30 * time.Minute).UTC().Format(time.RFC3339)
	h, sess := previewHandlers(t, &fakeKube{namespaces: []kube.NamespaceInfo{ns}})
	note := previewNote(t, previewRow(t, homeOf(t, h, sess), "x"))
	if !strings.Contains(note, " · expired") {
		t.Errorf("note = %q, want a past-due expiry to read as expired", note)
	}
	if strings.Contains(note, "-30m") || strings.Contains(note, "expires in -") {
		t.Errorf("note = %q, must not show a negative remaining time", note)
	}
}

// A failed preview keeps narrating its last step and shows the error in red,
// as text: the error can carry a URL and is never made a link.
func TestHomePreviewShowsFailedStepAndError(t *testing.T) {
	failed := nsInfo("preview-x", "x", "footstrike-api", "failed")
	failed.Annotations["bifrost/step"] = "building footstrike-api (1/2)"
	failed.Annotations["bifrost/error"] = `build ended with status FAILURE: https://console.example/b/1 <script>x</script>`
	h, sess := previewHandlers(t, &fakeKube{namespaces: []kube.NamespaceInfo{failed}})
	note := previewNote(t, previewRow(t, homeOf(t, h, sess), "x"))
	want := `<span class="c-red">failed</span> · building footstrike-api (1/2) — <span class="c-red">build ended with status FAILURE: https://console.example/b/1 &lt;script&gt;x&lt;/script&gt;</span>`
	if !strings.Contains(note, want) {
		t.Errorf("note = %q, want %q", note, want)
	}
	if strings.Contains(note, `href="https://console.example`) {
		t.Error("the error's URL was turned into a link")
	}
}

// A failed preview list degrades to one line in its own section. Deploys
// still renders, and the raw error never reaches the page.
func TestHomePreviewsDegradeOnKubeError(t *testing.T) {
	h, sess := previewHandlers(t, &fakeKube{
		imgs:          map[string][]string{"foo-staging": {"reg/foo:abc1234"}, "foo-prod": {"reg/foo:abc1234"}},
		namespacesErr: errors.New("boom"),
	})
	body := homeOf(t, h, sess)
	if !strings.Contains(body, `<p class="empty c-red">Could not list previews.</p>`) {
		t.Error("a failed preview list should say so in one line")
	}
	if !strings.Contains(body, `data-key="foo"`) {
		t.Error("a failed preview list must not hide Deploys")
	}
	if strings.Contains(body, "boom") {
		t.Error("raw kube error must not leak into the rendered page")
	}
}

// Without an orchestrator the section is one muted line: no list, no button,
// no dialog.
func TestHomePreviewsNotConfigured(t *testing.T) {
	h, sess := newTestHandlers(t, &fakeKube{namespaces: []kube.NamespaceInfo{
		nsInfo("preview-hae-cadence", "hae-cadence", "footstrike-api", "ready"),
	}})
	body := homeOf(t, h, sess)
	if !strings.Contains(body, `<p class="empty">Previews are not configured on this bifrost.</p>`) {
		t.Error("previews-not-configured line missing")
	}
	for _, not := range []string{"modal-preview-create", "hae-cadence", "New preview"} {
		if strings.Contains(body, not) {
			t.Errorf("an unconfigured bifrost rendered %q", not)
		}
	}
}

func TestHomeNoPreviewsEmptyState(t *testing.T) {
	h, sess := previewHandlers(t, &fakeKube{})
	if body := homeOf(t, h, sess); !strings.Contains(body, `<p class="empty">No preview environments.</p>`) {
		t.Error("empty state missing")
	}
}

// The polling cadence: base.html's JS picks the 4s cadence purely from a
// data-active attribute inside #live. On an idle fleet that can only come
// from a creating preview.
func TestHomeCreatingPreviewDrivesFastPoll(t *testing.T) {
	render := func(t *testing.T, namespaces []kube.NamespaceInfo) string {
		t.Helper()
		h, sess := previewHandlers(t, &fakeKube{namespaces: namespaces})
		return homeOf(t, h, sess)
	}

	t.Run("creating", func(t *testing.T) {
		creating := nsInfo("preview-x", "x", "footstrike-api", "creating")
		creating.Annotations["bifrost/step"] = "branching databases"
		body := render(t, []kube.NamespaceInfo{nsInfo("preview-hae-cadence", "hae-cadence", "footstrike-api", "ready"), creating})
		if !strings.Contains(body, `<div class="home" data-active>`) {
			t.Error("a creating preview must mark the page data-active so it polls on the fast cadence")
		}
	})

	t.Run("ready only", func(t *testing.T) {
		body := render(t, []kube.NamespaceInfo{nsInfo("preview-hae-cadence", "hae-cadence", "footstrike-api", "ready")})
		if !strings.Contains(body, `<div class="home">`) {
			t.Error("a settled page must render the container without data-active")
		}
		// The leading space matters: the polling JS mentions '[data-active]'.
		if strings.Contains(body, " data-active") {
			t.Error("no preview is in flight and the fleet is idle: nothing should be data-active")
		}
	})
}

func TestHomeFragmentListsPreviews(t *testing.T) {
	h, sess := previewHandlers(t, &fakeKube{namespaces: []kube.NamespaceInfo{
		nsInfo("preview-hae-cadence", "hae-cadence", "foo", "ready"),
	}})
	rec := httptest.NewRecorder()
	h.HomeFragment(rec, authed(t, "GET", "/partial/home", "", sess))
	if rec.Code != http.StatusOK {
		t.Fatalf("code = %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "hae-cadence") {
		t.Error("preview tag missing from fragment")
	}
	if strings.Contains(body, "<!DOCTYPE") || strings.Contains(body, `class="brand"`) {
		t.Error("fragment should not include full-page chrome")
	}
}

// The way in to the detail page: the tag is the row's link, once per row.
func TestHomeLinksPreviewRowsToTheDetailPage(t *testing.T) {
	h, sess := previewHandlers(t, &fakeKube{namespaces: []kube.NamespaceInfo{
		nsInfo("preview-hae-cadence", "hae-cadence", "footstrike-api", "ready"),
	}})
	body := homeOf(t, h, sess)
	if n := strings.Count(body, `<a href="/previews/hae-cadence" class="name mono">hae-cadence</a>`); n != 1 {
		t.Errorf("tag link rendered %d times, want 1", n)
	}
	if n := countGridCells(previewRow(t, body, "hae-cadence")); n != 4 {
		t.Errorf("row has %d top-level grid cells, want exactly 4", n)
	}
	// Each member's URL is a link, named by its app.
	if !strings.Contains(body, `<a href="https://footstrike-api-hae-cadence.preview.footstrike.run" target="_blank" rel="noopener">footstrike-api ↗</a>`) {
		t.Error("the row does not link the preview's app URL")
	}
}

// --- per-preview detail page --------------------------------------------------

// detailPage renders GET /previews/{tag}. The path value is set explicitly
// because these tests call the handler directly rather than through the mux
// pattern that would otherwise populate it.
func detailPage(t *testing.T, h *Handlers, sess *auth.Session, tag string) string {
	t.Helper()
	req := authed(t, "GET", "/previews/"+tag, "", sess)
	req.SetPathValue("tag", tag)
	rec := httptest.NewRecorder()
	h.Preview(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200", rec.Code)
	}
	return rec.Body.String()
}

// The page's reason to exist is the URLs, each as a full, readable link.
func TestPreviewDetailPageShowsEverythingWithURLsProminent(t *testing.T) {
	ns := nsInfo("preview-hae-cadence", "hae-cadence", "footstrike-api,footstrike-dashboard", "ready")
	ns.Annotations["bifrost/auto-update"] = "true"
	ns.Annotations["bifrost/expires-at"] = time.Now().Add(6*time.Hour + 5*time.Minute).UTC().Format(time.RFC3339)
	h, sess := newTestHandlers(t, &fakeKube{namespaces: []kube.NamespaceInfo{ns}})

	body := detailPage(t, h, sess, "hae-cadence")

	for _, app := range []string{"footstrike-api", "footstrike-dashboard"} {
		u := "https://" + app + "-hae-cadence.preview.footstrike.run"
		if want := `<li><span class="k">` + app + `</span><a href="` + u + `" target="_blank" rel="noopener">` + u + `</a></li>`; !strings.Contains(body, want) {
			t.Errorf("%s's URL is not rendered as a labelled, prominent link (want %s)", app, want)
		}
	}
	for _, want := range []string{
		`<h1 class="title mono">hae-cadence</h1>`,
		`<p class="status">ready</p>`,
		`<dt>BRANCH</dt><dd class="mono">hae-cadence</dd>`,
		`<dt>HEALTH</dt><dd>unknown</dd>`,
		`<dt>AUTO-UPDATE</dt><dd>on</dd>`,
		`title="2026-07-27 12:00 UTC"`, // created-at
		"expires in 6h",
		`<a href="/" class="brand">← Bifrost</a>`, // the way back, in place of tabs
	} {
		if !strings.Contains(body, want) {
			t.Errorf("detail page is missing %s", want)
		}
	}
	if strings.Contains(body, "<no value>") {
		t.Error("detail page rendered '<no value>' (a nil field reference)")
	}
}

// The live-progress half: a per-tag fragment URL plus data-active is the
// whole mechanism by which this page narrates `bif preview up`.
func TestPreviewDetailPageCreatingNarratesStepAndPollsFast(t *testing.T) {
	t.Run("creating", func(t *testing.T) {
		ns := nsInfo("preview-x", "x", "footstrike-api", "creating")
		ns.Annotations["bifrost/step"] = "branching databases"
		ns.Annotations["bifrost/step-since"] = time.Now().Add(-2 * time.Minute).UTC().Format(time.RFC3339)
		h, sess := newTestHandlers(t, &fakeKube{namespaces: []kube.NamespaceInfo{ns}})

		body := detailPage(t, h, sess, "x")

		if !strings.Contains(body, `creating</span> · branching databases`) {
			t.Error("the current step is not narrated beside the phase")
		}
		if !strings.Contains(body, "· running 2m") {
			t.Error("the step does not report how long it has been running")
		}
		if !strings.Contains(body, `<section class="preview-detail" data-active>`) {
			t.Error("a creating preview must mark the page data-active so it polls on the fast cadence")
		}
		if !strings.Contains(body, `data-refresh="/partial/previews/x"`) {
			t.Error("the page must poll its own per-tag fragment")
		}
	})

	t.Run("settled", func(t *testing.T) {
		h, sess := newTestHandlers(t, &fakeKube{namespaces: []kube.NamespaceInfo{
			nsInfo("preview-x", "x", "footstrike-api", "ready"),
		}})

		body := detailPage(t, h, sess, "x")

		if !strings.Contains(body, `<section class="preview-detail">`) {
			t.Error("a settled preview must render the container without data-active")
		}
		if strings.Contains(body, " data-active") {
			t.Error("nothing is in flight: nothing should be data-active")
		}
		if strings.Contains(body, "· running") {
			t.Error("a ready preview has no running step and must not claim one")
		}
	})
}

func TestPreviewDetailPageFailedShowsError(t *testing.T) {
	ns := nsInfo("preview-x", "x", "footstrike-api", "failed")
	ns.Annotations["bifrost/step"] = "building footstrike-api (1/2)"
	ns.Annotations["bifrost/error"] = "build ended with status FAILURE"
	h, sess := newTestHandlers(t, &fakeKube{namespaces: []kube.NamespaceInfo{ns}})

	body := detailPage(t, h, sess, "x")

	if !strings.Contains(body, `<span class="c-red">build ended with status FAILURE</span>`) {
		t.Error("a failed preview must show its error in red")
	}
	// Failed reads as failed at a glance (red), not as blue in-progress.
	if !strings.Contains(body, `<span class="c-red">failed</span> · building footstrike-api (1/2)`) {
		t.Error("a failed preview must read red and still narrate the step it died on")
	}
}

// A tag can be claimed with no namespace behind it; the home page shows a
// synthesized row for it, but previewByTag 404s (DeletePreviewJSON depends on
// that). The page must say what is happening and poll itself into the real
// preview.
func TestPreviewDetailPageBusyTagClickThrough(t *testing.T) {
	h, sess := newTestHandlers(t, &fakeKube{})
	h.Orch = &fakeOrchestration{busyTags: map[string]bool{"training-plans": true}}

	body := detailPage(t, h, sess, "training-plans")

	if !strings.Contains(body, "This preview is mid-operation") {
		t.Error("a claimed tag with no namespace must be explained, not left looking broken")
	}
	if strings.Contains(body, "No preview environment with this tag") {
		t.Error("a tag the list just showed must not read as nonexistent")
	}
	if !strings.Contains(body, `<section class="preview-detail" data-active>`) {
		t.Error("a mid-operation tag must poll fast so the page becomes the real preview on its own")
	}
	if strings.Contains(body, "<no value>") {
		t.Error("the synthesized record rendered '<no value>' (a nil field reference)")
	}
	if strings.Contains(body, `class="urls"`) || strings.Contains(body, `<dt>BRANCH</dt>`) {
		t.Error("a tag with no namespace has nothing to describe and must not render the detail blocks")
	}
	if strings.Contains(body, "0001-01-01") || strings.Contains(body, `title=""`) {
		t.Error("a zero CreatedAt leaked into the page")
	}
}

// Two ways there is nothing to show, which must not be conflated: a tag that
// isn't a preview (404, a real page with a way back), and a failed cluster
// read (502, which must not claim the preview is gone or leak the error).
func TestPreviewDetailPageUnknownTag(t *testing.T) {
	t.Run("missing", func(t *testing.T) {
		h, sess := newTestHandlers(t, &fakeKube{})
		req := authed(t, "GET", "/previews/nope", "", sess)
		req.SetPathValue("tag", "nope")
		rec := httptest.NewRecorder()
		h.Preview(rec, req)

		if rec.Code != http.StatusNotFound {
			t.Fatalf("code = %d, want 404 for a tag that is not a preview", rec.Code)
		}
		body := rec.Body.String()
		if !strings.Contains(body, "No preview environment with this tag") {
			t.Error("an unknown tag must get a clean not-found page")
		}
		if !strings.Contains(body, `<a href="/" class="brand">← Bifrost</a>`) {
			t.Error("not-found page has no way back")
		}
		if strings.Contains(body, "<no value>") {
			t.Error("not-found page rendered '<no value>'")
		}
		if strings.Contains(body, `class="urls"`) || strings.Contains(body, `<dt>BRANCH</dt>`) {
			t.Error("not-found page rendered the detail blocks for a preview that does not exist")
		}
	})

	t.Run("cluster read failed", func(t *testing.T) {
		h, sess := newTestHandlers(t, &fakeKube{namespacesErr: errors.New("boom")})
		req := authed(t, "GET", "/previews/x", "", sess)
		req.SetPathValue("tag", "x")
		rec := httptest.NewRecorder()
		h.Preview(rec, req)

		if rec.Code != http.StatusBadGateway {
			t.Fatalf("code = %d, want 502 — the read failed, so whether the preview exists is unknown", rec.Code)
		}
		body := rec.Body.String()
		if !strings.Contains(body, "Could not read this preview from the cluster") {
			t.Error("a failed read must say so")
		}
		if strings.Contains(body, "No preview environment with this tag") {
			t.Error("a failed read must not be reported as a preview that doesn't exist")
		}
		if strings.Contains(body, "boom") {
			t.Error("raw kube error leaked into the rendered page")
		}
	})
}

// A record with no creation time omits the title attribute and shows a dash.
func TestPreviewDetailPageZeroCreatedAt(t *testing.T) {
	ns := nsInfo("preview-x", "x", "footstrike-api", "ready")
	ns.CreatedAt = time.Time{}
	h, sess := newTestHandlers(t, &fakeKube{namespaces: []kube.NamespaceInfo{ns}})

	body := detailPage(t, h, sess, "x")

	if strings.Contains(body, "0001-01-01") {
		t.Error("a zero CreatedAt rendered as 0001-01-01")
	}
	if strings.Contains(body, `title=""`) {
		t.Error("a zero CreatedAt left an empty title attribute behind")
	}
	if !strings.Contains(body, `<dt>CREATED</dt><dd>—</dd>`) {
		t.Error("a zero CreatedAt must leave a dashed row, not a blank one")
	}
}

// The fragment answers 200 even for a tag with nothing behind it: refresh()
// treats a non-ok response as a failed poll, so a preview torn down while its
// page is open would otherwise freeze on stale content.
func TestPreviewDetailFragmentIsBodyOnlyAndAlwaysOK(t *testing.T) {
	fragment := func(t *testing.T, h *Handlers, sess *auth.Session, tag string) *httptest.ResponseRecorder {
		t.Helper()
		req := authed(t, "GET", "/partial/previews/"+tag, "", sess)
		req.SetPathValue("tag", tag)
		rec := httptest.NewRecorder()
		h.PreviewFragment(rec, req)
		return rec
	}

	h, sess := newTestHandlers(t, &fakeKube{namespaces: []kube.NamespaceInfo{
		nsInfo("preview-hae-cadence", "hae-cadence", "footstrike-api", "ready"),
	}})

	rec := fragment(t, h, sess, "hae-cadence")
	if rec.Code != http.StatusOK {
		t.Fatalf("code = %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "https://footstrike-api-hae-cadence.preview.footstrike.run") {
		t.Error("fragment is missing the preview's URLs")
	}
	if strings.Contains(body, "<!DOCTYPE") || strings.Contains(body, `class="brand"`) {
		t.Error("fragment should not include full-page chrome")
	}

	gone := fragment(t, h, sess, "torn-down")
	if gone.Code != http.StatusOK {
		t.Fatalf("gone fragment code = %d, want 200 so the poll swaps rather than going stale", gone.Code)
	}
	if !strings.Contains(gone.Body.String(), "No preview environment with this tag") {
		t.Error("a preview torn down while its page is open must swap to the not-found body")
	}
}

// A create that failed before it made a namespace (no repository has the
// branch) is answered as a failed preview, not a 404: a 404 is what
// `bif preview up` reads as "not created yet", and it would wait out its
// whole timeout.
func TestPreviewJSONReportsAFailureFromBeforeTheNamespace(t *testing.T) {
	failure := preview.EarlyFailure{
		Branch:  "gone",
		Message: `preview: Up: no previewable repository has a branch named "gone" (deleted after a merge, never pushed, or mistyped?)`,
	}
	get := func(orch *fakeOrchestration) *httptest.ResponseRecorder {
		h := &Handlers{Kube: &fakeKube{}, Orch: orch}
		req := httptest.NewRequest("GET", "/api/previews/gone", nil)
		req.SetPathValue("tag", "gone")
		rec := httptest.NewRecorder()
		h.PreviewJSON(rec, req)
		return rec
	}

	rec := get(&fakeOrchestration{early: map[string]preview.EarlyFailure{"gone": failure}})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 with a failed record; body %s", rec.Code, rec.Body)
	}
	var got previewapi.Record
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Tag != "gone" || got.Branch != "gone" || got.Phase != "failed" || got.Error != failure.Message {
		t.Errorf("record = %+v", got)
	}

	// While something is in flight for the tag, an old failure says nothing
	// about it: the caller must keep waiting.
	rec = get(&fakeOrchestration{
		early:    map[string]preview.EarlyFailure{"gone": failure},
		busyTags: map[string]bool{"gone": true},
	})
	if rec.Code != http.StatusNotFound {
		t.Errorf("busy tag: status = %d, want 404", rec.Code)
	}

	// No failure recorded: still simply unknown.
	if rec = get(&fakeOrchestration{}); rec.Code != http.StatusNotFound {
		t.Errorf("no failure: status = %d, want 404", rec.Code)
	}
}
