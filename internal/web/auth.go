package web

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	sessionLifetime  = 12 * time.Hour
	loginTokenAge    = 10 * time.Minute
	loginWindow      = 15 * time.Minute
	loginBlockPeriod = 15 * time.Minute
	maxLoginFailures = 5
	maxLoginIPs      = 4096
	maxSessions      = 4096
)

type contextKey uint8

const (
	csrfContextKey contextKey = iota
	sessionContextKey
)

type authSession struct {
	csrf    string
	expires time.Time
}

type loginAttempt struct {
	failures    int
	windowStart time.Time
	blockedTill time.Time
}

type accessAuth struct {
	passwordDigest  [sha256.Size]byte
	trustProxyHTTPS bool
	csrfKey         [32]byte
	csrfKeyReady    bool

	mu            sync.Mutex
	sessions      map[string]authSession
	loginAttempts map[string]loginAttempt
	lastSweep     time.Time
}

func newAccessAuth(password string, trustProxyHTTPS bool) *accessAuth {
	return &accessAuth{
		passwordDigest:  sha256.Sum256([]byte(password)),
		trustProxyHTTPS: trustProxyHTTPS,
		sessions:        make(map[string]authSession),
		loginAttempts:   make(map[string]loginAttempt),
	}
}

func (a *accessAuth) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		setPrivateHeaders(w)
		sessionID := sessionCookieValue(req)
		session, ok := a.session(sessionID, time.Now())
		if !ok {
			if req.Method == http.MethodGet && strings.Contains(strings.ToLower(req.Header.Get("Accept")), "text/html") {
				http.Redirect(w, req, "/login", http.StatusFound)
				return
			}
			http.Error(w, "authentication required", http.StatusUnauthorized)
			return
		}

		ctx := context.WithValue(req.Context(), csrfContextKey, session.csrf)
		ctx = context.WithValue(ctx, sessionContextKey, sessionID)
		req = req.WithContext(ctx)
		if req.Method != http.MethodGet && req.Method != http.MethodHead && req.Method != http.MethodOptions {
			req.Body = http.MaxBytesReader(w, req.Body, 64*1024)
			if err := req.ParseForm(); err != nil {
				http.Error(w, "request form too large or invalid", http.StatusBadRequest)
				return
			}
			token := req.PostForm.Get("csrf")
			if token == "" {
				token = req.Header.Get("X-CSRF-Token")
			}
			if subtle.ConstantTimeCompare([]byte(token), []byte(session.csrf)) != 1 {
				http.Error(w, "invalid CSRF token", http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, req)
	})
}

