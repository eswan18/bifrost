package auth

import (
	"context"
	"net/http"
)

type ctxKey string

const sessionCtxKey ctxKey = "session"

// RequireAuth returns middleware that ensures the request carries a valid
// session belonging to the allowed account (see Allowed). Anonymous → redirect
// to loginPath. Wrong account → the session cookie is cleared and the browser
// is sent to loginPath too: a session stops being allowed when ALLOWED_SUB or
// ALLOWED_EMAIL changes, and a bare 403 on every page (logout is POST-only)
// would leave no way out. This cannot loop: the callback refuses to mint a
// session for an account that is not allowed, and says why.
//
// A session with no subject was minted before bifrost pinned the account by
// subject, when the email alone decided. Those are not honored: they are sent
// to sign in again, exactly like an anonymous request, and the new session
// carries the subject.
func RequireAuth(sm *SessionManager, allowed Allowed, loginPath string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sess, err := sm.Get(r)
			if err != nil || sess.Sub == "" {
				http.Redirect(w, r, loginPath, http.StatusSeeOther)
				return
			}
			if !allowed.permits(sess) {
				sm.Clear(w)
				http.Redirect(w, r, loginPath, http.StatusSeeOther)
				return
			}
			ctx := context.WithValue(r.Context(), sessionCtxKey, sess)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

func SessionFromContext(ctx context.Context) *Session {
	s, _ := ctx.Value(sessionCtxKey).(*Session)
	return s
}

// WithSessionForTest is exported for use in other packages' tests. Do not
// use in production code paths.
func WithSessionForTest(ctx context.Context, s *Session) context.Context {
	return context.WithValue(ctx, sessionCtxKey, s)
}
