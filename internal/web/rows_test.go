package web

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/eswan18/bifrost/internal/kube"
	"github.com/eswan18/bifrost/internal/registry"
)

// --- row derivation ---------------------------------------------------------

func okEnv(env, tag string) envView {
	return envView{Env: env, Tag: tag, Status: "ok", Label: "healthy", LabelClass: "c-mut"}
}

// inSync is a healthy, settled app: the quiet row everything else is a
// departure from.
func inSync(name string) appView {
	return appView{Name: name, Staging: okEnv("staging", "abc1234"), Prod: okEnv("prod", "abc1234"), Overall: "sync", Build: buildView{State: "ok"}}
}

func TestRowNotePriority(t *testing.T) {
	crash := func(e envView) envView { e.Status, e.Restarts, e.LabelClass = "crash", 7, "c-red"; return e }
	deploying := func(e envView) envView { e.Status, e.LabelClass = "deploying", "c-blu"; return e }
	failedJob := []jobView{{State: "failed"}, {State: "ok"}}
	changes := &changesView{Note: "3 changes", UnreadNote: "1 unread"}

	cases := []struct {
		name      string
		edit      func(*appView)
		wantNote  []notePart
		wantGroup int
	}{
		{"in sync", func(a *appView) {}, []notePart{{Text: "in sync"}}, groupQuiet},
		{"prod crash beats everything", func(a *appView) {
			a.Prod = crash(a.Prod)
			a.Overall = "crash"
			a.Build.State = "failed"
			a.Jobs = failedJob
		}, []notePart{{"prod crash-looping", "c-red"}, {Text: "7 restarts"}}, groupProblem},
		{"both envs crashing", func(a *appView) {
			a.Staging, a.Prod = crash(a.Staging), crash(a.Prod)
			a.Overall = "crash"
		}, []notePart{{"staging and prod crash-looping", "c-red"}, {Text: "7 restarts"}}, groupProblem},
		{"stalled deploy", func(a *appView) {
			a.Staging = deploying(a.Staging)
			a.Staging.Stuck, a.Staging.Label = true, "stuck · ImagePullBackOff"
			a.Overall = "deploying"
		}, []notePart{{"staging stuck · ImagePullBackOff", "c-amb"}}, groupProblem},
		{"failed build beats deploying", func(a *appView) {
			a.Build.State = "failed"
			a.Staging = deploying(a.Staging)
			a.Overall = "deploying"
		}, []notePart{{"build failed", "c-red"}}, groupProblem},
		{"argo trouble on a healthy env", func(a *appView) {
			a.Prod.Label, a.Prod.LabelClass = "argo out of sync", "c-amb"
		}, []notePart{{"prod argo out of sync", "c-amb"}}, groupProblem},
		{"deploying to staging", func(a *appView) {
			a.Staging = deploying(a.Staging)
			a.Overall = "deploying"
			a.Jobs = failedJob
		}, []notePart{{"deploying to staging…", "c-blu"}}, groupMoving},
		{"deploying with neither env rolling", func(a *appView) { a.Overall = "deploying" }, []notePart{{"deploying…", "c-blu"}}, groupMoving},
		{"changes beat a failed job", func(a *appView) {
			a.Overall, a.ShowPromote, a.Changes = "drift", true, changes
			a.Jobs = failedJob
		}, []notePart{{Text: "3 changes"}, {"1 unread", "c-amb"}}, groupPromote},
		{"changes with nothing unread", func(a *appView) {
			a.Overall, a.ShowPromote, a.Changes = "drift", true, &changesView{Note: "2 changes"}
		}, []notePart{{Text: "2 changes"}}, groupPromote},
		{"promotable, changes unreadable", func(a *appView) {
			a.Overall, a.ShowPromote, a.Changes = "drift", true, &changesView{Unavailable: true}
		}, nil, groupPromote},
		{"failed job", func(a *appView) { a.Jobs = failedJob }, []notePart{{"1 job failed", "c-red"}}, groupProblem},
		{"two failed jobs", func(a *appView) { a.Jobs = []jobView{{State: "failed"}, {State: "failed"}} }, []notePart{{"2 jobs failed", "c-red"}}, groupProblem},
		{"building", func(a *appView) { a.Build.State = "building" }, []notePart{{"building…", "c-blu"}}, groupMoving},
		{"unknown", func(a *appView) {
			a.Prod.Status, a.Overall = "unknown", "unknown"
		}, []notePart{{"prod unknown", "c-amb"}}, groupProblem},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := inSync("foo")
			tc.edit(&a)
			a.deriveRow()
			if !reflect.DeepEqual(a.Note, tc.wantNote) {
				t.Errorf("note = %+v, want %+v", a.Note, tc.wantNote)
			}
			if a.Group != tc.wantGroup {
				t.Errorf("group = %d, want %d", a.Group, tc.wantGroup)
			}
			if a.Quiet != (tc.wantGroup == groupQuiet) {
				t.Errorf("quiet = %v; only an in-sync healthy row is quiet", a.Quiet)
			}
		})
	}
}

