package auth

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

const (
	testSub      = "11111111-2222-4333-8444-555555555555"
	otherSub     = "99999999-8888-4777-8666-555555555555"
	testEmail    = "me@example.com"
	testLoginURL = "/auth/login"
)

var testAllowed = Allowed{Sub: testSub, Email: testEmail}

func testSessionManager() *SessionManager {
	return NewSessionManager([]byte("12345678901234567890123456789012"), time.Hour)
}

// mintSession mints a real signed session cookie for sub/email.
func mintSession(t *testing.T, sm *SessionManager, sub, email string) *http.Cookie {
	t.Helper()
	rec := httptest.NewRecorder()
	sm.Set(rec, sub, email)
	return rec.Result().Cookies()[0]
}

// serveWithCookie runs RequireAuth(allowed) over one request carrying cookie
// (nil for none) and reports the response and whether the handler ran.
func serveWithCookie(t *testing.T, sm *SessionManager, allowed Allowed, cookie *http.Cookie) (*httptest.ResponseRecorder, bool) {
	t.Helper()
	called := false
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/", nil)
	if cookie != nil {
		req.AddCookie(cookie)
	}
	RequireAuth(sm, allowed, testLoginURL)(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { called = true }),
	).ServeHTTP(rec, req)
	return rec, called
}

func TestRequireAuthRedirectsWhenAnonymous(t *testing.T) {
	rec, called := serveWithCookie(t, testSessionManager(), testAllowed, nil)
	if called {
		t.Fatal("handler should not be called")
	}
	if rec.Code != http.StatusSeeOther {
		t.Errorf("status = %d", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != testLoginURL {
		t.Errorf("Location = %q", loc)
	}
}

func TestRequireAuthRejectsWrongEmail(t *testing.T) {
	sm := testSessionManager()
	rec, called := serveWithCookie(t, sm, testAllowed, mintSession(t, sm, testSub, "intruder@example.com"))
	if called {
		t.Fatal("handler should not be called")
	}
	assertClearedToLogin(t, rec)
}

// A session that is no longer allowed is cleared and sent to sign in, not
// left on a 403 page with no way out.
func assertClearedToLogin(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != testLoginURL {
		t.Fatalf("got %d to %q, want 303 to %s", rec.Code, rec.Header().Get("Location"), testLoginURL)
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookie && c.MaxAge < 0 {
			return
		}
	}
	t.Error("session cookie was not cleared")
}

// The case subject pinning exists for: a session carrying the allowed email
// but belonging to some other account.
func TestRequireAuthRejectsRightEmailWrongSub(t *testing.T) {
	sm := testSessionManager()
	rec, called := serveWithCookie(t, sm, testAllowed, mintSession(t, sm, otherSub, testEmail))
	if called {
		t.Fatal("handler should not be called")
	}
	assertClearedToLogin(t, rec)
}

func TestRequireAuthAllowsRightSubAndEmail(t *testing.T) {
	sm := testSessionManager()
	_, called := serveWithCookie(t, sm, testAllowed, mintSession(t, sm, testSub, testEmail))
	if !called {
		t.Fatal("handler was not called")
	}
}

// A session minted before subject pinning has no "sub". It is validly signed
// and carries the allowed email, and must still not be honored: the browser
// is sent to sign in again, which mints a session with the subject in it.
func TestRequireAuthSendsPreSubjectSessionToLogin(t *testing.T) {
	sm := testSessionManager()
	payload, _ := json.Marshal(map[string]any{
		"email": testEmail, "iat": time.Now(), "sid": "legacy",
	})
	legacy := &http.Cookie{Name: sessionCookie, Value: encode(payload) + "." + sign(sm.key, payload)}
	probe := httptest.NewRequest("GET", "/", nil)
	probe.AddCookie(legacy)
	if _, err := sm.Get(probe); err != nil {
		t.Fatalf("legacy cookie should still verify as a session: %v", err)
	}

	rec, called := serveWithCookie(t, sm, testAllowed, legacy)
	if called {
		t.Fatal("a session without a subject must not reach the handler")
	}
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != testLoginURL {
		t.Errorf("got %d to %q, want 303 to %s", rec.Code, rec.Header().Get("Location"), testLoginURL)
	}
}

// Fail closed: with no allowed subject configured, no session gets in, not
// even one for the allowed email or one whose sub is equally empty.
func TestRequireAuthFailsClosedWithoutAllowedSub(t *testing.T) {
	sm := testSessionManager()
	unset := Allowed{Email: testEmail}
	for name, cookie := range map[string]*http.Cookie{
		"session with a sub":      mintSession(t, sm, testSub, testEmail),
		"session with no sub":     mintSession(t, sm, "", testEmail),
		"session for another sub": mintSession(t, sm, otherSub, testEmail),
		"anonymous":               nil,
	} {
		t.Run(name, func(t *testing.T) {
			rec, called := serveWithCookie(t, sm, unset, cookie)
			if called {
				t.Fatal("handler must not run when no allowed sub is configured")
			}
			if rec.Code != http.StatusForbidden && rec.Code != http.StatusSeeOther {
				t.Errorf("status = %d, want 403 or a login redirect", rec.Code)
			}
		})
	}
}
