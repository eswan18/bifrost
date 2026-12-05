package web

import (
	"fmt"
	"sort"
	"strings"
)

// notePart is one " · "-separated piece of a home-page row's note. Class is
// one of statusClass's colours, or "" for the row's default muted text.
type notePart struct {
	Text  string
	Class string
}

// The groups home-page rows sort in, rows needing attention first.
const (
	groupProblem = iota // crash, stalled deploy, failed build, argo trouble, failed job, unknown
	groupPromote        // promotable
	groupMoving         // deploying or building
	groupQuiet          // in sync and healthy
)

// deriveRow re-presents what assembleApp and attachChanges already derived as
// a home-page row: the single most important note, at most one action, and
// the group the row sorts in. It decides nothing about health itself.
func (a *appView) deriveRow() {
	var kind int
	a.Note, kind = a.note()
	switch {
	case kind == groupProblem:
		a.Group = groupProblem
	case a.ShowPromote:
		a.Group = groupPromote
	default:
		a.Group = kind
	}
	a.Quiet = a.Group == groupQuiet
	// By commit, not tag: suffix taggers run "{sha}-staging" and
	// "{sha}-prod" for the same build.
	a.Diverged = a.Staging.Short() != a.Prod.Short()

	switch {
	case a.ShowPromote:
		a.Action = "promote"
	case (a.Prod.Status == "crash" || a.Prod.Stuck) && a.Prod.PrevImage != "":
		a.Action = "rollback"
	}
}

// note picks the row's note by priority: crash › stalled deploy › unknown ›
// failed build › argo trouble › deploying › what a promotion would ship ›
// failed job › building › in sync. It returns the note and the kind of thing
// it reports, as a group.
func (a appView) note() ([]notePart, int) {
	envs := []envView{a.Staging, a.Prod}
	which := func(match func(envView) bool) (names string, hit []envView) {
		var n []string
		for _, e := range envs {
			if match(e) {
				n = append(n, e.Env)
				hit = append(hit, e)
			}
		}
		return strings.Join(n, " and "), hit
	}

	if names, hit := which(func(e envView) bool { return e.Status == "crash" }); names != "" {
		var restarts int32
		for _, e := range hit {
			restarts = max(restarts, e.Restarts)
		}
		parts := []notePart{{names + " crash-looping", "c-red"}}
		if restarts > 0 {
			parts = append(parts, notePart{Text: fmt.Sprintf("%d restarts", restarts)})
		}
		return parts, groupProblem
	}
	if _, hit := which(func(e envView) bool { return e.Stuck }); len(hit) > 0 {
		return []notePart{{hit[0].Env + " " + hit[0].Label, "c-amb"}}, groupProblem
	}
	if a.Overall == "unknown" {
		if names, _ := which(func(e envView) bool { return e.Status == "unknown" }); names != "" {
			return []notePart{{names + " unknown", "c-amb"}}, groupProblem
		}
		return []notePart{{"state unknown", "c-amb"}}, groupProblem
	}
	if a.Build.State == "failed" {
		return []notePart{{"build failed", "c-red"}}, groupProblem
	}
	// deriveEnv's ArgoCD label: an env that is healthy by its pods but that
	// ArgoCD reports as Degraded, Missing or OutOfSync.
	if _, hit := which(func(e envView) bool { return e.Status == "ok" && e.LabelClass == "c-amb" }); len(hit) > 0 {
		return []notePart{{hit[0].Env + " " + hit[0].Label, "c-amb"}}, groupProblem
	}
	if a.Overall == "deploying" {
		text := "deploying…"
		if names, _ := which(func(e envView) bool { return e.Status == "deploying" }); names == "staging" || names == "prod" {
			text = "deploying to " + names + "…"
		}
		return []notePart{{text, "c-blu"}}, groupMoving
	}
	if c := a.Changes; a.ShowPromote && c != nil && !c.Unavailable {
		parts := []notePart{{Text: c.Note}}
		if c.UnreadNote != "" {
			parts = append(parts, notePart{c.UnreadNote, "c-amb"})
		}
		return parts, groupPromote
	}
	failed := 0
	for _, j := range a.Jobs {
		if j.State == "failed" {
			failed++
		}
	}
	if failed > 0 {
		return []notePart{{plural(failed, "job") + " failed", "c-red"}}, groupProblem
	}
	if a.Build.State == "building" {
		return []notePart{{"building…", "c-blu"}}, groupMoving
	}
	if a.ShowPromote {
		return nil, groupPromote
	}
	return []notePart{{Text: "in sync"}}, groupQuiet
}

// Short is what the row's version column shows for an env: its commit when
// the tag carries one, else the tag itself.
func (e envView) Short() string {
	if e.SHA != "" {
		return e.SHA
	}
	return e.Tag
}

// sortRows returns the apps in home-page order: by group, then by name.
func sortRows(apps []appView) []appView {
	out := append([]appView(nil), apps...)
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Group != out[j].Group {
			return out[i].Group < out[j].Group
		}
		return out[i].Name < out[j].Name
	})
	return out
}
