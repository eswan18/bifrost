# Web interface redesign

Approved by Ethan on 2026-12-05 from the mock beside this file
(`2026-12-05-web-redesign-mock.html` — open it in a browser; it has a theme
toggle and a desktop/phone width switch). **The mock is the visual spec.** Where
this document and the mock disagree about how something looks, the mock wins;
where they disagree about behaviour, this document wins.

## Why

The current UI is noisy and does not feel minimal. The work it exists for is
three things: see staging versus prod, promote, and spin up preview
environments. Those are currently spread over four tabs, with an Overview that
restates the other three in front of them. Everything else is fine to keep but
must stop competing with those three.

## Goals

- One home page that answers "what differs between staging and prod, and what
  previews exist", with Promote and New preview one tap away.
- Quiet by default: an in-sync, healthy app is one muted line. Information
  appears on a row only when it is abnormal or asked for.
- Works well on a phone (the main use is promoting from one) and is comfortable
  at night in the dark theme.
- Less markup: one responsive layout per section, not a desktop copy and a
  mobile copy.

## Non-goals

- No change to what promote, rollback, preview create or teardown *do*, to
  their endpoints, CSRF handling, or JSON shapes. `bif` and the preview API are
  untouched.
- No build step, no JS framework, no new dependencies. Still server-rendered
  `html/template` plus one hand-written stylesheet and the inline script.
- No new features.

## Anti-goals

- Hiding a problem. Quiet rows are for healthy apps; a crash, a failed build, a
  failed job, a stalled deploy or a failed preview must be visible on the home
  page without expanding anything.
- Losing a safety property the current UI has: the promote confirm with its
  `expected_sha`, the unread-PR list and `unread_pr` inputs, rollback's
  `expected_current_sha`, text-only rendering of preview errors, the refresh
  pausing while a modal is open or a mutation is in flight.

## Approaches considered

1. **One page built around the two jobs** — chosen. Deploys and Previews as two
   sections of the home page; Overview removed; Jobs demoted to a link.
2. Two tabs, Deploys and Previews. Better only with many previews at once,
   which is not the case; it puts one of the three core actions a tap away.
3. Keep four tabs and strip decoration. Cheapest, but the core workflow stays
   behind Overview, which is the actual complaint.

## The design

### Pages

| Route | After |
| --- | --- |
| `GET /` | The home page: Deploys, then Previews, then a footer. |
| `GET /apps`, `GET /previews` | Redirect to `/` (302). Bookmarks and old flash redirects keep working. |
| `GET /jobs` | Kept, restyled only. Reached from the home footer and from an expanded app row. Has a "← Bifrost" link back instead of tabs. |
| `GET /previews/{tag}` | Kept, restyled to match. Same back link. |
| `GET /partial/*` | One fragment per surviving page. Remove the fragments for removed pages. |

The tab bar, the Overview page, its view model and its fragment are deleted,
along with the intro paragraph, fleet counts, the running/failed/next-runs
columns and the tab counters. Delete the code that only fed them.

### Header

Brand left; right: "refreshed Ns ago" (turns red and says stale, as now) and a
small text theme toggle. Sign out moves to the footer.

**Theme.** Keep the toggle and the `bifrost_theme` cookie. New: with no cookie,
follow `prefers-color-scheme` instead of defaulting to light, and do it without
a flash of the wrong theme (CSS media query for the no-cookie case, the
server-rendered attribute when the cookie is set). The dark palette is the
mock's, which is slightly dimmer than today's.

### Deploys

One row per registry service. Columns on desktop: name, version, note, action.
On a phone the row stacks as in the mock.

- **Version**: `prod → staging` when the tags differ, a single tag when they
  match. Tags stay commit links where a commit URL is known.
- **Note**, by priority: crash/unhealthy (red) › failed build (red) ›
  deploying (blue) › "N changes · M unread" (unread in amber) › failed job
  (red, "1 job failed") › "in sync". Reuse the existing state derivation in
  `fleet.go`; this is a new presentation of it, not new logic.
- **Action**: at most one button. `Promote` when promotable. `Roll back` (red
  outline) when prod is unhealthy and a previous image is known. Otherwise
  nothing.
- **Order**: rows needing attention first (unhealthy, then promotable, then
  deploying), then in-sync rows; alphabetical within each group. In-sync healthy
  rows take the muted "quiet" style.
- **Expand**: clicking a row opens its detail — staging and prod (tag, health,
  open-app link), latest build, jobs summary linking to `/jobs?app=…`, a
  `Roll back…` button, and the repo link. Rollback is always reachable here.
  Expanded rows must survive the background refresh, as the checkbox toggles do
  today.

Promote and rollback keep their confirm dialogs, restyled as in the mock, with
all existing content: the tag diff, unread PRs first, the summary/truncation
notes, the all-commits disclosure, the staging image-updater caveat on
rollback.

### Previews

Section header with a `New preview` button. One row per preview: tag (links to
the detail page), a note (`phase · step · age · expiry · auto-updates`, error in
red and text-only), app links, and a real `Tear down` button for teardownable
rows. Its own grid — the "no new CSS, reuse the jobs grid" rule and the
workarounds it forced (✕ inside the name cell, expiry folded into age) go away,
and so do the comments explaining them.

Empty state: one muted line. If previews are not configured on this bifrost,
show one muted line saying so and no button.

The home page now lists previews on every render and refresh, which the old
code avoided for the sake of a tab badge. That is one namespace list; accept
it, but a failure to list previews must degrade to a one-line error in that
section, never fail the page or hide Deploys.

Create and teardown dialogs keep their fields and behaviour, restyled with
proper form controls as in the mock.

### Footer

`Jobs →` on the left, with a red "N failed" when any job is failing; `Sign
out` on the right.

### Login and error pages

Restyle to match; no structural change.

## Constraints

- Templates are parsed per file as children of `base.html`
  (`LoadTemplates`); the previews list now has to render inside the home page,
  so the shared preview blocks need a home that both the home page and the
  detail page can reach. Builder's choice how.
- Comments in the templates should shrink a lot. Keep the ones that state a
  real invariant (escaping, CSRF conventions, refresh pausing); drop the ones
  that narrate layout workarounds that no longer exist.
- Tests in `internal/web` assert on rendered HTML. Update them to the new
  markup; do not delete an assertion that pins behaviour (escaping, which
  controls appear when, hidden inputs) — re-express it.
- `cssVersion` cache-busting stays.

## Left to the builder

Class names, the exact grid, how expanded state is preserved, how the code that
fed Overview is unwound, and test structure.

## Review

Ethan reviews before merge: a PR, plus desktop and phone screenshots in both
themes taken from a local run against the real cluster (`.claude/skills/verify`).
