package web

import (
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/MeetPerfect/estuary-console/internal/agent"
	"github.com/MeetPerfect/estuary-console/internal/domain"
	"github.com/MeetPerfect/estuary-console/internal/events"
	"github.com/MeetPerfect/estuary-console/internal/runner"
	"github.com/MeetPerfect/estuary-console/internal/store"
)

var csrfInputPattern = regexp.MustCompile(`name="csrf" value="([^"]+)"`)

func newPasswordTestServer(t *testing.T) (*httptest.Server, *http.Client, *Server, *store.Store) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "auth.db"))
	if err != nil {
		t.Fatal(err)
	}
	broker := events.NewBroker()
	rn := runner.New(st, agent.MockAgent{Delay: time.Millisecond}, broker, 30*time.Second, 3)
	app := New(st, rn, broker, "Mock", AuthConfig{Password: "long-test-password"})
	ts := httptest.NewTLSServer(app.Handler())
	jar, err := cookiejar.New(nil)
	if err != nil {
		ts.Close()
		st.Close()
		t.Fatal(err)
	}
	client := ts.Client()
	client.Jar = jar
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}
	t.Cleanup(func() {
		ts.Close()
		st.Close()
	})
	return ts, client, app, st
}

func readBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func extractCSRF(t *testing.T, body string) string {
	t.Helper()
	match := csrfInputPattern.FindStringSubmatch(body)
	if len(match) != 2 {
		t.Fatalf("page did not contain a CSRF form token: %s", body)
	}
	return match[1]
}