func (a *accessAuth) session(id string, now time.Time) (authSession, bool) {
	if id == "" {
		return authSession{}, false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sweepLocked(now)
	session, ok := a.sessions[id]
	if !ok || !now.Before(session.expires) {
		delete(a.sessions, id)
		return authSession{}, false
	}
	return session, true
}

func (a *accessAuth) createSession(now time.Time) (string, authSession, error) {
	id, err := randomHex(32)
	if err != nil {
		return "", authSession{}, err
	}
	csrf, err := randomHex(32)
	if err != nil {
		return "", authSession{}, err
	}
	session := authSession{csrf: csrf, expires: now.Add(sessionLifetime)}

	a.mu.Lock()
	defer a.mu.Unlock()
	a.sweepLocked(now)
	if len(a.sessions) >= maxSessions {
		return "", authSession{}, errors.New("session limit reached")
	}
	a.sessions[id] = session
	return id, session, nil
}

func (a *accessAuth) deleteSession(id string) {
	a.mu.Lock()
	delete(a.sessions, id)
	a.mu.Unlock()
}

func (a *accessAuth) csrfSigningKey() ([]byte, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.csrfKeyReady {
		if _, err := rand.Read(a.csrfKey[:]); err != nil {
			return nil, err
		}
		a.csrfKeyReady = true
	}
	return a.csrfKey[:], nil
}

func (a *accessAuth) passwordMatches(password string) bool {
	digest := sha256.Sum256([]byte(password))
	return subtle.ConstantTimeCompare(digest[:], a.passwordDigest[:]) == 1
}

func (a *accessAuth) blockedFor(ip string, now time.Time) time.Duration {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sweepLocked(now)
	attempt, ok := a.loginAttempts[ip]
	if !ok {
		if len(a.loginAttempts) >= maxLoginIPs {
			return loginBlockPeriod
		}
		return 0
	}
	if now.Before(attempt.blockedTill) {
		return attempt.blockedTill.Sub(now)
	}
	return 0
}

func (a *accessAuth) recordLoginFailure(ip string, now time.Time) time.Duration {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sweepLocked(now)
	attempt, ok := a.loginAttempts[ip]
	if !ok || now.Sub(attempt.windowStart) >= loginWindow {
		if !ok && len(a.loginAttempts) >= maxLoginIPs {
			return loginBlockPeriod
		}
		attempt = loginAttempt{windowStart: now}
	}
	attempt.failures++
	if attempt.failures >= maxLoginFailures {
		attempt.blockedTill = now.Add(loginBlockPeriod)
	}
	a.loginAttempts[ip] = attempt
	if !attempt.blockedTill.IsZero() {
		return attempt.blockedTill.Sub(now)
	}
	return 0
}

func (a *accessAuth) clearLoginFailures(ip string) {
	a.mu.Lock()
	delete(a.loginAttempts, ip)
	a.mu.Unlock()
}

func (a *accessAuth) sweepLocked(now time.Time) {
	if now.Sub(a.lastSweep) < time.Minute {
		return
	}
	for id, session := range a.sessions {
		if !now.Before(session.expires) {
			delete(a.sessions, id)
		}
	}
	for ip, attempt := range a.loginAttempts {
		if (!attempt.blockedTill.IsZero() && !now.Before(attempt.blockedTill)) ||
			(attempt.blockedTill.IsZero() && now.Sub(attempt.windowStart) >= loginWindow) {
			delete(a.loginAttempts, ip)
		}
	}
	a.lastSweep = now
}

func validLoginCSRF(cookieToken, formToken string, now time.Time, key []byte) bool {
	if subtle.ConstantTimeCompare([]byte(cookieToken), []byte(formToken)) != 1 {
		return false
	}
	parts := strings.Split(cookieToken, ".")
	if len(parts) != 3 || parts[1] == "" || parts[2] == "" {
		return false
	}
	issuedAt, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return false
	}
	age := now.Sub(time.Unix(issuedAt, 0))
	if age < 0 || age > loginTokenAge {
		return false
	}
	providedMAC, err := hex.DecodeString(parts[2])
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(parts[0] + "." + parts[1]))
	return subtle.ConstantTimeCompare(providedMAC, mac.Sum(nil)) == 1
}

func newLoginCSRF(now time.Time, key []byte) (string, error) {
	token, err := randomHex(32)
	if err != nil {
		return "", err
	}
	payload := strconv.FormatInt(now.Unix(), 10) + "." + token
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(payload))
	return payload + "." + hex.EncodeToString(mac.Sum(nil)), nil
}

func randomHex(bytes int) (string, error) {
	buf := make([]byte, bytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func sessionCookieValue(req *http.Request) string {
	cookie, err := req.Cookie(sessionCookieName)
	if err != nil {
		return ""
	}
	return cookie.Value
}

func remoteIP(req *http.Request) string {
	host, _, err := net.SplitHostPort(req.RemoteAddr)
	if err == nil {
		return host
	}
	if req.RemoteAddr == "" {
		return "unknown"
	}
	return req.RemoteAddr
}

func setPrivateHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "no-referrer")
}

func csrfFromRequest(req *http.Request) string {
	token, _ := req.Context().Value(csrfContextKey).(string)
	return token
}

func sessionIDFromRequest(req *http.Request) string {
	id, _ := req.Context().Value(sessionContextKey).(string)
	return id
}

const (
	sessionCookieName   = "estuary_session"
	loginCSRFCookieName = "estuary_login_csrf"
)

