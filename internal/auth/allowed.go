package auth

import "errors"

// Allowed is the one identity account that may use bifrost.
//
// Sub is what pins it. It is the OIDC subject identity puts in its ID tokens:
// the account's user id (auth_users.id), a UUID that never changes and is
// never handed to another account. An email address is neither: identity lets
// a user change theirs, and has open registration in which an unverified
// account can sign in. With an email alone as the gate, the day the operator's
// account stopped holding that address, anyone could register it and walk
// into the prod deploy tool.
//
// Email is still checked, and must be verified at sign-in, as a second
// condition rather than the identifier: the pinned account must also still
// hold the configured address, and have proved it owns it.
//
// Both empty-checks below fail closed. config.Load refuses to start without
// either value, so they cannot be empty in a running server; the checks are
// here so a caller that builds an Allowed some other way cannot open the door
// by leaving a field out.
type Allowed struct {
	Sub   string
	Email string
}

var (
	errNotConfigured   = errors.New("no allowed account configured")
	errEmailUnverified = errors.New("email not verified")
	errWrongAccount    = errors.New("account not allowed")
)

// authorizeLogin decides whether the claims of a verified ID token may start
// a session. emailVerified is a pointer so that a token without the claim is
// told apart from one saying false in the logs; both are refused.
func (a Allowed) authorizeLogin(sub, email string, emailVerified *bool) error {
	if a.Sub == "" || a.Email == "" {
		return errNotConfigured
	}
	if emailVerified == nil || !*emailVerified {
		return errEmailUnverified
	}
	if sub == "" || sub != a.Sub || email != a.Email {
		return errWrongAccount
	}
	return nil
}

// permits reports whether a session belongs to the allowed account. It
// repeats the subject and email comparison on every request, so changing
// ALLOWED_SUB or ALLOWED_EMAIL ends existing sessions instead of waiting out
// their TTL. Verification needs no second look: a session is only ever minted
// after authorizeLogin.
func (a Allowed) permits(s *Session) bool {
	return a.Sub != "" && a.Email != "" &&
		s.Sub == a.Sub && s.Email == a.Email
}
