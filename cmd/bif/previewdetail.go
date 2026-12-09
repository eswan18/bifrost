package main

import (
	"context"
	"fmt"
	"io"
	"net/url"
	osexec "os/exec"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/eswan18/bifrost/internal/previewapi"
)

func previewDetailCmd(ctx context.Context, sub string, args []string, stdout, stderr io.Writer, tty spinEnv, dial func() previewAPI) int {
	usage, maxArgs := previewInfoUsage, 1
	if sub == "open" {
		usage, maxArgs = previewOpenUsage, 2
	}
	if len(args) == 0 || len(args) > maxArgs || slices.ContainsFunc(args, func(s string) bool { return s == "" || strings.HasPrefix(s, "-") }) {
		outln(stdout, usage)
		return 1
	}
	tag := args[0]
	if tag == "." || tag == ".." || strings.Contains(tag, "/") {
		outf(stderr, "Invalid preview tag %q. Use a tag from `bif preview ls`.\n", tag)
		return 1
	}

	spin := newSpinner(stdout, stderr, tty)
	spin.wait("reading preview " + tag)
	api := dial()
	rec, err := readPreviewDetail(ctx, api, tag)
	spin.stop()
	if err != nil {
		outln(stderr, err)
		return 1
	}
	if sub == "info" {
		renderPreviewInfo(stdout, rec, time.Now())
		return 0
	}

	app := ""
	if len(args) == 2 {
		app = args[1]
	}
	target, err := previewOpenTarget(rec, app, api.PageURL(tag))
	if err != nil {
		outln(stderr, err)
		return 1
	}
	if err := openBrowser(ctx, target); err != nil {
		outf(stderr, "Could not open %s: %v\n", target, err)
		return 1
	}
	outln(stdout, target)
	return 0
}

func readPreviewDetail(ctx context.Context, api previewAPI, tag string) (*previewapi.Record, error) {
	rec, err := lookupPreview(ctx, api, tag)
	if rec != nil || err != nil {
		return rec, err
	}
	// A tag claimed before namespace creation or during teardown can appear
	// in ls while the single-record endpoint still returns 404.
	records, err := api.List(ctx)
	if err != nil {
		return nil, err
	}
	for i := range records {
		if records[i].Tag == tag {
			return &records[i], nil
		}
	}
	return nil, fmt.Errorf("no preview %q. Use `bif preview ls` to see available tags", tag)
}

func previewApps(rec *previewapi.Record) []string {
	apps := slices.Clone(rec.Apps)
	for app := range rec.URLs {
		apps = append(apps, app)
	}
	slices.Sort(apps)
	return slices.Compact(apps)
}

func previewOpenTarget(rec *previewapi.Record, app, pageURL string) (string, error) {
	apps := previewApps(rec)
	if len(apps) == 0 {
		return "", fmt.Errorf("preview %s has no app URLs. See `bif preview info %s` for its status", rec.Tag, rec.Tag)
	}
	if app == "" {
		if len(apps) > 1 {
			return pageURL, nil
		}
		app = apps[0]
	}
	if !slices.Contains(apps, app) {
		return "", fmt.Errorf("unknown app %q for preview %s. Available apps: %s", app, rec.Tag, strings.Join(apps, ", "))
	}
	if target := rec.URLs[app]; target != "" {
		return target, nil
	}
	return "", fmt.Errorf("preview %s has no URL for %s yet", rec.Tag, app)
}

func openBrowser(ctx context.Context, target string) error {
	u, err := url.Parse(target)
	if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return fmt.Errorf("expected an HTTP or HTTPS URL")
	}
	switch runtime.GOOS {
	case "darwin":
		return osexec.CommandContext(ctx, "open", target).Run()
	case "windows":
		return osexec.CommandContext(ctx, "rundll32", "url.dll,FileProtocolHandler", target).Run()
	default:
		return osexec.CommandContext(ctx, "xdg-open", target).Run()
	}
}

func renderPreviewInfo(w io.Writer, rec *previewapi.Record, now time.Time) {
	outf(w, "Preview: %s\nPhase: %s\n", rec.Tag, orDash(rec.Phase))
	if rec.Busy {
		outln(w, "Operation in progress: yes")
	}
	if rec.Step != "" {
		outf(w, "Step: %s\n", rec.Step)
		if !rec.StepSince.IsZero() {
			outf(w, "Step started: %s\n", rec.StepSince.Local().Format(time.RFC3339))
		}
	}
	if rec.Error != "" {
		outf(w, "Error: %s\n", rec.Error)
	}
	outf(w, "Branch: %s\nHealth: %s\n", orDash(rec.Branch), orDash(rec.Health))
	// A busy tag or an early failure may have no namespace and hence no
	// creation time, expiry policy or auto-update setting to report.
	if !rec.CreatedAt.IsZero() {
		outf(w, "Created: %s (%s ago)\n", rec.CreatedAt.Local().Format(time.RFC3339), formatPreviewDuration(now.Sub(rec.CreatedAt)))
		expiry := "never"
		if !rec.ExpiresAt.IsZero() {
			expiry = rec.ExpiresAt.Local().Format(time.RFC3339)
		}
		auto := "off"
		if rec.AutoUpdate {
			auto = "on"
		}
		outf(w, "Expires: %s\nAuto-update: %s\n", expiry, auto)
	}
	for _, app := range previewApps(rec) {
		outf(w, "\n%s\n  URL: %s\n", app, orDash(rec.URLs[app]))
		if image, ok := rec.BuiltImages[app]; ok && image.Commit != "" {
			outf(w, "  Built commit: %s\n", image.Commit)
		}
	}
}