func TestRowAction(t *testing.T) {
	cases := []struct {
		name string
		edit func(*appView)
		want string
	}{
		{"in sync: none", func(a *appView) {}, ""},
		{"promotable", func(a *appView) { a.Overall, a.ShowPromote = "drift", true }, "promote"},
		{"prod crashing with a previous image", func(a *appView) {
			a.Overall, a.Prod.Status, a.Prod.PrevImage = "crash", "crash", "reg/foo:0ld0000"
		}, "rollback"},
		{"prod stuck with a previous image", func(a *appView) {
			a.Overall, a.Prod.Status, a.Prod.Stuck, a.Prod.PrevImage = "deploying", "deploying", true, "reg/foo:0ld0000"
		}, "rollback"},
		{"prod crashing, no previous image", func(a *appView) { a.Overall, a.Prod.Status = "crash", "crash" }, ""},
		{"staging crashing: rollback stays in the expanded row", func(a *appView) {
			a.Overall, a.Staging.Status, a.Staging.PrevImage = "crash", "crash", "reg/foo:0ld0000"
		}, ""},
		{"deploying: none", func(a *appView) { a.Overall, a.Prod.Status = "deploying", "deploying" }, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := inSync("foo")
			tc.edit(&a)
			a.deriveRow()
			if a.Action != tc.want {
				t.Errorf("action = %q, want %q", a.Action, tc.want)
			}
		})
	}
}

// The version column compares commits, not tags: a suffix tagger runs
// "{sha}-staging" and "{sha}-prod" for one build, which is in sync.
func TestRowDivergedByCommit(t *testing.T) {
	env := func(name, tag, sha string) envView { e := okEnv(name, tag); e.SHA = sha; return e }
	cases := []struct {
		name          string
		staging, prod envView
		want          bool
	}{
		{"same sha", env("staging", "abc1234", "abc1234"), env("prod", "abc1234", "abc1234"), false},
		{"suffix tags, same build", env("staging", "8d2f6a4-staging", "8d2f6a4"), env("prod", "8d2f6a4-prod", "8d2f6a4"), false},
		{"suffix tags, different builds", env("staging", "8d2f6a4-staging", "8d2f6a4"), env("prod", "1111111-prod", "1111111"), true},
		{"no sha, different tags", env("staging", "latest", ""), env("prod", "v1", ""), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := inSync("foo")
			a.Staging, a.Prod = tc.staging, tc.prod
			a.deriveRow()
			if a.Diverged != tc.want {
				t.Errorf("diverged = %v, want %v", a.Diverged, tc.want)
			}
		})
	}
}

func TestSortRows(t *testing.T) {
	app := func(name string, group int) appView { return appView{Name: name, Group: group} }
	got := sortRows([]appView{
		app("comms", groupQuiet), app("bifrost", groupMoving), app("identity", groupPromote),
		app("api", groupQuiet), app("zeta", groupProblem), app("haruspex", groupPromote), app("alpha", groupProblem),
	})
	var names []string
	for _, a := range got {
		names = append(names, a.Name)
	}
	want := []string{"alpha", "zeta", "haruspex", "identity", "bifrost", "api", "comms"}
	if !reflect.DeepEqual(names, want) {
		t.Errorf("order = %v, want %v", names, want)
	}
}

// --- the home page, end to end ----------------------------------------------

