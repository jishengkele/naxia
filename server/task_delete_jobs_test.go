package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAsyncDeleteIdempotentAdmissionAndCompletion(t *testing.T) {
	s, task, id := directoryArchiveFixture(t)
	t.Cleanup(func() { _, _ = s.m.pg.Exec("DELETE FROM task_delete_jobs WHERE task_id=$1", id) })
	request := func(body string, want int) string {
		t.Helper()
		r := httptest.NewRequest(http.MethodDelete, "/?async=1", strings.NewReader(body))
		r.SetPathValue("id", task.ID)
		w := httptest.NewRecorder()
		s.pgDeleteTask(w, r)
		if w.Code != want {
			t.Fatalf("status %d: %s", w.Code, w.Body.String())
		}
		if want != http.StatusAccepted {
			return ""
		}
		var response struct{ ID string }
		if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || response.ID == "" {
			t.Fatalf("invalid job response: %s", w.Body.String())
		}
		return response.ID
	}
	job := request("{}", 202)
	if !s.engine.IsDeleting(task.ID) {
		t.Fatal("admission must install the deletion barrier")
	}
	if request("{}", 202) != job {
		t.Fatal("duplicate submission created another job")
	}
	request(`{"delete_files":true}`, 409)
	if row, err := s.m.pg.GetTask(id); err != nil || row == nil {
		t.Fatalf("admission deleted the task: %v", err)
	}
	if err := s.processDeleteJob(t.Context(), task.ID, "queued", DeleteTaskOptions{deleteJob: job}); err != nil {
		t.Fatal(err)
	}
	if row, err := s.m.pg.GetTask(id); err != nil || row != nil {
		t.Fatalf("task still present: %v", err)
	}
	var phase string
	if err := s.m.pg.QueryRow("SELECT phase FROM task_delete_jobs WHERE job_id=$1", job).Scan(&phase); err != nil || phase != "completed" {
		t.Fatalf("phase=%s err=%v", phase, err)
	}
	list := func() []deletionJob {
		t.Helper()
		w := httptest.NewRecorder()
		s.listDeleteJobs(w, httptest.NewRequest(http.MethodGet, "/api/task-deletions", nil))
		var jobs []deletionJob
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &jobs) != nil {
			t.Fatalf("listing: %s", w.Body.String())
		}
		return jobs
	}
	found := false
	for _, j := range list() {
		if j.ID == job {
			found = true
			if j.AssetsDeleted == nil || *j.AssetsDeleted != 0 || j.FindingsDeleted == nil ||
				j.LLMDeleted == nil || j.ElapsedMS < 0 || j.IndexDelta != nil {
				t.Fatalf("unexpected summary: %+v", j)
			}
		}
	}
	if !found {
		t.Fatal("fresh job must be visible")
	}
	if _, err := s.m.pg.Exec(`UPDATE task_delete_jobs SET updated_at=now()-interval '61 seconds' WHERE job_id=$1`, job); err != nil {
		t.Fatal(err)
	}
	for _, j := range list() {
		if j.ID == job {
			t.Fatal("expired completion still visible")
		}
	}
	if request("{}", 202) != job {
		t.Fatal("lost job on post-commit retry")
	}
}