func TestPasswordAuthProtectsRoutesAndSupportsSessionFlow(t *testing.T) {
	ts, client, _, st := newPasswordTestServer(t)
	task := domain.Task{ID: "task_private", Prompt: "private task", Status: domain.StatusPending}
	if err := st.CreateTask(task, nil); err != nil {
		t.Fatal(err)
	}
	if err := st.FinishTask(task.ID, domain.StatusSucceeded, "private output", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AppendEvent(task.ID, "task.finished", `{"status":"succeeded"}`); err != nil {
		t.Fatal(err)
	}

	req, err := http.NewRequest(http.MethodGet, ts.URL+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept", "text/html")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	readBody(t, resp)
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/login" {
		t.Fatalf("unauthenticated page request = %d, location %q", resp.StatusCode, resp.Header.Get("Location"))
	}

	protected := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/healthz"},
		{http.MethodGet, "/tasks/task_private"},
		{http.MethodGet, "/tasks/task_private/fragment"},
		{http.MethodGet, "/tasks/task_private/events"},
		{http.MethodGet, "/tasks/task_private/export.md"},
		{http.MethodPost, "/tasks"},
		{http.MethodPost, "/tasks/task_private/cancel"},
		{http.MethodPost, "/tasks/task_private/clone"},
		{http.MethodPost, "/agent-runs/run_private/retry"},
		{http.MethodPost, "/logout"},
	}
	for _, route := range protected {
		req, err := http.NewRequest(route.method, ts.URL+route.path, strings.NewReader(""))
		if err != nil {
			t.Fatal(err)
		}
		if route.path == "/tasks/task_private/events" {
			req.Header.Set("Accept", "text/event-stream")
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", route.method, route.path, err)
		}
		readBody(t, resp)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("unauthenticated %s %s = %d, want 401", route.method, route.path, resp.StatusCode)
		}
	}

	resp, err = client.Get(ts.URL + "/login")
	if err != nil {
		t.Fatal(err)
	}
	loginBody := readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login page status = %d", resp.StatusCode)
	}
	loginCSRF := extractCSRF(t, loginBody)
	loginCookie := findCookie(resp.Cookies(), loginCSRFCookieName)
	if loginCookie == nil || !loginCookie.Secure || !loginCookie.HttpOnly || loginCookie.SameSite != http.SameSiteStrictMode {
		t.Fatalf("login CSRF cookie flags = %+v", loginCookie)
	}

	resp, err = client.PostForm(ts.URL+"/login", url.Values{"csrf": {"invalid"}, "password": {"long-test-password"}})
	if err != nil {
		t.Fatal(err)
	}
	readBody(t, resp)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("login without valid CSRF = %d, want 403", resp.StatusCode)
	}

	resp, err = client.PostForm(ts.URL+"/login", url.Values{"csrf": {loginCSRF}, "password": {"incorrect-password"}})
	if err != nil {
		t.Fatal(err)
	}
	body := readBody(t, resp)
	if resp.StatusCode != http.StatusUnauthorized || strings.Contains(body, "incorrect-password") {
		t.Fatalf("wrong-password login status=%d body=%q", resp.StatusCode, body)
	}
	if findCookie(resp.Cookies(), sessionCookieName) != nil {
		t.Fatal("wrong-password login created an authenticated session")
	}

	resp, err = client.PostForm(ts.URL+"/login", url.Values{"csrf": {loginCSRF}, "password": {"long-test-password"}})
	if err != nil {
		t.Fatal(err)
	}
	readBody(t, resp)
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/" {
		t.Fatalf("successful login = %d, location %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	sessionCookie := findCookie(resp.Cookies(), sessionCookieName)
	if sessionCookie == nil || !sessionCookie.Secure || !sessionCookie.HttpOnly || sessionCookie.SameSite != http.SameSiteLaxMode {
		t.Fatalf("session cookie flags = %+v", sessionCookie)
	}

	resp, err = client.Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	indexBody := readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("authenticated index status = %d", resp.StatusCode)
	}
	csrf := extractCSRF(t, indexBody)

	resp, err = client.Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("authenticated healthz status=%v err=%v", resp, err)
	}
	for _, path := range []string{
		"/tasks/task_private",
		"/tasks/task_private/fragment",
		"/tasks/task_private/export.md",
	} {
		resp, err = client.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		readBody(t, resp)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("authenticated GET %s status=%v err=%v", path, resp, err)
		}
	}
	resp, err = client.Get(ts.URL + "/tasks/task_private/events")
	if err != nil {
		t.Fatal(err)
	}
	eventBody := readBody(t, resp)
	if resp.StatusCode != http.StatusOK || !strings.Contains(eventBody, "task.finished") {
		t.Fatalf("authenticated SSE status=%v body=%q err=%v", resp, eventBody, err)
	}

	resp, err = client.PostForm(ts.URL+"/tasks", url.Values{"prompt": {"CSRF check"}})
	if err != nil {
		t.Fatal(err)
	}
	readBody(t, resp)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("task creation without CSRF status=%v err=%v", resp, err)
	}

	resp, err = client.PostForm(ts.URL+"/tasks", url.Values{"prompt": {""}, "csrf": {csrf}})
	if err != nil {
		t.Fatal(err)
	}
	invalidBody := readBody(t, resp)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid task status=%d", resp.StatusCode)
	}
	if got := extractCSRF(t, invalidBody); got != csrf {
		t.Fatalf("CSRF token changed after validation error")
	}

	resp, err = client.PostForm(ts.URL+"/tasks", url.Values{"prompt": {"authenticated task"}, "csrf": {csrf}})
	if err != nil {
		t.Fatal(err)
	}
	readBody(t, resp)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("task creation with CSRF status=%v err=%v", resp, err)
	}
	createdID := strings.TrimPrefix(resp.Header.Get("Location"), "/tasks/")
	deadline := time.Now().Add(5 * time.Second)
	for {
		created, getErr := st.GetTask(createdID)
		if getErr == nil && created.Status.Terminal() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("created authenticated task did not finish in time: %v", getErr)
		}
		time.Sleep(10 * time.Millisecond)
	}

	resp, err = client.PostForm(ts.URL+"/logout", url.Values{"csrf": {csrf}})
	if err != nil {
		t.Fatal(err)
	}
	readBody(t, resp)
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/login" {
		t.Fatalf("logout status=%v location=%q err=%v", resp, resp.Header.Get("Location"), err)
	}
	resp, err = client.Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	readBody(t, resp)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("healthz after logout status=%v err=%v", resp, err)
	}
}