// A crashing, a promotable, a deploying and an in-sync service, rendered: the
// rows come out in attention order and each shows its own note and action.
func TestHomeRowsOrderedAndAnnotated(t *testing.T) {
	k := &fakeKube{
		imgs: map[string][]string{
			"aaa-staging": {"reg/aaa:abc1234"}, "aaa-prod": {"reg/aaa:abc1234"},
			"drift-staging": {"reg/drift:abc1234"}, "drift-prod": {"reg/drift:def5678"},
			"moving-staging": {"reg/moving:abc1234", "reg/moving:def5678"}, "moving-prod": {"reg/moving:abc1234"},
		},
		pods: map[string][]kube.PodInfo{
			"crash-staging": {{Name: "s", Phase: "Running", Containers: []kube.ContainerInfo{{Image: "reg/crash:abc1234", Ready: true}}}},
			"crash-prod": {{Name: "p", Phase: "Running", Containers: []kube.ContainerInfo{
				{Image: "reg/crash:abc1234", Ready: false, WaitingReason: "CrashLoopBackOff", RestartCount: 7},
			}}},
		},
		rsets: map[string][]kube.ReplicaSetInfo{
			"crash-prod": {{Revision: 2, Image: "reg/crash:abc1234"}, {Revision: 1, Image: "reg/crash:9f9f9f9"}},
		},
	}
	h, sess := newTestHandlers(t, k)
	h.Registry = registry.Registry{"aaa": {}, "crash": {}, "drift": {}, "moving": {}}
	h.Cfg.GitHubOrg = "" // no commit links, so the version cells read plainly
	body := renderHome(t, h, sess)

	order := []string{`data-key="crash"`, `data-key="drift"`, `data-key="moving"`, `data-key="aaa"`}
	last := -1
	for _, key := range order {
		i := strings.Index(body, key)
		if i < last {
			t.Errorf("rows out of order: %s came before the row it should follow (want %v)", key, order)
		}
		last = i
	}

	for _, want := range []string{
		// crash: red note, restarts, and Roll back as the one action.
		`<span class="note"><span class="c-red">prod crash-looping</span> · 7 restarts</span>`,
		`<a href="#modal-rollback-crash" class="btn danger">Roll back</a>`,
		// drift: prod → staging, Promote.
		`<span class="ver"><span class="old">def5678</span><span class="arrow">→</span>abc1234</span>`,
		`<a href="#modal-promote-drift" class="btn">Promote</a>`,
		// deploying: blue note, no action.
		`<span class="c-blu">deploying to staging…</span>`,
		// in sync: one quiet line with a single tag.
		`<details class="row quiet" data-key="aaa">`,
		`<span class="ver">abc1234</span>`,
		`<span class="note">in sync</span>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("home page missing %s", want)
		}
	}
	// At most one action per row: no row shows both, and the in-sync and
	// deploying rows show none.
	for _, key := range []string{"aaa", "moving"} {
		if strings.Contains(body, `href="#modal-promote-`+key+`" class="btn"`) || strings.Contains(body, `href="#modal-rollback-`+key+`" class="btn danger"`) {
			t.Errorf("%s shows a row action it should not", key)
		}
	}
	// Rollback stays reachable from every expanded row whose action isn't it.
	for _, key := range []string{"aaa", "drift", "moving"} {
		if !strings.Contains(body, `<a href="#modal-rollback-`+key+`" class="btn ghost small">Roll back…</a>`) {
			t.Errorf("%s's expanded row has no Roll back…", key)
		}
	}
	if strings.Contains(body, `href="#modal-rollback-crash" class="btn ghost small"`) {
		t.Error("the crash row offers Roll back twice")
	}
	// The expanded row shows what crashed and what it would roll back to.
	if !strings.Contains(body, `CrashLoopBackOff ×7</span> · previous 9f9f9f9`) {
		t.Error("the crash row's detail does not show the previous image")
	}
}

// A failed job is never hidden: the footer counts failing jobs, and the row
// says so when nothing outranks it.
func TestHomeFooterCountsFailedJobs(t *testing.T) {
	k := &fakeKube{
		imgs: map[string][]string{"foo-staging": {"reg/foo:abc1234"}, "foo-prod": {"reg/foo:abc1234"}},
		cronjobs: map[string][]kube.CronJobInfo{
			"foo-prod": {{Name: "nightly", Schedule: "0 3 * * *"}},
		},
		jobs: map[string][]kube.JobInfo{
			"foo-prod": {{Name: "nightly-1", OwnerCron: "nightly", StartTime: time.Now().Add(-time.Hour), Failed: true}},
		},
	}
	h, sess := newTestHandlers(t, k)
	body := renderHome(t, h, sess)
	if !strings.Contains(body, `<a href="/jobs" class="quiet-link">Jobs · <span class="c-red">1 failed</span> →</a>`) {
		t.Error("footer does not count the failed job")
	}
	if !strings.Contains(body, `<span class="c-red">1 job failed</span>`) {
		t.Error("the row does not say its job failed")
	}
	if !strings.Contains(body, `<a href="/jobs?app=foo" class="c-red b">1 job, 1 failed</a>`) {
		t.Error("the expanded row's jobs link does not say what failed")
	}

	// With nothing failing the footer is just the link.
	h, sess = newTestHandlers(t, &fakeKube{imgs: map[string][]string{"foo-staging": {"reg/foo:abc1234"}, "foo-prod": {"reg/foo:abc1234"}}})
	if body := renderHome(t, h, sess); !strings.Contains(body, `<a href="/jobs" class="quiet-link">Jobs →</a>`) {
		t.Error("footer should be a bare Jobs link with nothing failing")
	}
}

// --- routes and chrome ------------------------------------------------------

func TestRedirectHome(t *testing.T) {
	for _, path := range []string{"/apps", "/previews"} {
		rec := httptest.NewRecorder()
		RedirectHome(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/" {
			t.Errorf("%s: %d → %q, want 302 → /", path, rec.Code, rec.Header().Get("Location"))
		}
	}
}

// Without a cookie the page names no theme, so the stylesheet follows
// prefers-color-scheme; with one, the server renders it.
func TestThemeFollowsSystemWithoutCookie(t *testing.T) {
	h, sess := newTestHandlers(t, &fakeKube{})
	render := func(cookie string) string {
		req := authed(t, "GET", "/", "", sess)
		if cookie != "" {
			req.AddCookie(&http.Cookie{Name: "bifrost_theme", Value: cookie})
		}
		rec := httptest.NewRecorder()
		h.Home(rec, req)
		return rec.Body.String()
	}
	if body := render(""); !strings.Contains(body, `<html lang="en">`) {
		t.Error("with no cookie, <html> must carry no data-theme")
	}
	if body := render("dark"); !strings.Contains(body, `<html lang="en" data-theme="dark">`) {
		t.Error("the dark cookie must render data-theme=dark")
	}
	if body := render("light"); !strings.Contains(body, `<html lang="en" data-theme="light">`) {
		t.Error("the light cookie must render data-theme=light, overriding a dark system")
	}
	if body := render("nonsense"); !strings.Contains(body, `<html lang="en">`) {
		t.Error("an unrecognised cookie must fall back to the system theme")
	}
	// The toggle carries both labels; the stylesheet shows the right one.
	if body := render(""); !strings.Contains(body, `<button id="theme-toggle" type="button" class="link-btn"><span class="to-dark">dark</span><span class="to-light">light</span></button>`) {
		t.Error("theme toggle missing its labels")
	}
}

// Jobs and preview pages get a back link instead of tabs; the home page shows
// the plain brand and signs out from its footer.
func TestChromeBackLinkAndSignOut(t *testing.T) {
	h, sess := newTestHandlers(t, &fakeKube{})
	home := renderHome(t, h, sess)
	if !strings.Contains(home, `<span class="brand">Bifrost</span>`) || strings.Contains(home, "← Bifrost") {
		t.Error("home page should show the plain brand")
	}
	if !strings.Contains(home, `<form method="POST" action="/auth/logout"><button type="submit" class="link-btn">Sign out</button></form>`) {
		t.Error("home footer has no Sign out")
	}
	rec := httptest.NewRecorder()
	h.Jobs(rec, authed(t, "GET", "/jobs", "", sess))
	if !strings.Contains(rec.Body.String(), `<a href="/" class="brand">← Bifrost</a>`) {
		t.Error("jobs page has no way back")
	}
	for _, gone := range []string{`class="tabs"`, `href="/apps"`, `href="/previews"`} {
		if strings.Contains(home+rec.Body.String(), gone) {
			t.Errorf("removed navigation %s still rendered", gone)
		}
	}
}
