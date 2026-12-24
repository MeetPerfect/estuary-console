package web

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MeetPerfect/estuary-console/internal/agent"
	"github.com/MeetPerfect/estuary-console/internal/domain"
	"github.com/MeetPerfect/estuary-console/internal/events"
	"github.com/MeetPerfect/estuary-console/internal/runner"
	"github.com/MeetPerfect/estuary-console/internal/store"
)

func TestCreateTaskFlowAndSSE(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	broker := events.NewBroker()
	rn := runner.New(st, agent.MockAgent{Delay: 10 * time.Millisecond}, broker, 30*time.Second, 3)
	srv := httptest.NewServer(New(st, rn, broker, "Mock").Handler())
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/healthz")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("healthz: %v %v", resp, err)
	}
	resp.Body.Close()

	client := &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err = client.PostForm(srv.URL+"/tasks", url.Values{"prompt": {"如何学 Go"}})
	if err != nil {
		t.Fatal(err)
	}
	location := resp.Header.Get("Location")
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther || !strings.HasPrefix(location, "/tasks/") {
		t.Fatalf("create: status %d location %q", resp.StatusCode, location)
	}
	taskID := strings.TrimPrefix(location, "/tasks/")

	// SSE replay must deliver the terminal event even if we connect late.
	deadline := time.Now().Add(5 * time.Second)
	for {
		task, err := st.GetTask(taskID)
		if err == nil && task.Status == domain.StatusSucceeded {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("task did not succeed in time, status=%s err=%v", task.Status, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	resp, err = http.Get(srv.URL + location + "/events")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), "task.finished") {
		t.Fatalf("SSE replay missing task.finished:\n%s", body)
	}

	resp, err = http.Get(srv.URL + location)
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), "最终结论") {
		t.Fatalf("detail page missing final output")
	}
}
