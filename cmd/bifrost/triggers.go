package main

import (
	"context"
	"errors"
	"slices"

	"github.com/eswan18/bifrost/internal/gcb"
)

// triggerLister is what start-up needs from the Cloud Build client: its
// trigger list across every configured location (gcb.Client.Triggers).
type triggerLister interface {
	Triggers(ctx context.Context) (gcb.Triggers, error)
}

// resolveTriggers finds, once, the trigger each service builds with: by name,
// "{service}-build" for the home page (returned keyed by service) and
// "{service}-preview-build" for the preview orchestrator (keyed by that full
// name, which is the orchestrator's own lookup key). Each keeps the Cloud
// Build location it was found in. A name found in two locations uses the
// regional one and logs a line naming both (gcb.Triggers.Pick).
//
// Start-up never waits on, or fails because of, one location. Each location
// is listed under its own gcb.LocationTimeout, so one that errors or hangs
// costs at most that long. It is logged, and the services whose triggers are
// there have none — no pipeline link, no preview builds — until bifrost
// restarts and lists them again. That includes global: when global cannot be
// listed bifrost starts without its triggers and logs why, which is what it
// always did when its one trigger list failed. A retry in the background was
// considered and not done: it would turn these maps, read on every request
// and by the preview orchestrator, into shared state that changes under them,
// for a failure that is logged and that a restart mends.
//
// It also logs how many triggers each location holds, so a well-formed but
// wrong location (zero found) is visible, and warns when the locations leave
// out global.
func resolveTriggers(ctx context.Context, list triggerLister, locations, services, previewable []string, logf func(string, ...any)) (mainline, preview map[string]gcb.Trigger) {
	if w := gcb.NoGlobalWarning(locations); w != "" {
		logf("%s", w)
	}

	found, err := list.Triggers(ctx)
	var failed gcb.LocationErrors
	if err != nil && !errors.As(err, &failed) {
		logf("cloud build triggers unavailable, pipeline links and preview builds disabled: %v", err)
		return nil, nil
	}

	counts := map[string]int{}
	for _, ts := range found {
		for _, t := range ts {
			counts[t.Location]++
		}
	}
	for _, loc := range locations {
		i := slices.IndexFunc(failed, func(e gcb.LocationError) bool { return e.Location == loc })
		if i >= 0 {
			logf("cloud build triggers in %s unavailable, so services whose triggers are there have no pipeline link and no preview builds until bifrost restarts: %v", loc, failed[i].Err)
			continue
		}
		logf("cloud build triggers in %s: %d found", loc, counts[loc])
	}

	warn := func(msg string) { logf("%s", msg) }
	mainlineNames := make([]string, len(services))
	for i, svc := range services {
		mainlineNames[i] = svc + "-build"
	}
	picked := found.Pick(mainlineNames, warn)
	mainline = make(map[string]gcb.Trigger, len(picked))
	for _, svc := range services {
		if t, ok := picked[svc+"-build"]; ok {
			mainline[svc] = t
		}
	}
	previewNames := make([]string, len(previewable))
	for i, svc := range previewable {
		previewNames[i] = svc + "-preview-build"
	}
	return mainline, found.Pick(previewNames, warn)
}
