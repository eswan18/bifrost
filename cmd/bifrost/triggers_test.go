package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	cloudbuild "google.golang.org/api/cloudbuild/v1"
	"google.golang.org/api/option"

	"github.com/eswan18/bifrost/internal/gcb"
)

// fakeLister answers Triggers with fixed values.
type fakeLister struct {
	found gcb.Triggers
	err   error
}

func (f fakeLister) Triggers(context.Context) (gcb.Triggers, error) { return f.found, f.err }

// logLines collects what resolveTriggers logs, one entry per call.
type logLines []string

func (l *logLines) logf(format string, args ...any) { *l = append(*l, fmt.Sprintf(format, args...)) }

func (l logLines) with(parts ...string) []string {
	var out []string
	for _, line := range l {
		all := true
		for _, p := range parts {
			all = all && strings.Contains(line, p)
		}
		if all {
			out = append(out, line)
		}
	}
	return out
}

var (
	bothLocations = []string{gcb.Global, "us-central1"}
	fleetNames    = []string{"bifrost", "gray", "haruspex", "comms"}
	previewNames  = []string{"gray", "haruspex"}
)

// mixedFleet is Cloud Build mid-transition: bifrost and comms global, gray
// regional, haruspex in both while it moves.
func mixedFleet() gcb.Triggers {
	return gcb.Triggers{
		"bifrost-build":          {{ID: "g-bifrost", Location: gcb.Global}},
		"comms-build":            {{ID: "g-comms", Location: gcb.Global}},
		"gray-build":             {{ID: "r-gray", Location: "us-central1"}},
		"gray-preview-build":     {{ID: "r-gray-preview", Location: "us-central1"}},
		"haruspex-build":         {{ID: "g-haruspex", Location: gcb.Global}, {ID: "r-haruspex", Location: "us-central1"}},
		"haruspex-preview-build": {{ID: "g-haruspex-preview", Location: gcb.Global}},
	}
}

func TestResolveTriggersMixedFleet(t *testing.T) {
	var log logLines
	mainline, preview := resolveTriggers(context.Background(), fakeLister{found: mixedFleet()}, bothLocations, fleetNames, previewNames, log.logf)

	want := map[string]gcb.Trigger{
		"bifrost":  {ID: "g-bifrost", Location: gcb.Global},
		"comms":    {ID: "g-comms", Location: gcb.Global},
		"gray":     {ID: "r-gray", Location: "us-central1"},
		"haruspex": {ID: "r-haruspex", Location: "us-central1"},
	}
	if len(mainline) != len(want) {
		t.Errorf("mainline = %v, want %v", mainline, want)
	}
	for svc, w := range want {
		if mainline[svc] != w {
			t.Errorf("mainline[%s] = %+v, want %+v", svc, mainline[svc], w)
		}
	}
	if preview["gray-preview-build"] != (gcb.Trigger{ID: "r-gray-preview", Location: "us-central1"}) ||
		preview["haruspex-preview-build"] != (gcb.Trigger{ID: "g-haruspex-preview", Location: gcb.Global}) {
		t.Errorf("preview = %v", preview)
	}
	// One count per location, and one line for the name found twice.
	if got := log.with("cloud build triggers in global:", "4 found"); len(got) != 1 {
		t.Errorf("log %q, want one line counting global's 4 triggers", log)
	}
	if got := log.with("cloud build triggers in us-central1:", "3 found"); len(got) != 1 {
		t.Errorf("log %q, want one line counting us-central1's 3 triggers", log)
	}
	if got := log.with("haruspex-build", "global", "us-central1", "using the one in us-central1"); len(got) != 1 {
		t.Errorf("log %q, want one line naming both of haruspex-build's locations", log)
	}
}