func (s *Server) loginPage(w http.ResponseWriter, req *http.Request) {
	setPrivateHeaders(w)
	if !s.auth.isHTTPS(req) {
		http.Error(w, "HTTPS required", http.StatusBadRequest)
		return
	}
	key, err := s.auth.csrfSigningKey()
	if err != nil {
		log.Printf("initialize login CSRF: %v", err)
		http.Error(w, "could not start login", http.StatusInternalServerError)
		return
	}
	if _, ok := s.auth.session(sessionCookieValue(req), time.Now()); ok {
		http.Redirect(w, req, "/", http.StatusSeeOther)
		return
	}
	now := time.Now()
	token, err := newLoginCSRF(now, key)
	if err != nil {
		http.Error(w, "could not start login", http.StatusInternalServerError)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: loginCSRFCookieName, Value: token, Path: "/login", HttpOnly: true, Secure: true,
		SameSite: http.SameSiteStrictMode, MaxAge: int(loginTokenAge.Seconds()), Expires: now.Add(loginTokenAge),
	})
	s.render(w, "login", pageData{CSRF: token})
}

func (s *Server) login(w http.ResponseWriter, req *http.Request) {
	setPrivateHeaders(w)
	if !s.auth.isHTTPS(req) {
		http.Error(w, "HTTPS required", http.StatusBadRequest)
		return
	}
	key, err := s.auth.csrfSigningKey()
	if err != nil {
		log.Printf("initialize login CSRF: %v", err)
		http.Error(w, "could not start login", http.StatusInternalServerError)
		return
	}
	req.Body = http.MaxBytesReader(w, req.Body, 8*1024)
	if err := req.ParseForm(); err != nil {
		http.Error(w, "invalid login form", http.StatusBadRequest)
		return
	}
	cookie, err := req.Cookie(loginCSRFCookieName)
	if err != nil || !validLoginCSRF(cookie.Value, req.PostForm.Get("csrf"), time.Now(), key) {
		http.Error(w, "invalid login CSRF token", http.StatusForbidden)
		return
	}

	ip := remoteIP(req)
	if wait := s.auth.blockedFor(ip, time.Now()); wait > 0 {
		writeLoginRateLimit(w, wait)
		return
	}
	if !s.auth.passwordMatches(req.PostForm.Get("password")) {
		if wait := s.auth.recordLoginFailure(ip, time.Now()); wait > 0 {
			writeLoginRateLimit(w, wait)
			return
		}
		s.renderLogin(w, http.StatusUnauthorized, pageData{CSRF: cookie.Value, Error: "密码错误。"})
		return
	}

	s.auth.clearLoginFailures(ip)
	sessionID, session, err := s.auth.createSession(time.Now())
	if err != nil {
		log.Printf("create auth session: %v", err)
		http.Error(w, "could not create session", http.StatusServiceUnavailable)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookieName, Value: sessionID, Path: "/", HttpOnly: true, Secure: true,
		SameSite: http.SameSiteLaxMode, MaxAge: int(sessionLifetime.Seconds()), Expires: session.expires,
	})
	http.SetCookie(w, &http.Cookie{
		Name: loginCSRFCookieName, Value: "", Path: "/login", HttpOnly: true, Secure: true,
		SameSite: http.SameSiteStrictMode, MaxAge: -1,
	})
	http.Redirect(w, req, "/", http.StatusSeeOther)
}

func (a *accessAuth) isHTTPS(req *http.Request) bool {
	if req.TLS != nil {
		return true
	}
	return a.trustProxyHTTPS && strings.EqualFold(req.Header.Get("X-Forwarded-Proto"), "https")
}

func (s *Server) renderLogin(w http.ResponseWriter, status int, data pageData) {
	var body bytes.Buffer
	if err := s.tmpl.ExecuteTemplate(&body, "login", data); err != nil {
		log.Printf("render login page: %v", err)
		http.Error(w, "could not render login page", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if _, err := w.Write(body.Bytes()); err != nil {
		log.Printf("write login page: %v", err)
	}
}

func writeLoginRateLimit(w http.ResponseWriter, wait time.Duration) {
	seconds := int(wait.Seconds())
	if seconds < 1 {
		seconds = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(seconds))
	http.Error(w, "too many login attempts; try again later", http.StatusTooManyRequests)
}