func TestPasswordAuthRateLimitsFailures(t *testing.T) {
	ts, client, _, _ := newPasswordTestServer(t)
	resp, err := client.Get(ts.URL + "/login")
	if err != nil {
		t.Fatal(err)
	}
	token := extractCSRF(t, readBody(t, resp))

	for attempt := 1; attempt <= maxLoginFailures; attempt++ {
		resp, err = client.PostForm(ts.URL+"/login", url.Values{"csrf": {token}, "password": {"wrong-password"}})
		if err != nil {
			t.Fatal(err)
		}
		readBody(t, resp)
		want := http.StatusUnauthorized
		if attempt == maxLoginFailures {
			want = http.StatusTooManyRequests
		}
		if resp.StatusCode != want {
			t.Fatalf("attempt %d status = %d, want %d", attempt, resp.StatusCode, want)
		}
	}
	if resp.Header.Get("Retry-After") == "" {
		t.Fatal("rate-limited login omitted Retry-After")
	}
}

func TestPasswordAuthSessionExpiryAndLoginCSRFExpiry(t *testing.T) {
	now := time.Now()
	auth := newAccessAuth("long-test-password", false)
	key, err := auth.csrfSigningKey()
	if err != nil {
		t.Fatal(err)
	}
	token, err := newLoginCSRF(now, key)
	if err != nil {
		t.Fatal(err)
	}
	if !validLoginCSRF(token, token, now, key) ||
		validLoginCSRF(token, token, now.Add(loginTokenAge+time.Second), key) ||
		validLoginCSRF(strings.Replace(token, ".", ".tampered.", 1), strings.Replace(token, ".", ".tampered.", 1), now, key) {
		t.Fatal("login CSRF token expiry was not enforced")
	}

	id, _, err := auth.createSession(now)
	if err != nil {
		t.Fatal(err)
	}
	auth.mu.Lock()
	session := auth.sessions[id]
	session.expires = now.Add(-time.Second)
	auth.sessions[id] = session
	auth.mu.Unlock()
	if _, ok := auth.session(id, now); ok {
		t.Fatal("expired session remained valid")
	}
}

func TestPasswordAuthDisabledKeepsLoginRouteUnavailable(t *testing.T) {
	handler := New(nil, nil, nil, "Mock").Handler()
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/login", nil))
	if resp.Code != http.StatusNotFound {
		t.Fatalf("disabled auth login route status = %d, want 404", resp.Code)
	}
}

func TestPasswordLoginRequiresHTTPS(t *testing.T) {
	handler := New(nil, nil, nil, "Mock", AuthConfig{Password: "long-test-password"}).Handler()
	req := httptest.NewRequest(http.MethodGet, "http://example.test/login", nil)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusBadRequest || !strings.Contains(recorder.Body.String(), "HTTPS required") {
		t.Fatalf("plain HTTP login page = %d, body %q", recorder.Code, recorder.Body.String())
	}

	handler = New(nil, nil, nil, "Mock", AuthConfig{
		Password: "long-test-password", TrustProxyHTTPS: true,
	}).Handler()
	req = httptest.NewRequest(http.MethodGet, "http://example.test/login", nil)
	req.Header.Set("X-Forwarded-Proto", "https")
	recorder = httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusOK {
		t.Fatalf("trusted HTTPS proxy login page = %d, want 200", recorder.Code)
	}

	handler = New(nil, nil, nil, "Mock", AuthConfig{Password: "long-test-password"}).Handler()
	req = httptest.NewRequest(http.MethodGet, "http://example.test/login", nil)
	req.Header.Set("X-Forwarded-Proto", "https")
	recorder = httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("untrusted forwarded protocol status = %d, want 400", recorder.Code)
	}
}

func findCookie(cookies []*http.Cookie, name string) *http.Cookie {
	for _, cookie := range cookies {
		if cookie.Name == name {
			return cookie
		}
	}
	return nil
}
