package auth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	ebsv1 "ebs-api/ebs/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestCheckSigningJob(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*ebsv1.Job, *ebsv1.Project)
		uid    string
		code   string
	}{
		{name: "allowed"},
		{name: "runner changed", change: func(j *ebsv1.Job, _ *ebsv1.Project) { j.Status.Runner = "another" }, code: "SigningDenied"},
		{name: "post run", change: func(j *ebsv1.Job, _ *ebsv1.Project) { j.Status.Stage = ebsv1.JobStagePostRun }, code: "JobNotSignable"},
		{name: "aborted", change: func(j *ebsv1.Job, _ *ebsv1.Project) { j.Status.Phase = ebsv1.JobAborted }, code: "JobNotSignable"},
		{name: "deleted", change: func(j *ebsv1.Job, _ *ebsv1.Project) { now := metav1.Now(); j.DeletionTimestamp = &now }, code: "JobNotSignable"},
		{name: "uid changed", uid: "old", code: "JobNotSignable"},
		{name: "missing uid", change: func(j *ebsv1.Job, _ *ebsv1.Project) { j.UID = "" }, code: "SigningDependencyUnavailable"},
		{name: "wrong namespace", change: func(j *ebsv1.Job, _ *ebsv1.Project) { j.Namespace = "other" }, code: "SigningDependencyUnavailable"},
		{name: "personal", change: func(_ *ebsv1.Job, p *ebsv1.Project) { p.Labels[ebsv1.ProjectTypeLabel] = "personal" }, code: "SigningDenied"},
		{name: "missing type", change: func(_ *ebsv1.Job, p *ebsv1.Project) { p.Labels = nil }, code: "SigningDenied"},
		{name: "unknown type", change: func(_ *ebsv1.Job, p *ebsv1.Project) { p.Labels[ebsv1.ProjectTypeLabel] = "unknown" }, code: "SigningDenied"},
		{name: "project deleting", change: func(_ *ebsv1.Job, p *ebsv1.Project) { now := metav1.Now(); p.DeletionTimestamp = &now }, code: "SigningDenied"},
		{name: "wrong project", change: func(_ *ebsv1.Job, p *ebsv1.Project) { p.Name = "other" }, code: "SigningDependencyUnavailable"},
	} {
		t.Run(test.name, func(t *testing.T) {
			job := ebsv1.Job{
				TypeMeta:   metav1.TypeMeta{Kind: "Job", APIVersion: "ebs/v1"},
				ObjectMeta: metav1.ObjectMeta{Name: "job", Namespace: "project", UID: "uid"},
				Status:     ebsv1.JobStatus{Runner: "runner", Phase: ebsv1.JobRunning, Stage: ebsv1.JobStageRunning},
			}
			project := ebsv1.Project{
				TypeMeta:   metav1.TypeMeta{Kind: "Project", APIVersion: "ebs/v1"},
				ObjectMeta: metav1.ObjectMeta{Name: "project", Labels: map[string]string{ebsv1.ProjectTypeLabel: ebsv1.ProjectTypeCommunity}},
			}
			if test.change != nil {
				test.change(&job, &project)
			}
			gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Query().Get("includeFields") == "" {
					t.Error("expected projected GET")
				}
				if strings.HasSuffix(r.URL.Path, "/jobs/job") {
					if r.Header.Get("Authorization") != "Bearer secret" {
						t.Error("missing Runner token")
					}
					json.NewEncoder(w).Encode(job)
				} else {
					if r.Header.Get("Authorization") != "" {
						t.Error("Project must be read anonymously")
					}
					json.NewEncoder(w).Encode(project)
				}
			}))
			defer gateway.Close()
			a, err := NewGatewayAuthorizer(Config{URL: gateway.URL})
			if err != nil {
				t.Fatal(err)
			}
			defer a.Close()
			uid, err := a.CheckSigningJob(context.Background(), "secret", Identity{Name: "runner", ExpiresAt: time.Now().Add(time.Hour)}, "project", "job", test.uid)
			if test.code == "" {
				if err != nil || uid != "uid" {
					t.Fatalf("uid=%q error=%v", uid, err)
				}
			} else {
				var failure *SigningAccessError
				if !errors.As(err, &failure) || failure.Code != test.code {
					t.Fatalf("error=%v want %s", err, test.code)
				}
			}
		})
	}
}

func TestSigningGatewayFailures(t *testing.T) {
	for _, status := range []int{401, 403, 404, 429, 500, 302, 200} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			calls := 0
			gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				w.Header().Set("Location", "/other")
				w.WriteHeader(status)
				w.Write([]byte(`{"kind":"Wrong"}`))
			}))
			defer gateway.Close()
			a, err := NewGatewayAuthorizer(Config{URL: gateway.URL})
			if err != nil {
				t.Fatal(err)
			}
			defer a.Close()
			_, err = a.CheckSigningJob(context.Background(), "secret", Identity{Name: "runner", ExpiresAt: time.Now().Add(time.Hour)}, "project", "job", "")
			if err == nil || calls != 1 {
				t.Fatalf("error=%v requests=%d", err, calls)
			}
			_, err = a.CheckSigningJob(context.Background(), "secret", Identity{Name: "runner", ExpiresAt: time.Now().Add(-time.Second)}, "project", "job", "")
			var access *SigningAccessError
			if !errors.As(err, &access) || access.Status != 401 || calls != 1 {
				t.Fatal("expired identity was not rejected before lookup")
			}
		})
	}
}
