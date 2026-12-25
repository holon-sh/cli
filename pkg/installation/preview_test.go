package installation

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/holon-sh/cli/internal/testfiles"
	"github.com/holon-sh/protocol"
)

type previewJob struct {
	h        *runHarness
	answer   func(previewReport) string
	reports  []previewReport
	sweeps   int
	sessions map[string]int64
	summary  string
	output   bytes.Buffer
}

func newPreviewJob(t *testing.T) *previewJob {
	t.Helper()
	dir := t.TempDir()
	job := &previewJob{h: newRunHarness(t), sessions: map[string]int64{}, summary: filepath.Join(dir, "summary")}
	t.Setenv("GITHUB_REPOSITORY", "acme/website")
	t.Setenv("GITHUB_EVENT_PATH", filepath.Join(dir, "event.json"))
	t.Setenv("GITHUB_STEP_SUMMARY", job.summary)
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_URL", "https://token.example/request?api-version=2.0")
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN", "runner")
	t.Setenv("CLOUD_MCP_TOKEN", "for another server")
	job.h.mux.HandleFunc("GET /request", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer runner" {
			t.Errorf("token request sent %q", r.Header.Get("Authorization"))
		}
		writeJSON(w, map[string]string{"value": "job for " + r.URL.Query().Get("audience")})
	})
	cloudCall := func(r *http.Request) (preview previewReport) {
		assertOrigin(t, r, "holon.tools")
		if sent := r.Header.Get("Authorization"); sent != "" {
			t.Errorf("Holon Cloud received the credential %q", sent)
		}
		var input struct {
			Token   string
			Preview previewReport
		}
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil || input.Token != "job for https://holon.tools" {
			t.Errorf("Holon Cloud received token %q, %v", input.Token, err)
		}
		return input.Preview
	}
	job.h.control.on(func(w http.ResponseWriter, r *http.Request) {
		cloudCall(r)
		job.sweeps++
		writeJSON(w, map[string]string{"delivery": "posted"})
	}, "expire_previews")
	job.h.control.on(func(w http.ResponseWriter, r *http.Request) {
		preview, delivery := cloudCall(r), "posted"
		if job.answer != nil {
			delivery = job.answer(preview)
		}
		job.reports = append(job.reports, preview)
		if delivery == "error" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		writeJSON(w, map[string]string{"delivery": delivery, "body": preview.State + " body"})
	}, "report_preview")
	var created protocol.SessionResponse
	job.h.control.on(func(w http.ResponseWriter, r *http.Request) {
		var request protocol.AppsRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		job.sessions[request.Session] = *request.TTLSeconds
		created = protocol.SessionResponse{
			Name: request.Session, UID: "preview-uid", Revision: "1", Generation: 1, ExpiresAt: "2030-01-02T00:00:00Z", Apps: request.Apps,
			Conditions: []protocol.Condition{{Type: protocol.ConditionReady, Status: "True"}},
		}
		pending := created
		pending.Conditions = nil
		writeJSON(w, pending)
	}, protocol.ToolCreateSession)
	job.h.control.on(func(w http.ResponseWriter, r *http.Request) {
		if name, _ := toolArgs(r)["session"].(string); job.sessions[name] == 0 {
			http.NotFound(w, r)
			return
		}
		time.Sleep(3 * time.Second)
		writeJSON(w, created)
	}, protocol.ToolGetSession)
	job.h.control.on(func(w http.ResponseWriter, r *http.Request) {
		name, _ := toolArgs(r)["session"].(string)
		job.sessions[name] = 0
		writeJSON(w, protocol.DeleteSessionResult{Deleted: true})
	}, protocol.ToolDeleteSession)
	job.h.mux.HandleFunc("HEAD /website/", func(http.ResponseWriter, *http.Request) {})
	return job
}

func (job *previewJob) run(t *testing.T, event map[string]any, apps ...string) error {
	t.Helper()
	data, err := json.Marshal(event)
	ok(t, err)
	ok(t, os.WriteFile(os.Getenv("GITHUB_EVENT_PATH"), data, 0o600))
	if apps == nil {
		apps = []string{"website=https://website.example/mcp", "agent=https://agent.example/mcp"}
	}
	auth := ClientConfig{Origin: job.h.origin(), ConfigDir: t.TempDir(), HTTPClient: muxClient(t, job.h.mux)}
	config := commandConfig{Auth: auth, RegistryHTTPClient: muxClient(t, job.h.registry)}
	return executeCommand(t.Context(), append([]string{"preview"}, apps...), &job.output, &job.output, config)
}

func pullEvent(changes map[string]any) map[string]any {
	pull := map[string]any{"number": 7, "id": 123, "state": "open", "head": map[string]any{"sha": "abc", "repo": map[string]any{"full_name": "acme/website"}}}
	maps.Copy(pull, changes)
	return map[string]any{"repository": map[string]any{"name": "Web_Site"}, "pull_request": pull}
}

