package auth

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

const (
	testIssuer   = "https://idp.example"
	testClientID = "bifrost"
	testNonce    = "test-nonce"
	testState    = "test-state"
)

// signRS256 builds a compact JWS over claims, by hand, so the test needs no
// JOSE dependency beyond what go-oidc already verifies with.
func signRS256(t *testing.T, key *rsa.PrivateKey, claims map[string]any) string {
	t.Helper()
	header, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT"})
	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	input := encode(header) + "." + encode(payload)
	digest := sha256.Sum256([]byte(input))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	return input + "." + encode(sig)
}

// idClaims is a valid ID token's claims for sub/email. emailVerified nil
// leaves the claim out entirely.
func idClaims(sub, email string, emailVerified *bool) map[string]any {
	now := time.Now()
	c := map[string]any{
		"iss":   testIssuer,
		"aud":   testClientID,
		"sub":   sub,
		"iat":   now.Unix(),
		"exp":   now.Add(5 * time.Minute).Unix(),
		"nonce": testNonce,
		"email": email,
	}
	if emailVerified != nil {
		c["email_verified"] = *emailVerified
	}
	return c
}

func boolPtr(b bool) *bool { return &b }

// runCallback drives Handlers.Callback through a real token exchange against
// a fake IdP that returns an ID token with claims, signed by a key the
// verifier trusts. It returns the response.
func runCallback(t *testing.T, allowed Allowed, claims map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	idToken := signRS256(t, key, claims)
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "at", "token_type": "Bearer", "expires_in": 3600,
			"id_token": idToken,
		})
	}))
	t.Cleanup(tokenSrv.Close)

	h := &Handlers{
		OIDC: &OIDC{
			Verifier: oidc.NewVerifier(testIssuer,
				&oidc.StaticKeySet{PublicKeys: []crypto.PublicKey{&key.PublicKey}},
				&oidc.Config{ClientID: testClientID}),
			OAuth2: &oauth2.Config{
				ClientID:    testClientID,
				RedirectURL: "https://bifrost.example/auth/callback",
				Endpoint:    oauth2.Endpoint{AuthURL: testIssuer + "/authorize", TokenURL: tokenSrv.URL},
			},
		},
		Session: testSessionManager(),
		Allowed: allowed,
	}
	req := httptest.NewRequest(http.MethodGet, "/auth/callback?code=c&state="+testState, nil)
	req.AddCookie(&http.Cookie{Name: stateCookie, Value: testState})
	req.AddCookie(&http.Cookie{Name: nonceCookie, Value: testNonce})
	req.AddCookie(&http.Cookie{Name: verifierCookie, Value: "v"})
	rec := httptest.NewRecorder()
	h.Callback(rec, req)
	return rec
}

func sessionSet(rec *httptest.ResponseRecorder) *http.Cookie {
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookie && c.Value != "" {
			return c
		}
	}
	return nil
}

// assertRefused checks a callback refused sign-in with a 403 and minted no
// session.
func assertRefused(t *testing.T, rec *httptest.ResponseRecorder, wantInBody string) {
	t.Helper()
	if rec.Code != http.StatusForbidden {
		t.Errorf("status = %d, want 403 (body %q)", rec.Code, rec.Body.String())
	}
	if c := sessionSet(rec); c != nil {
		t.Errorf("a refused sign-in set a session cookie")
	}
	if !strings.Contains(rec.Body.String(), wantInBody) {
		t.Errorf("body = %q, want it to contain %q", rec.Body.String(), wantInBody)
	}
}

func TestCallbackAllowsRightSubWithVerifiedEmail(t *testing.T) {
	rec := runCallback(t, testAllowed, idClaims(testSub, testEmail, boolPtr(true)))

	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/" {
		t.Fatalf("got %d to %q, want 303 to / (body %q)", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	c := sessionSet(rec)
	if c == nil {
		t.Fatal("no session cookie set")
	}
	// The minted session must carry the subject and pass RequireAuth.
	sm := testSessionManager()
	_, called := serveWithCookie(t, sm, testAllowed, c)
	if !called {
		t.Error("the session the callback minted was not accepted by RequireAuth")
	}
}

func TestCallbackRejectsUnverifiedEmail(t *testing.T) {
	rec := runCallback(t, testAllowed, idClaims(testSub, testEmail, boolPtr(false)))
	assertRefused(t, rec, "not verified")
}

// identity omits email_verified when it has nothing to say; absent is not
// verified.
func TestCallbackRejectsMissingEmailVerified(t *testing.T) {
	rec := runCallback(t, testAllowed, idClaims(testSub, testEmail, nil))
	assertRefused(t, rec, "not verified")
}

// The attack this change closes: someone else's account, holding (and even
// having verified) the allowed address.
func TestCallbackRejectsRightEmailWrongSub(t *testing.T) {
	rec := runCallback(t, testAllowed, idClaims(otherSub, testEmail, boolPtr(true)))
	assertRefused(t, rec, "not allowed")
}

// The email check is kept alongside the subject: the pinned account must
// still hold the configured address.
func TestCallbackRejectsRightSubWrongEmail(t *testing.T) {
	rec := runCallback(t, testAllowed, idClaims(testSub, "other@example.com", boolPtr(true)))
	assertRefused(t, rec, "not allowed")
}

// Fail closed: with no allowed subject configured, even a token that is
// right in every other way is refused.
func TestCallbackFailsClosedWithoutAllowedSub(t *testing.T) {
	rec := runCallback(t, Allowed{Email: testEmail}, idClaims(testSub, testEmail, boolPtr(true)))
	assertRefused(t, rec, "no allowed account configured")
}
