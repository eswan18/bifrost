package main

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/eswan18/bifrost/internal/previewapi"
)

func TestPrevLs(t *testing.T) {
	f := newFakeBifrost(t, jsonHandler(200, listFixture))
	want, _, _ := execPreview(f, "", "list")
	for _, args := range [][]string{{"preview", "ls"}, {"prev", "list"}, {"prev", "ls"}} {
		var out, errs bytes.Buffer
		code := run(context.Background(), args, strings.NewReader(""), &out, &errs, noCluster, unreachableBuilds, unreachableDigests, unreachableCommits, f.dial())
		if code != 0 || out.String() != want || errs.Len() != 0 {
			t.Errorf("%q: exit %d, stdout %q, stderr %q", args, code, out.String(), errs.String())
		}
	}
}

func TestPreviewOpen(t *testing.T) {
	var launcher string
	switch runtime.GOOS {
	case "darwin":
		launcher = "open"
	case "linux":
		launcher = "xdg-open"
	default:
		t.Skip("test uses a POSIX shell as the desktop opener")
	}
	dir := t.TempDir()
	capture := filepath.Join(dir, "opened")
	t.Setenv("PATH", dir)
	t.Setenv("BIF_TEST_OPENED", capture)
	if err := os.WriteFile(filepath.Join(dir, launcher), []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$BIF_TEST_OPENED\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, json, app, want string
	}{
		{"only app", `{"tag":"demo","apps":["web"],"urls":{"web":"https://web.test/"}}`, "", "https://web.test/"},
		{"multi-app page", `{"tag":"demo","apps":["api","web"],"urls":{"api":"https://api.test/","web":"https://web.test/"}}`, "", "/previews/demo"},
		{"selected app", `{"tag":"demo","apps":["api","web"],"urls":{"api":"https://api.test/","web":"https://web.test/"}}`, "web", "https://web.test/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeBifrost(t, jsonHandler(200, tc.json))
			args := []string{"open", "demo"}
			if tc.app != "" {
				args = append(args, tc.app)
			}
			out, errs, code := execPreview(f, "", args...)
			want := tc.want
			if strings.HasPrefix(want, "/") {
				want = f.srv.URL + want
			}
			opened, err := os.ReadFile(capture)
			if err != nil || code != 0 || errs != "" || out != want+"\n" || string(opened) != out {
				t.Fatalf("exit %d, stdout %q, stderr %q, opened %q (%v), want %q", code, out, errs, opened, err, want)
			}
		})
	}
}

func TestPreviewOpenErrors(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // A valid URL should still be reported if there is no browser.
	for _, tc := range []struct {
		json, app, want string
	}{
		{`{"tag":"demo","phase":"failed"}`, "", "no app URLs"},
		{`{"tag":"demo","apps":["api","web"]}`, "worker", "Available apps: api, web"},
		{`{"tag":"demo","apps":["web"]}`, "web", "no URL for web"},
		{`{"tag":"demo","urls":{"web":"file:///tmp/test"}}`, "", "expected an HTTP or HTTPS URL"},
		{`{"tag":"demo","urls":{"web":"https://web.test/"}}`, "", "Could not open https://web.test/"},
	} {
		f := newFakeBifrost(t, jsonHandler(200, tc.json))
		args := []string{"open", "demo"}
		if tc.app != "" {
			args = append(args, tc.app)
		}
		out, errs, code := execPreview(f, "", args...)
		if code != 1 || out != "" || !strings.Contains(errs, tc.want) {
			t.Errorf("%v: exit %d, stdout %q, stderr %q, want error containing %q", args, code, out, errs, tc.want)
		}
	}
}

func TestRenderPreviewInfo(t *testing.T) {
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.Local)
	rec := &previewapi.Record{
		Tag: "demo", Phase: "failed", Health: "unhealthy", Branch: "feat/demo",
		CreatedAt: now.Add(-50 * time.Hour), ExpiresAt: now.Add(time.Hour), AutoUpdate: true,
		Step: "building api", StepSince: now.Add(-time.Minute), Error: "build failed",
		Apps: []string{"web", "api"}, URLs: map[string]string{"api": "https://api.test", "web": "https://web.test"},
		BuiltImages: map[string]previewapi.BuiltImage{"web": {Commit: "fedcba987654"}},
	}
	var out bytes.Buffer
	renderPreviewInfo(&out, rec, now)
	want := strings.Join([]string{
		"Preview: demo", "Phase: failed", "Step: building api", "Step started: " + rec.StepSince.Format(time.RFC3339),
		"Error: build failed", "Branch: feat/demo", "Health: unhealthy",
		"Created: " + rec.CreatedAt.Format(time.RFC3339) + " (2d2h ago)", "Expires: " + rec.ExpiresAt.Format(time.RFC3339),
		"Auto-update: on", "", "api", "  URL: https://api.test", "", "web", "  URL: https://web.test", "  Built commit: fedcba987654", "",
	}, "\n")
	if out.String() != want {
		t.Errorf("info:\n%s\nwant:\n%s", out.String(), want)
	}
}

func TestPreviewInfoRecords(t *testing.T) {
	for _, tc := range []struct {
		name               string
		status             int
		record, list, want string
		code               int
	}{
		{"namespace", 200, `{"tag":"demo","phase":"ready","createdAt":"2026-12-02T17:42:00Z"}`, "", "Expires: never\nAuto-update: off", 0},
		{"early failure", 200, `{"tag":"demo","phase":"failed","error":"branch missing"}`, "", "Phase: failed\nError: branch missing", 0},
		{"busy before namespace", 404, `{}`, `{"previews":[{"tag":"demo","phase":"busy","busy":true}]}`, "Phase: busy\nOperation in progress: yes", 0},
		{"missing", 404, `{}`, `{"previews":[]}`, "no preview \"demo\"", 1},
		{"server error", 500, `{"error":"read failed"}`, "", "read failed", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeBifrost(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/api/previews/demo":
					jsonHandler(tc.status, tc.record)(w, r)
				case r.URL.Path == "/api/previews" && tc.list != "":
					jsonHandler(200, tc.list)(w, r)
				default:
					t.Errorf("unexpected request %s", r.URL)
					w.WriteHeader(400)
				}
			})
			out, errs, code := execPreview(f, "", "info", "demo")
			if code != tc.code || !strings.Contains(out+errs, tc.want) || strings.Contains(out, "0001-01-01") {
				t.Errorf("exit %d, stdout %q, stderr %q, want %q", code, out, errs, tc.want)
			}
		})
	}
}
