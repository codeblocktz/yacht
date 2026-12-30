package web

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/mail"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/a-h/templ"
	"github.com/go-chi/chi/v5"

	"github.com/codeblocktz/yacht/internal/account"
	"github.com/codeblocktz/yacht/internal/disposable"
	"github.com/codeblocktz/yacht/internal/notify"
	"github.com/codeblocktz/yacht/internal/turnstile"
)

// SessionCookie is the name of the cookie carrying a session token.
//
// It matches account.DefaultCookieName because the session provider resolves
// requests by reading a cookie of that name: a mismatch would write a cookie
// nothing reads.
const SessionCookie = "yacht_session"

// requestIsTLS reports whether the request reached us over TLS.
//
// X-Forwarded-Proto is honoured because the common deployment terminates TLS
// at a reverse proxy and forwards plain HTTP. Reading only r.TLS would drop
// the Secure flag on exactly the installs that have a certificate.
func requestIsTLS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	return strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

// setSessionCookie writes the session cookie.
//
// Secure is conditional on purpose. Setting it unconditionally makes the
// browser drop the cookie on a plain-HTTP install, so sign-in appears to
// succeed and then does nothing, with nothing on screen explaining why.
//
// SameSite=Lax is the CSRF defence, which is why no form in this codebase
// carries a token: a cross-site POST does not get the cookie attached.
func setSessionCookie(w http.ResponseWriter, r *http.Request, raw string, ttl time.Duration) {
	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookie,
		Value:    raw,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   requestIsTLS(r),
		MaxAge:   int(ttl.Seconds()),
	})
}

// clearSessionCookie expires the session cookie.
//
// The attributes repeat those of setSessionCookie because a browser only
// replaces a cookie whose name, path and domain match: clearing with a
// different Path would leave the live cookie in place and sign-out would do
// nothing.
func clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name: SessionCookie, Value: "", Path: "/",
		HttpOnly: true, SameSite: http.SameSiteLaxMode,
		Secure: requestIsTLS(r), MaxAge: -1,
	})
}

// signInFloor is the minimum time a sign-in POST takes.
//
// Issuing a link for a registered address does an extra INSERT that an
// unregistered address does not, which is measurable — a 3.5x difference was
// demonstrated against this code. Padding to a floor removes the signal
// without pretending the two paths do equal work.
//
// The floor is above the slow path, so the pad is always a wait rather than a
// race the fast path can lose.
const signInFloor = 250 * time.Millisecond

// Attempts allowed in a window, per address and per client.
//
// The floor already makes a single attempt cost 250ms; these are what stop an
// enumeration run from simply being made in parallel. The per-address limit is
// the tighter one because it is the one an enumerator cannot avoid — every
// address they want to test needs its own attempt.
const (
	signInAttemptsPerAddress = 5
	signInAttemptsPerIP      = 20
	signInWindow             = 15 * time.Minute
)

// withFloor runs fn and does not return until d has elapsed.
func withFloor(d time.Duration, fn func()) {
	start := time.Now()
	fn()
	if rest := d - time.Since(start); rest > 0 {
		time.Sleep(rest)
	}
}

// signInPage serves the form. It sits outside the authenticated group: someone
// with no session is exactly who needs it.
// signInPage is the sign-in form, with ?email= put in the link form: a
// product's website can take an address and hand the person here to finish,
// one press from a link in their inbox. Only an address is put back; anything
// else in the parameter is dropped.
func (s *Server) signInPage(w http.ResponseWriter, r *http.Request) {
	var d SignInData
	if email, err := parseEmail(r.URL.Query().Get("email")); err == nil {
		d.Email = email
	}
	s.renderSignIn(w, r, http.StatusOK, s.signInForm(d))
}

// signInRequest mails a link to the address, if it belongs to anyone.
//
// The visitor is answered identically either way — same page, same status, and,
// through the floor, near enough the same time. Everything that differs between
// a registered and an unregistered address happens inside the floor and is
// visible only in the mailbox of whoever owns the address.
func (s *Server) signInRequest(w http.ResponseWriter, r *http.Request) {
	s.requestLink(w, r, "/sign-in", func(status int, email, msg string) {
		s.renderSignIn(w, r, status, s.signInForm(SignInData{Email: email, Error: msg}))
	})
}

