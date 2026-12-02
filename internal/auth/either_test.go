package auth

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestRequireSessionOrBearer(t *testing.T) {
	sm := NewSessionManager([]byte(strings.Repeat("k", 32)), 12*time.Hour)
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if SessionFromContext(r.Context()) != nil {
			w.Header().Set("X-Had-Session", "yes")
		}
		w.WriteHeader(http.StatusNoContent)
	})
	handler := RequireSessionOrBearer(sm, testAllowed, "/auth/login", "s3cret")(next)

	t.Run("valid bearer passes with no session", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/api/previews", nil)
		req.Header.Set("Authorization", "Bearer s3cret")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("status = %d, want 204", rec.Code)
		}
		if rec.Header().Get("X-Had-Session") != "" {
			t.Error("bearer request must carry no session in context")
		}
	})

	t.Run("bad bearer 401s and never redirects", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/api/previews", nil)
		req.Header.Set("Authorization", "Bearer wrong")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", rec.Code)
		}
		if got := rec.Header().Get("WWW-Authenticate"); got != "Bearer" {
			t.Errorf("WWW-Authenticate = %q, want Bearer", got)
		}
	})

	t.Run("no auth header falls through to session redirect", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/api/previews", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("status = %d, want 303 login redirect", rec.Code)
		}
		if loc := rec.Header().Get("Location"); loc != "/auth/login" {
			t.Errorf("Location = %q", loc)
		}
	})

	// Without a bearer header the session path decides, with the same
	// account checks as RequireAuth: only the allowed sub gets through.
	for name, tc := range map[string]struct {
		sub, header string
		pass        bool
	}{
		"allowed session passes":                  {sub: testSub, pass: true},
		"wrong-sub session is refused":            {sub: otherSub},
		"wrong-sub session with lowercase bearer": {sub: otherSub, header: "bearer s3cret"},
		"wrong-sub session with a Basic header":   {sub: otherSub, header: "Basic czNjcmV0"},
	} {
		t.Run(name, func(t *testing.T) {
			req := httptest.NewRequest("GET", "/api/previews", nil)
			req.AddCookie(mintSession(t, sm, tc.sub, testEmail))
			if tc.header != "" {
				req.Header.Set("Authorization", tc.header)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if tc.pass != (rec.Code == http.StatusNoContent) {
				t.Fatalf("status = %d, pass = %v", rec.Code, tc.pass)
			}
		})
	}

	t.Run("empty configured token rejects bearer attempts", func(t *testing.T) {
		h := RequireSessionOrBearer(sm, testAllowed, "/auth/login", "")(next)
		req := httptest.NewRequest("GET", "/api/previews", nil)
		req.Header.Set("Authorization", "Bearer anything")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", rec.Code)
		}
	})
}