func TestPreviewFollowsThePullRequest(t *testing.T) {
	const name = "web-site-pr-7-123"
	week, day := int64(7*24*60*60), int64(24*60*60)
	audience, _ := protocol.SessionAudience(testOrigin, protocol.ModeDevelopment, name)
	building := func(apps ...previewApp) previewReport {
		return previewReport{State: "building", SHA: "abc", Apps: append([]previewApp{}, apps...)}
	}
	website, agent := previewApp{Name: "website", State: "building"}, previewApp{Name: "agent", State: "building"}
	ready := previewReport{State: "ready", SHA: "abc", Origin: audience, Expires: "2030-01-02T00:00:00Z", Apps: []previewApp{
		{Name: "agent", State: "ready", Seconds: 3}, {Name: "website", State: "ready", Seconds: 3, Path: "/website/"},
	}}
	fork := map[string]any{"head": map[string]any{"sha": "abc", "repo": nil}}
	closed := map[string]any{"state": "closed"}
	for _, tc := range []struct {
		name     string
		event    map[string]any
		answers  map[string]string
		apps     []string
		reports  []previewReport
		sessions map[string]int64
		wantErr  string
		output   string
		summary  string
	}{
		{name: "opened", event: pullEvent(nil), reports: []previewReport{building(), building(agent, website), ready}, sessions: map[string]int64{name: week}},
		{name: "closed", event: pullEvent(closed), reports: []previewReport{{State: "closed"}}},
		{name: "changed since", event: pullEvent(nil), answers: map[string]string{"building": "stale"}, reports: []previewReport{building()}, output: previewChanged},
		{name: "reopened since", event: pullEvent(closed), answers: map[string]string{"closed": "stale"}, reports: []previewReport{{State: "closed"}}, output: previewChanged},
		{name: "fork", event: pullEvent(fork), output: "forks get no preview"},
		{
			name: "without Holon[bot]", event: pullEvent(nil), answers: map[string]string{"building": "not_installed", "ready": "not_installed"},
			reports: []previewReport{building(), ready}, sessions: map[string]int64{name: week}, output: "apps/holon-bot/installations/new", summary: "ready body\n",
		},
		{
			name: "Holon Cloud fails", event: pullEvent(nil), answers: map[string]string{"building": "error", "ready": "error"},
			reports: []previewReport{building(), ready}, sessions: map[string]int64{name: week}, wantErr: "Holon Cloud",
		},
		{
			name: "unknown app", event: pullEvent(nil), apps: []string{"absent"}, wantErr: "absent",
			reports: []previewReport{building(), {State: "failed", SHA: "abc", Apps: []previewApp{}}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			job := newPreviewJob(t)
			synctest.Test(t, func(t *testing.T) {
				job.answer = func(p previewReport) string {
					if delivery := tc.answers[p.State]; delivery != "" {
						return delivery
					}
					return "posted"
				}
				err := job.run(t, tc.event, tc.apps...)
				if (err != nil) != (tc.wantErr != "") || err != nil && !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want %q; output=%s", err, tc.wantErr, job.output.String())
				}
				for i, report := range job.reports {
					if (report.State == "failed") != (report.Error != "") {
						t.Errorf("report %d has error %q", i, report.Error)
					}
					job.reports[i].Error = ""
				}
				if !reflect.DeepEqual(job.reports, tc.reports) {
					t.Errorf("reports = %+v\nwant %+v", job.reports, tc.reports)
				}
				if !maps.Equal(job.sessions, tc.sessions) || !strings.Contains(job.output.String(), tc.output) {
					t.Errorf("sessions = %v, output = %s", job.sessions, job.output.String())
				}
				if summary, _ := os.ReadFile(job.summary); string(summary) != tc.summary {
					t.Errorf("summary = %q", summary)
				}
			})
		})
	}
	t.Run("failed build", func(t *testing.T) {
		dir := t.TempDir()
		testfiles.Write(t, dir, pythonApp("alpha", "alpha", ""))
		t.Chdir(dir)
		job := newPreviewJob(t)
		job.h.mux.HandleFunc("POST /sessions/{id}/apps/{app}/source", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, installFailure)
		})
		synctest.Test(t, func(t *testing.T) {
			if err := job.run(t, pullEvent(nil), "alpha"); !errors.Is(err, errUnstarted) {
				t.Fatalf("error = %v; output=%s", err, job.output.String())
			}
			want := previewReport{State: "failed", SHA: "abc", Error: errUnstarted.Error(), Apps: []previewApp{
				{Name: "alpha", State: "failed", Reason: "npm install: exit status 1", Output: "1\n2\n3\n4\n5\n6\n7\n8\n9\nnot found"},
			}}
			if last := job.reports[len(job.reports)-1]; !reflect.DeepEqual(last, want) {
				t.Errorf("last report = %+v\nwant %+v", last, want)
			}
		})
	})
	t.Run("merged before ready", func(t *testing.T) {
		t.Chdir(t.TempDir())
		job := newPreviewJob(t)
		synctest.Test(t, func(t *testing.T) {
			job.answer = func(p previewReport) string { return map[string]string{"closed": "kept"}[p.State] }
			ok(t, job.run(t, pullEvent(nil)))
			ok(t, job.run(t, pullEvent(closed)))
			if want := map[string]int64{name: 0, name + "-merged": day}; !maps.Equal(job.sessions, want) {
				t.Errorf("sessions = %v, want %v", job.sessions, want)
			}
			if last := job.reports[len(job.reports)-1]; last.State != "ready" || !last.Kept {
				t.Errorf("last report = %+v", last)
			}
		})
	})
	t.Run("schedule", func(t *testing.T) {
		job := newPreviewJob(t)
		synctest.Test(t, func(t *testing.T) {
			ok(t, job.run(t, map[string]any{"schedule": "0 6 * * *"}))
			if job.sweeps != 1 || len(job.reports) != 0 {
				t.Errorf("sweeps = %d, reports = %v", job.sweeps, job.reports)
			}
		})
	})
}