// requestLink is what both link forms do, the sign-in page's and the sign-up
// page's: check the address, count the attempt, check the bot check, refuse a
// throwaway mailbox, and mail inside the floor. One path, so the two pages
// cannot drift apart on any of those — and so the sign-up page answers an
// address that already has an account exactly as it answers a new one, the
// sign-in link going to the first and the sign-up link to the second.
//
// refuse draws the page the form was on with its error; back is where Check
// your mail offers to start again.
func (s *Server) requestLink(
	w http.ResponseWriter, r *http.Request, back string, refuse func(status int, email, msg string),
) {
	email, err := parseEmail(r.FormValue("email"))
	if err != nil {
		// Answered without the floor on purpose: malformed input is a mistake
		// the visitor can already see, not a fact about who has an account.
		refuse(http.StatusUnprocessableEntity, r.FormValue("email"), err.Error())
		return
	}

	// Both counters are asked, not short-circuited, so an address already over
	// its limit still counts against the client that keeps trying it.
	// Lowercased for the counter because the lookup is case-insensitive: without
	// it, alternating the capitalisation of one address buys an unlimited budget.
	addressOK := s.signInLimit.allow("address:"+strings.ToLower(email), signInAttemptsPerAddress)
	clientOK := s.signInLimit.allow("client:"+clientIP(r), signInAttemptsPerIP)
	if !addressOK || !clientOK {
		// Refusal depends on the attempt count and never on whether the address
		// exists, so saying so plainly leaks nothing.
		refuse(http.StatusTooManyRequests, email, "Too many attempts. Try again in a few minutes.")
		return
	}

	// After the counters, so a bot spinning on the form spends its budget
	// rather than one siteverify call per attempt.
	if err := s.turnstile.VerifyRequest(r, clientIP(r)); err != nil {
		s.log.Info("link form refused by the bot check", slog.String("reason", err.Error()))
		refuse(http.StatusForbidden, email, turnstile.Message(err))
		return
	}

	// A throwaway mailbox is refused an account while sign-up is open. Said
	// on the page rather than in a mail nobody will read, which tells the
	// visitor only what anybody can look up: that the domain hands out
	// throwaway addresses. Nothing about whether the address has an account.
	if s.openSignup && disposable.Address(email) {
		refuse(http.StatusUnprocessableEntity, email, errDisposableAddress.Error())
		return
	}

	withFloor(signInFloor, func() { s.mailSignInLink(r.Context(), email) })

	s.renderSignedOut(w, r, http.StatusOK, "Check your mail", CheckMail(s.openSignup, back))
}

// signUpPage is the page somebody new starts on, while sign-up is open: an
// address and one button. ?email= is put back, as on the sign-in page, so the
// website can hand an address over. Closed, it sends them where an install
// says accounts are asked for — its request-access page, or the sign-in page
// that says accounts are by invitation.
func (s *Server) signUpPage(w http.ResponseWriter, r *http.Request) {
	var d SignUpData
	if email, err := parseEmail(r.URL.Query().Get("email")); err == nil {
		d.Email = email
	}
	if !s.openSignup {
		s.signUpClosed(w, r, d.Email)
		return
	}
	s.renderAuth(w, r, http.StatusOK, "Sign up", s.signUpForm(d))
}

// signUpRequest mails the address a link: the sign-up link if nobody holds
// it, the sign-in link if somebody does. The page says "Check your mail"
// either way, so this form says no more about who has an account than the
// sign-in page's does.
func (s *Server) signUpRequest(w http.ResponseWriter, r *http.Request) {
	if !s.openSignup {
		s.signUpClosed(w, r, "")
		return
	}
	s.requestLink(w, r, "/sign-up", func(status int, email, msg string) {
		s.renderAuth(w, r, status, "Sign up", s.signUpForm(SignUpData{Email: email, Error: msg}))
	})
}