// TestResolveTriggersOneLocationFails: start-up goes on with the locations
// that answered, and says plainly which one did not and what that costs.
func TestResolveTriggersOneLocationFails(t *testing.T) {
	found := mixedFleet()
	for name, ts := range found {
		var kept []gcb.Trigger
		for _, tr := range ts {
			if tr.Location == gcb.Global {
				kept = append(kept, tr)
			}
		}
		if kept == nil {
			delete(found, name)
		} else {
			found[name] = kept
		}
	}
	var log logLines
	mainline, preview := resolveTriggers(context.Background(), fakeLister{
		found: found,
		err:   gcb.LocationErrors{{Location: "us-central1", Err: errors.New("no answer within 5s")}},
	}, bothLocations, fleetNames, previewNames, log.logf)

	if mainline["bifrost"].ID != "g-bifrost" || mainline["haruspex"].ID != "g-haruspex" {
		t.Errorf("mainline = %v, want global's triggers resolved", mainline)
	}
	if _, ok := mainline["gray"]; ok {
		t.Errorf("gray = %+v, want none: its location did not answer", mainline["gray"])
	}
	if _, ok := preview["gray-preview-build"]; ok {
		t.Errorf("gray's preview trigger = %+v, want none", preview["gray-preview-build"])
	}
	if got := log.with("us-central1", "no answer within 5s", "until bifrost restarts"); len(got) != 1 {
		t.Errorf("log %q, want one line naming us-central1, why, and that a restart is needed", log)
	}
}

// TestResolveTriggersGlobalFailsAsMainDid: global failing is what origin/main
// did on any trigger-list failure — log it and start with no global triggers
// — and the locations that answered are still used.
func TestResolveTriggersGlobalFailsAsMainDid(t *testing.T) {
	var log logLines
	mainline, _ := resolveTriggers(context.Background(), fakeLister{
		found: gcb.Triggers{"gray-build": {{ID: "r-gray", Location: "us-central1"}}},
		err:   gcb.LocationErrors{{Location: gcb.Global, Err: errors.New("403")}},
	}, bothLocations, fleetNames, previewNames, log.logf)

	if len(mainline) != 1 || mainline["gray"].ID != "r-gray" {
		t.Errorf("mainline = %v, want only gray's regional trigger", mainline)
	}
	if got := log.with("cloud build triggers in global", "unavailable", "403"); len(got) != 1 {
		t.Errorf("log %q, want one line saying global's triggers are unavailable", log)
	}
}

// An error that names no location — no client, no credentials — leaves no
// triggers at all, exactly as origin/main did.
func TestResolveTriggersWholeFailure(t *testing.T) {
	var log logLines
	mainline, preview := resolveTriggers(context.Background(), fakeLister{err: errors.New("could not find default credentials")}, bothLocations, fleetNames, previewNames, log.logf)
	if mainline != nil || preview != nil {
		t.Errorf("triggers = %v, %v, want none", mainline, preview)
	}
	if got := log.with("cloud build triggers unavailable", "could not find default credentials"); len(got) != 1 {
		t.Errorf("log %q, want the failure logged", log)
	}
}

func TestResolveTriggersWarnsWithoutGlobal(t *testing.T) {
	var log logLines
	resolveTriggers(context.Background(), fakeLister{found: gcb.Triggers{}}, []string{"us-central1"}, fleetNames, previewNames, log.logf)
	if got := log.with("WARNING", "leaves out global"); len(got) != 1 {
		t.Errorf("log %q, want a warning that global is not listed", log)
	}
}

// TestStartUpSurvivesAHungLocation runs the real Cloud Build client against a
// fake API whose us-central1 never answers. Start-up's trigger resolution
// returns once that location's own timeout runs out, with global's triggers
// resolved, instead of holding bifrost before it ever listens.
func TestStartUpSurvivesAHungLocation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/projects/ethans-services/triggers":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(cloudbuild.ListBuildTriggersResponse{Triggers: []*cloudbuild.BuildTrigger{
				{Id: "g-bifrost", Name: "bifrost-build"},
			}})
		case "/v1/projects/ethans-services/locations/us-central1/triggers":
			<-r.Context().Done() // never answers
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	client, err := gcb.New(context.Background(), "ethans-services", bothLocations,
		option.WithEndpoint(srv.URL), option.WithoutAuthentication())
	if err != nil {
		t.Fatalf("gcb.New: %v", err)
	}

	type result struct{ mainline map[string]gcb.Trigger }
	done := make(chan result, 1)
	var log logLines
	go func() {
		m, _ := resolveTriggers(context.Background(), client, bothLocations, fleetNames, previewNames, log.logf)
		done <- result{m}
	}()
	select {
	case r := <-done:
		if r.mainline["bifrost"].ID != "g-bifrost" {
			t.Errorf("mainline = %v, want global's bifrost-build", r.mainline)
		}
		if got := log.with("us-central1", "until bifrost restarts"); len(got) != 1 {
			t.Errorf("log %q, want the hung location named", log)
		}
	case <-time.After(gcb.LocationTimeout + 10*time.Second):
		t.Fatal("trigger resolution did not return: a hung location must not hold up start-up")
	}
}