// signUpClosed answers /sign-up on an install whose accounts are by
// invitation: to the request-access page with the address, when there is
// one, and to the sign-in page otherwise.
func (s *Server) signUpClosed(w http.ResponseWriter, r *http.Request, email string) {
	to := "/sign-in"
	if s.requestAccess != "" {
		to = s.requestAccess
	}
	if email != "" {
		if u, err := url.Parse(to); err == nil {
			q := u.Query()
			q.Set("email", email)
			u.RawQuery = q.Encode()
			to = u.String()
		}
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}

// mailSignInLink issues a link and delivers it, or does neither.
//
// Every failure here is swallowed into the log. The caller renders the same
// page regardless: a lookup error or a refused relay that changed the response
// would be an oracle in its own right, answering "is this address registered?"
// with "the server behaved differently".
func (s *Server) mailSignInLink(ctx context.Context, email string) {
	// A fresh install has nobody, and a link is only issued to somebody — so
	// without this the first person can never get in. Creating the account is
	// confined to the one configured address, and only while it has none: after
	// that this does nothing and the address is ordinary.
	s.bootstrapAccount(ctx, email)

	raw, user, existed, err := s.accounts.IssueMagicLink(ctx, email, s.magicTTL)
	if err != nil {
		s.log.Error("issue sign-in link", slog.String("error", err.Error()))
		return
	}
	if !existed {
		if s.openSignup {
			s.mailSignupLink(ctx, email)
		} else {
			s.mailStranger(ctx, email)
		}
		return
	}

	// Built from the configured base URL, never from the Host header: a link
	// built from a header is a link an attacker can point at their own server
	// and have Yacht mail to a real person.
	link := s.baseURL + "/auth/" + raw

	if err := s.mailer.Send(ctx, notify.Message{
		To:       user.Email,
		Subject:  "Your " + s.wakerBrand + " sign-in link",
		TextBody: signInBody(s.wakerBrand, s.baseHost(), link, s.magicTTL),
		Action:   &notify.Action{Label: "Sign in to " + s.wakerBrand, URL: link},
		Reason:   signInReason(s.baseHost()),
	}); err != nil {
		s.log.Error("send sign-in link",
			slog.String("to", user.Email), slog.String("error", err.Error()))
	}
}

// strangerMailEvery is how often an address with no account is told how to
// get one while sign-up is closed. The form is open to anybody, so without it
// the form is a way to have this install mail a stranger without end.
const strangerMailEvery = 10 * time.Minute

// mailStranger tells an address nobody holds, while sign-up is closed, that
// it has no account and how to get one: otherwise a new customer who asks for
// a link is told to check their mail and nothing ever comes. Inside the same
// floor as a sign-in link, and at most once per strangerMailEvery, so neither
// the page nor its timing says which mail was sent; only the mailbox does.
func (s *Server) mailStranger(ctx context.Context, email string) {
	if !s.strangerLimit.allow(strings.ToLower(email), 1) {
		return
	}
	if err := s.mailer.Send(ctx, notify.Message{
		To:       email,
		Subject:  "Your " + s.wakerBrand + " sign-in",
		TextBody: strangerBody(s.wakerBrand, s.baseHost(), s.requestAccess),
		Reason:   signInReason(s.baseHost()),
		// Somebody new, told how to get in: the product's introduction.
		Introduces: true,
	}); err != nil {
		s.log.Error("send no-account notice",
			slog.String("to", email), slog.String("error", err.Error()))
	}
}

// mailSignupLink mails an address nobody holds a link that creates its
// account. Open sign-up only, and inside the same floor as a sign-in link: both
// do one insert and send one mail, so the two paths cost the same, and which
// mail arrives is visible only to whoever reads the mailbox.
func (s *Server) mailSignupLink(ctx context.Context, email string) {
	raw, err := s.accounts.IssueSignupLink(ctx, email, s.magicTTL)
	if err != nil {
		s.log.Error("issue sign-up link", slog.String("error", err.Error()))
		return
	}
	link := s.baseURL + "/sign-up/" + raw
	if err := s.mailer.Send(ctx, notify.Message{
		To:         email,
		Subject:    "Create your " + s.wakerBrand + " account",
		TextBody:   signUpBody(s.wakerBrand, s.baseHost(), link, s.magicTTL),
		Action:     &notify.Action{Label: "Create your " + s.wakerBrand + " account", URL: link},
		Reason:     signInReason(s.baseHost()),
		Introduces: true,
	}); err != nil {
		s.log.Error("send sign-up link",
			slog.String("to", email), slog.String("error", err.Error()))
	}
}

// baseHost is the dashboard's host as a person would recognise it,
// "app.example.com", for mail that says where it was asked for.
func (s *Server) baseHost() string {
	if u, err := url.Parse(s.baseURL); err == nil && u.Host != "" {
		return u.Host
	}
	return s.baseURL
}

// signUpCallback spends a sign-up link: the account is created, and signed in
// to, by whoever could read the mail. The new person has no team, so
// startSession gives them one of their own.
func (s *Server) signUpCallback(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if !s.openSignup {
		s.renderSignIn(w, r, http.StatusUnauthorized, s.signInForm(SignInData{
			Error: "That sign-in link is no longer valid. Ask for a new one.",
		}))
		return
	}
	user, err := s.accounts.ConsumeSignupLink(ctx, chi.URLParam(r, "token"))
	if err != nil {
		if !errors.Is(err, account.ErrTokenInvalid) {
			s.log.Error("consume sign-up link", slog.String("error", err.Error()))
		}
		s.renderSignIn(w, r, http.StatusUnauthorized, s.signInForm(SignInData{
			Error: "That sign-up link is no longer valid. Ask for a new one.",
		}))
		return
	}
	if !s.startSession(w, r, user, account.MethodMagicLink) {
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// signInCallback spends a magic link and opens a session on it.
//
// The link is the whole credential, so everything downstream follows from
// ConsumeMagicLink succeeding: the person is who the address says, and the
// cookie is issued for them and for a team they are proven to belong to.
func (s *Server) signInCallback(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	user, err := s.accounts.ConsumeMagicLink(ctx, chi.URLParam(r, "token"))
	if err != nil {
		if !errors.Is(err, account.ErrTokenInvalid) {
			s.log.Error("consume sign-in link", slog.String("error", err.Error()))
		}
		// Unknown, expired and already-spent links are answered alike, because
		// "this link has already been used" tells whoever is holding a guessed
		// token that they guessed a real one.
		s.renderSignIn(w, r, http.StatusUnauthorized, s.signInForm(SignInData{
			Error: "That sign-in link is no longer valid. Ask for a new one.",
		}))
		return
	}

	// A link sent for an invitation carries it. The link has just proved the
	// address, which is all accepting asks, so it is accepted now, before the
	// session picks a team: somebody new then belongs to the inviting team
	// alone and opens onto it, rather than onto an empty team of their own
	// with the invitation still waiting to be opened again.
	//
	// AcceptInvitation still checks the invitation names this address, so a
	// link of one person's carrying another's invitation joins nobody. A
	// failure signs them in anyway: the invitation is the extra, not the way in.
	invitedTo := ""
	if inv := r.URL.Query().Get("invitation"); inv != "" {
		team, role, err := s.accounts.AcceptInvitation(ctx, inv, user.ID)
		switch {
		case err == nil:
			invitedTo = team
			s.log.Info("invitation accepted on sign-in",
				slog.String("team", team), slog.String("role", string(role)))
		case !errors.Is(err, account.ErrTokenInvalid):
			s.log.Error("accept invitation on sign-in", slog.String("error", err.Error()))
		}
	}

	if !s.startSessionIn(w, r, user, account.MethodMagicLink, invitedTo) {
		return
	}

	// See other rather than a temporary redirect: the link has been spent, and
	// a browser that repeated this GET from history would meet a dead token.
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// startSession opens a session for a person who has just been proved, and puts
// the cookie on this browser.
//
// The single place a verified person becomes a signed-in browser. Every way in
// funnels through here, so the team bootstrap, the cookie attributes and the
// audit line are written once and cannot drift apart between methods. A second
// call site would be a second chance to forget the bootstrap, and forgetting it
// looks like a sign-in that succeeded and landed on a dashboard with nothing
// on it.
//
// It picks the team itself rather than taking one, deliberately. The configured
// owner of an install signing in for the first time needs BootstrapOwner, and
// so does anybody with no team while sign-up is open; anybody else with no
// team must get none — and telling those apart is a thing only this function
// knows to do. The second kind is answered with a page saying so, and no
// session.
//
// Reports whether it succeeded, having already rendered the failure. The caller
// redirects on true and returns on false.
func (s *Server) startSession(
	w http.ResponseWriter, r *http.Request, user account.User, method account.Method,
) bool {
	return s.startSessionIn(w, r, user, method, "")
}

// startSessionIn is startSession opening onto prefer, where the person is a
// member of it: the team an invitation they have just accepted is for.
// Anywhere else, or with prefer empty, the session opens where startSession's
// would.
func (s *Server) startSessionIn(
	w http.ResponseWriter, r *http.Request, user account.User, method account.Method, prefer string,
) bool {
	ctx := r.Context()

	failed := func(what string, err error) bool {
		s.log.Error(what,
			slog.String("user", user.ID.String()), slog.String("error", err.Error()))
		s.renderSignIn(w, r, http.StatusInternalServerError, s.signInForm(SignInData{
			Error: "Something went wrong signing you in. Try again in a moment.",
		}))
		return false
	}

	team, err := s.activeTeam(ctx, user)
	if errors.Is(err, errNoTeam) {
		// Said plainly: the person has just proved who they are, so that they
		// belong to no team here is theirs to know, and a generic failure would
		// have them ask for link after link.
		s.log.Info("sign-in refused: on no team",
			slog.String("user", user.ID.String()), slog.String("method", string(method)))
		s.renderSignedOut(w, r, http.StatusForbidden, "Not on a team", NoTeam(s.requestAccess))
		return false
	}
	if err != nil {
		return failed("find a team to sign in to", err)
	}
	if prefer != "" && prefer != team {
		if teams, err := s.accounts.TeamsFor(ctx, user.ID); err == nil {
			for _, m := range teams {
				if m.TeamID == prefer {
					team = prefer
				}
			}
		}
	}

	raw, err := s.accounts.CreateSession(
		ctx, user.ID, team, r.UserAgent(), clientIP(r), s.sessionTTL)
	if err != nil {
		return failed("create session", err)
	}

	setSessionCookie(w, r, raw, s.sessionTTL)
	// The method is on the log line and nowhere else. An operator reading an
	// unexpected sign-in needs to know which door it came through, and that is
	// the only thing about the method which survives past this point: nothing
	// downstream is allowed to behave differently by it, because that is how two
	// ways in stop producing the same session.
	s.log.Info("signed in",
		slog.String("user", user.ID.String()),
		slog.String("team", team),
		slog.String("method", string(method)))
	return true
}

// signOut ends the session this browser holds.
//
// It sits outside the authenticated group on purpose. A session can already be
// unusable before anyone clicks sign out — revoked from another browser, or
// ended by the person being removed from the team — and a sign-out that first
// demanded a working session would answer 401 and leave that browser holding a
// cookie it has no way to drop.
func (s *Server) signOut(w http.ResponseWriter, r *http.Request) {
	raw := sessionToken(r)
	if raw != "" {
		// Read first only to log it: signing out ends an impersonation with the
		// session, and the account service records the stop in the same
		// statement that deletes the row.
		acting, _ := s.accounts.ResolveSession(r.Context(), raw)
		if err := s.accounts.RevokeSession(r.Context(), raw); err != nil {
			s.log.Error("revoke session", slog.String("error", err.Error()))
			// The cookie is left alone. Clearing it here would make the browser
			// forget a session that is still live in the database, so the person
			// would believe they had signed out and have no handle left to try
			// again with.
			http.Error(w, "could not sign you out", http.StatusInternalServerError)
			return
		}
		if acting.ActingTeamID != "" {
			s.logActingStopped(r.Context(), "impersonation stopped by signing out",
				acting.UserID, acting.ActingTeamID)
		}
	}
	s.endSession(w, r)
}

// signOutEverywhere ends every session the person holds, on every device.
//
// This is the answer to a cookie that has been copied off a machine. Without it
// a leaked session runs until it expires and its owner can do nothing at all
// about it.
func (s *Server) signOutEverywhere(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	if raw := sessionToken(r); raw != "" {
		// Whose sessions to end comes from resolving the presented cookie, never
		// from the request body. A user id read from a form would be a way to sign
		// anybody out by knowing their id.
		sess, err := s.accounts.ResolveSession(ctx, raw)
		switch {
		case errors.Is(err, account.ErrSessionInvalid):
			// The cookie is already dead. There is nothing to revoke, and saying
			// so would only tell the holder of a guessed token that they missed.
		case err != nil:
			s.log.Error("resolve session", slog.String("error", err.Error()))
			http.Error(w, "could not sign you out", http.StatusInternalServerError)
			return
		default:
			if err := s.accounts.RevokeAllSessions(ctx, sess.UserID); err != nil {
				s.log.Error("revoke every session",
					slog.String("user", sess.UserID.String()), slog.String("error", err.Error()))
				// Reported rather than swallowed: this is the request someone makes
				// when they believe a session has been stolen, and a silent failure
				// leaves them sure the thief is locked out when they are not.
				http.Error(w, "could not sign you out everywhere", http.StatusInternalServerError)
				return
			}
			s.log.Info("signed out everywhere", slog.String("user", sess.UserID.String()))
			if sess.ActingTeamID != "" {
				s.logActingStopped(ctx, "impersonation stopped by signing out everywhere",
					sess.UserID, sess.ActingTeamID)
			}
		}
	}
	s.endSession(w, r)
}

// endSession drops the cookie and sends the browser to the only page it can
// still use.
func (s *Server) endSession(w http.ResponseWriter, r *http.Request) {
	clearSessionCookie(w, r)
	// See other rather than a temporary redirect: the POST has been carried out,
	// and a browser that repeated it from history would post to a route that no
	// longer has a session to end.
	http.Redirect(w, r, "/sign-in", http.StatusSeeOther)
}

// sessionToken returns the raw token the request presented, or "".
//
// A missing cookie is not an error here: sign-out has to work for a browser
// whose cookie has already gone.
func sessionToken(r *http.Request) string {
	c, err := r.Cookie(SessionCookie)
	if err != nil {
		return ""
	}
	return c.Value
}

// errNoTeam is a proven person with no team to act as, on an install that
// does not hand them one: sign-up is closed and they are neither its
// configured owner nor one of its named operators.
var errNoTeam = errors.New("web: the person is on no team")

// activeTeam picks the team a new session acts as.
//
// Someone with no team at all is the case the bootstrap exists for: on an
// install that has just switched accounts on, its configured owner is the
// first person in, and the team the install was already running as is theirs
// to inherit. Without it they would sign in successfully and resolve to no
// owner, which every page reads as not being signed in at all.
//
// A named operator with no team is given one of their own: the install is
// theirs to run by name, whichever team they own, and without a team they
// could not sign in to run it.
//
// Nobody else is given a team unless sign-up is open. While it is closed,
// somebody with no team got an account some other way — they were removed
// from the team they had, or opened an invitation and then signed in without
// it — and minting them a team would make them the owner of one. They get
// errNoTeam instead.
func (s *Server) activeTeam(ctx context.Context, user account.User) (string, error) {
	teams, err := s.accounts.TeamsFor(ctx, user.ID)
	if err != nil {
		return "", err
	}
	if len(teams) == 0 {
		// The team the install runs as goes only to the address configured to
		// own it — or to a team of its own, which BootstrapOwner gives when the
		// install's is taken. A named operator, and with sign-up open everybody
		// else, gets one of their own, which BootstrapOwner gives for an empty
		// id; with sign-up closed anybody else gets nothing.
		teamID, teamName := s.bootstrapID, s.bootstrapName
		switch {
		case s.isBootstrapEmail(user.Email):
		case s.operators[strings.ToLower(strings.TrimSpace(user.Email))], s.openSignup:
			teamID, teamName = "", ""
		default:
			return "", errNoTeam
		}
		if err := s.accounts.BootstrapOwner(
			ctx, teamID, teamName, user); err != nil {
			return "", err
		}
		if teams, err = s.accounts.TeamsFor(ctx, user.ID); err != nil {
			return "", err
		}
		if len(teams) == 0 {
			return "", errors.New("web: the bootstrap left the person with no team")
		}
	}
	// Whichever comes first by team name. A session opens onto one team and the
	// switcher moves it; there is nothing here to prefer, and preferring the
	// most recently used would need a column that does not exist.
	return teams[0].TeamID, nil
}

// The mail bodies say who they are from and why, before anything else: a
// mail that opens "Someone asked…" and holds a link reads as phishing, to
// filters and to people. Each link is a paragraph of its own, the message's
// Action, which the HTML part draws as a button.

func signInBody(brand, host, link string, ttl time.Duration) string {
	return "You (or someone using this address) asked to sign in to " + brand + " at " + host + ".\n\n" +
		link + "\n\n" +
		"The link works once and expires in " + notify.Duration(ttl) + ".\n\n" +
		"If it wasn't you, you can ignore this mail: nobody can sign in without the link, and nothing has changed.\n"
}

func signInReason(host string) string {
	return "You're receiving this because a sign-in was requested for this address at " + host + "."
}

func strangerBody(brand, host, requestAccess string) string {
	how := "ask your team's owner to invite you."
	if requestAccess != "" {
		how = "ask your team's owner to invite you, or request access here:\n\n" + requestAccess
	}
	return "You (or someone using this address) asked to sign in to " + brand + " at " + host + ".\n\n" +
		"No " + brand + " account uses this address yet. " + brand + " is invite-only for now: " + how + "\n\n" +
		"If you already have an account under another address, sign in with that one.\n\n" +
		"If it wasn't you, you can ignore this mail: nothing has changed.\n"
}

// signInForm is the sign-in page with the install's own facts filled in, so no
// handler can render it describing a different install from the one it is.
func (s *Server) signInForm(d SignInData) templ.Component {
	d.OpenSignup, d.RequestAccess = s.openSignup, s.requestAccess
	d.TurnstileSiteKey = s.turnstile.Key()
	return SignIn(d)
}

// signUpForm is the sign-up page with the install's words and bot check.
func (s *Server) signUpForm(d SignUpData) templ.Component {
	d.Lead = cmp.Or(s.signUpLead, DefaultSignUpLead)
	d.Next = cmp.Or(s.signUpNext, DefaultSignUpNext)
	d.TurnstileSiteKey = s.turnstile.Key()
	return SignUp(d)
}

// What the sign-up page says under its title and under its button, unless
// the install says otherwise (Options.SignUpLead and SignUpNext).
const (
	DefaultSignUpLead = "Deploy from Git, on your own cluster."
	DefaultSignUpNext = "We'll email you a link. It creates your account and signs you in."
)

// turnstileScriptURL is Cloudflare's widget, for the template.
const turnstileScriptURL = turnstile.ScriptURL

// renderSignIn draws the sign-in page.
func (s *Server) renderSignIn(w http.ResponseWriter, r *http.Request, status int, page templ.Component) {
	s.renderAuth(w, r, status, "Sign in", page)
}

// renderAuth draws a signed-out page with a form on it, letting Cloudflare's
// widget into this response's policy when the install checks its forms with
// it. Only here: every other page keeps a policy that lets no third party in.
func (s *Server) renderAuth(w http.ResponseWriter, r *http.Request, status int, title string, page templ.Component) {
	if s.turnstile.Enabled() {
		turnstile.AllowWidget(w.Header())
	}
	s.renderSignedOut(w, r, status, title, page)
}

func checkMailLead(openSignup bool) string {
	if openSignup {
		return "A link to sign in is on its way."
	}
	return "If that address has an account, a sign-in link is on its way."
}

func signUpBody(brand, host, link string, ttl time.Duration) string {
	return "You (or someone using this address) asked to sign in to " + brand + " at " + host +
		". No account uses this address yet: the link below creates one and signs you in.\n\n" +
		link + "\n\n" +
		"The link works once and expires in " + notify.Duration(ttl) + ".\n\n" +
		"If it wasn't you, you can ignore this mail: no account is made unless the link is followed.\n"
}

// parseEmail accepts what a person types into the form and returns the address.
//
// mail.ParseAddress also accepts `Name <addr>`; only the address is kept, so a
// display name cannot smuggle anything into what is stored or mailed.
func parseEmail(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errEmailRequired
	}
	addr, err := mail.ParseAddress(raw)
	if err != nil || addr.Address == "" {
		return "", errEmailMalformed
	}
	return addr.Address, nil
}

var (
	errEmailRequired  = signInError("Enter the email address you sign in with.")
	errEmailMalformed = signInError("That does not look like an email address.")
	// errDisposableAddress is open sign-up refusing a throwaway mailbox.
	errDisposableAddress = signInError("Sorry, we can't make an account for a disposable email address. " +
		"Use an address you'll keep: your sign-in links, receipts and alerts go there.")
)

// signInError is a message written for the person reading the page rather than
// for a log.
type signInError string

func (e signInError) Error() string { return string(e) }

// clientIP is the address a request came from: what the rate limiters count
// against, and what the audit log says.
//
// Behind a proxy that is the last entry of X-Forwarded-For, the one the
// nearest proxy wrote. Every entry before it, and headers like True-Client-IP
// that no proxy here writes, are whatever the caller sent; believing them let
// anybody choose the address they were counted and recorded as. X-Real-IP is
// for a proxy that sets only that.
//
// Best effort still: with no proxy in front, a caller can send either. That is
// why the per-address limit exists and is the tighter of the two — it is the
// one an enumerator cannot dodge by rotating a header.
func clientIP(r *http.Request) string {
	if xff := r.Header.Values("X-Forwarded-For"); len(xff) > 0 {
		last := xff[len(xff)-1]
		if ip := parseIP(last[strings.LastIndexByte(last, ',')+1:]); ip != "" {
			return ip
		}
	} else if ip := parseIP(r.Header.Get("X-Real-IP")); ip != "" {
		return ip
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

// parseIP is s as one spelling of an address, empty when it is not one.
func parseIP(s string) string {
	ip, err := netip.ParseAddr(strings.TrimSpace(s))
	if err != nil {
		return ""
	}
	return ip.Unmap().WithZone("").String()
}

// attemptLimiter counts attempts per key over a sliding window.
//
// In memory, and so per process: a restart forgives everyone, and two replicas
// each keep their own count. That is the honest trade for having no dependency
// here — the limit is a brake on enumeration, not a security boundary, and the
// boundary is that the response says nothing either way.
type attemptLimiter struct {
	mu     sync.Mutex
	window time.Duration
	hits   map[string][]time.Time
	swept  time.Time
}

// maxTrackedKeys bounds the map between sweeps. Keys are attacker-supplied
// addresses, so an unbounded map is a way to spend the process's memory.
const maxTrackedKeys = 50_000

func newAttemptLimiter(window time.Duration) *attemptLimiter {
	return &attemptLimiter{
		window: window,
		hits:   make(map[string][]time.Time),
		swept:  time.Now(),
	}
}

// allow records an attempt against key and reports whether it is within limit.
func (l *attemptLimiter) allow(key string, limit int) bool {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()

	ts := l.recentLocked(key, now)
	if len(ts) >= limit {
		return false
	}
	l.hits[key] = append(ts, now)
	return true
}

// spent reports whether key has used its limit, recording nothing: for a
// caller that may only count an attempt once it knows the attempt was one
// it would have carried out (see record).
func (l *attemptLimiter) spent(key string, limit int) bool {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.recentLocked(key, now)) >= limit
}

// record counts an attempt against key without asking whether it fits.
func (l *attemptLimiter) record(key string) {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.hits[key] = append(l.recentLocked(key, now), now)
}

// recentLocked sweeps when due and returns key's attempts still in the
// window, storing the trimmed slice back. l.mu must be held.
func (l *attemptLimiter) recentLocked(key string, now time.Time) []time.Time {
	cutoff := now.Add(-l.window)
	if now.Sub(l.swept) >= l.window || len(l.hits) > maxTrackedKeys {
		for k, ts := range l.hits {
			if kept := recent(ts, cutoff); len(kept) == 0 {
				delete(l.hits, k)
			} else {
				l.hits[k] = kept
			}
		}
		l.swept = now
	}
	ts := recent(l.hits[key], cutoff)
	if len(ts) == 0 {
		delete(l.hits, key)
		return nil
	}
	l.hits[key] = ts
	return ts
}

// recent drops the attempts that have fallen out of the window. The slice is
// appended to in order, so the survivors are its tail.
func recent(ts []time.Time, cutoff time.Time) []time.Time {
	for i, t := range ts {
		if t.After(cutoff) {
			return ts[i:]
		}
	}
	return nil
}

// acceptInvitation spends an invitation, or first establishes who is holding it.
//
// The token is not proof of identity. Acceptance is bound to the address the
// invitation names, so a visitor who is not signed in is sent a sign-in link to
// that address rather than let in — which makes a forwarded or intercepted
// invitation useless to anyone who cannot read that mailbox.
//
// Deliberately outside the authenticated group: the whole point is that the
// person following it may have no account yet.
func (s *Server) acceptInvitation(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	token := chi.URLParam(r, "token")

	// Signed in already: spend it. AcceptInvitation checks the address itself,
	// so a signed-in stranger is refused here rather than trusted.
	if sess, err := s.accounts.ResolveSession(ctx, sessionToken(r)); err == nil {
		team, role, err := s.accounts.AcceptInvitation(ctx, token, sess.UserID)
		if errors.Is(err, account.ErrInvitationForAnother) {
			s.renderSignedOut(w, r, http.StatusOK, "Signed in as someone else", InvitationForAnother(token))
			return
		}
		if err != nil {
			s.invitationFailed(w, r, err)
			return
		}
		s.log.Info("invitation accepted",
			slog.String("team", team), slog.String("role", string(role)))
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}

	// Not signed in. Read the invitation without spending it, and mail a
	// sign-in link to the address it names.
	inv, err := s.accounts.InvitationFor(ctx, token)
	if err != nil {
		s.invitationFailed(w, r, err)
		return
	}

	// Anybody holding the link can open it, unauthenticated, as often as they
	// like, and each opening mails the address. Counted per address, as the
	// invitations it is sent are, and answered alike when over: the page says
	// to check the mail either way, and the links already sent still work.
	if !s.inviteLimit.allow("open:"+strings.ToLower(inv.Email), invitesPerAddress) {
		s.log.Info("invitation opened again too often; no mail sent")
		s.renderSignedOut(w, r, http.StatusOK, "Check your mail", CheckMail(s.openSignup, "/sign-in"))
		return
	}

	// Somebody new is given their account now, at the invited address. The
	// sign-in form never registers an address, so as not to say which ones
	// exist; an invitation is different. A team's owner named this address,
	// and the link goes only to its mailbox, so the person holding the
	// invitation learns nothing and gains nothing they could not already.
	// Without it, inviting anybody who had no account sent them nothing.
	if _, err := s.accounts.EnsureUser(ctx, inv.Email, ""); err != nil {
		s.log.Error("make an account for an invitation", slog.String("error", err.Error()))
		http.Error(w, "could not send a sign-in link", http.StatusInternalServerError)
		return
	}
	raw, _, existed, err := s.accounts.IssueMagicLink(ctx, inv.Email, s.magicTTL)
	if err != nil {
		s.log.Error("issue sign-in link for an invitation", slog.String("error", err.Error()))
		http.Error(w, "could not send a sign-in link", http.StatusInternalServerError)
		return
	}
	if existed || raw != "" {
		// The link carries the invitation, and following it both signs the
		// person in and accepts it: one link, not a sign-in and then the
		// invitation opened a second time.
		link := s.baseURL + "/auth/" + raw + "?invitation=" + url.QueryEscape(token)
		msg := notify.Message{
			To:      inv.Email,
			Subject: "Sign in to " + s.wakerBrand + " to accept your invitation",
			TextBody: "You (or someone holding your invitation) opened an invitation to join a team on " +
				s.wakerBrand + " at " + s.baseHost() + ". Sign in to accept it.\n\n" +
				link + "\n\n" +
				"The link works once and expires in " + notify.Duration(s.magicTTL) + ".\n\n" +
				"If you were not expecting this, you can ignore this mail: nothing has changed.\n",
			Action:     &notify.Action{Label: "Accept the invitation", URL: link},
			Reason:     "You're receiving this because an invitation to this address was opened at " + s.baseHost() + ".",
			Introduces: true,
		}
		if err := s.mailer.Send(ctx, msg); err != nil {
			s.log.Error("send invitation sign-in link", slog.String("error", err.Error()))
		}
	}

	// The address is not echoed back. Whoever is holding this link may not be
	// the person it was sent to, and telling them which mailbox to watch would
	// be the disclosure the binding exists to prevent.
	s.renderSignedOut(w, r, http.StatusOK, "Check your mail", CheckMail(s.openSignup, "/sign-in"))
}

// invitationFailed answers a link that cannot be spent.
//
// Expired, already accepted, revoked and never-existed are one response on
// purpose: distinguishing them tells whoever is holding a stray token which
// kind of stray it is.
func (s *Server) invitationFailed(w http.ResponseWriter, r *http.Request, err error) {
	if !errors.Is(err, account.ErrTokenInvalid) {
		s.log.Error("accept invitation", slog.String("error", err.Error()))
		http.Error(w, "could not accept the invitation", http.StatusInternalServerError)
		return
	}
	s.renderSignedOut(w, r, http.StatusNotFound, "Invitation not valid", InvitationInvalid())
}

// switchForInvitation signs this browser out and opens the invitation again,
// for somebody who opened it signed in as an address it does not name. The
// token goes back only into its own path, so this redirects nowhere else.
func (s *Server) switchForInvitation(w http.ResponseWriter, r *http.Request) {
	token := chi.URLParam(r, "token")
	if raw := sessionToken(r); raw != "" {
		if err := s.accounts.RevokeSession(r.Context(), raw); err != nil {
			s.log.Error("revoke session for an invitation", slog.String("error", err.Error()))
			http.Error(w, "could not sign you out", http.StatusInternalServerError)
			return
		}
	}
	clearSessionCookie(w, r)
	http.Redirect(w, r, "/invitations/"+url.PathEscape(token), http.StatusSeeOther)
}

// signInRedirect sends a request with no usable session to the sign-in page.
//
// It runs before identity.Middleware rather than replacing it: the middleware
// stays the single place that resolves an owner, and this only decides what an
// unresolved request should see. Answering 401 is correct for a machine and
// useless to a person, who gets a blank page with nothing to click.
//
// It does not carry the attempted path through. A return-to parameter is an
// open-redirect surface, and the benefit — landing back on the page you asked
// for — is small next to getting that wrong.
// Only GET is redirected. A person navigating needs somewhere to go; a form
// post or an API call with a dead session deserves a plain 401, and turning
// that into a 303 to an HTML page is how a caller ends up parsing a sign-in
// form as though it were a result.
func (s *Server) signInRedirect(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			next.ServeHTTP(w, r)
			return
		}
		if _, err := s.accounts.ResolveSession(r.Context(), sessionToken(r)); err != nil {
			http.Redirect(w, r, "/sign-in", http.StatusSeeOther)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// bootstrapAccount creates the install's configured owner, once.
//
// The sign-in form must not fill the user table, which is why an unknown
// address is silently ignored everywhere else. That rule leaves a fresh
// install unenterable: no user means no link, and no link means no user. This
// is the single exception — one address, named in configuration, and only
// while it has no account.
//
// Failures are swallowed to the log. The caller renders the same page whatever
// happened here, and an error that changed the response would say whether the
// address is the configured one.
func (s *Server) bootstrapAccount(ctx context.Context, email string) {
	if !s.isBootstrapEmail(email) {
		return
	}
	created, err := s.accounts.EnsureUser(ctx, email, "")
	if err != nil {
		s.log.Error("bootstrap the configured owner",
			slog.String("error", err.Error()))
		return
	}
	s.log.Info("created the configured owner on first sign-in",
		slog.String("user", created.ID.String()))
}

// bareAddress is raw as one bare address, "Name <a@b>" read as "a@b", or raw
// trimmed if it is not one. The configured owner's address is compared with
// the address a person signs in as, which is always bare: kept as given, a
// display name would make it an address nobody can ever sign in as.
func bareAddress(raw string) string {
	if addr, err := parseEmail(raw); err == nil {
		return addr
	}
	return strings.TrimSpace(raw)
}

// isBootstrapEmail reports whether email is the address configured to own the
// install. An install that names none has no such address, so an empty one
// never matches.
func (s *Server) isBootstrapEmail(email string) bool {
	return s.bootstrapEmail != "" && strings.EqualFold(strings.TrimSpace(email), s.bootstrapEmail)
}
