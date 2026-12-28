package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"ebs-runner/pkg/memory"
)

const testRunnerInstanceID = "01234567-89ab-4def-8123-456789abcdef"

func TestRequestDeadlineIncludesReplayAndResponseBody(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		attempts := 0
		client := newTestClient(t, func(req *http.Request) (*http.Response, error) {
			attempts++
			if attempts == 1 {
				time.Sleep(5 * time.Second)
				return response(http.StatusUnauthorized, ""), nil
			}
			// Headers arrived, but the server never finishes the JSON body.
			reader, writer := io.Pipe()
			context.AfterFunc(req.Context(), func() { writer.CloseWithError(req.Context().Err()) })
			return &http.Response{StatusCode: http.StatusOK, Body: reader}, nil
		})
		started := time.Now()
		_, err := client.ListAssignedJobs(t.Context(), "runner-a")
		if !errors.Is(err, context.DeadlineExceeded) || attempts != 2 || time.Since(started) != 30*time.Second {
			t.Fatalf("attempts=%d elapsed=%s err=%v", attempts, time.Since(started), err)
		}
	})
}

func TestRunnerStatusSharesDeadlineAcrossGetAndPatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := newTestClient(t, func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodGet {
				time.Sleep(3 * time.Second)
				return response(http.StatusOK, `{"metadata":{"resourceVersion":"7"}}`), nil
			}
			<-req.Context().Done()
			return nil, req.Context().Err()
		})
		for _, timeout := range []time.Duration{time.Minute, 5 * time.Second} {
			ctx, cancel := context.WithTimeout(t.Context(), timeout)
			started := time.Now()
			err := client.PatchRunnerStatus(ctx, "runner-a", RunnerStatus{Phase: "Online"})
			cancel()
			if !errors.Is(err, context.DeadlineExceeded) || time.Since(started) != min(timeout, 10*time.Second) {
				t.Fatalf("parent timeout=%s elapsed=%s err=%v", timeout, time.Since(started), err)
			}
		}
	})
}

func TestClientGetScript(t *testing.T) {
	client := newTestClient(t, func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodGet || req.URL.Path != apiPrefix+"/scripts/rpmbuild" {
			t.Fatalf("unexpected request %s %s", req.Method, req.URL.Path)
		}
		return response(http.StatusOK, `{"apiVersion":"ebs/v1","kind":"Script","metadata":{"name":"rpmbuild","uid":"uid-1","resourceVersion":"rv-1"},"spec":{"content":"#!/bin/sh\necho ok\n"}}`), nil
	})
	script, err := client.GetScript(context.Background(), "rpmbuild")
	if err != nil || script.Metadata.ResourceVersion != "rv-1" || script.Spec.Content == "" {
		t.Fatalf("GetScript = %+v, %v", script, err)
	}
}

func TestClientGetServiceEndpoints(t *testing.T) {
	client := newTestClient(t, func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodGet || req.URL.Path != apiPrefix+"/service-endpoints" {
			t.Fatalf("unexpected request %s %s", req.Method, req.URL.Path)
		}
		return response(http.StatusOK, `{"artifactManagers":{"art-01":{"runnerInternalURL":"http://art-01:8081"}},"gitServer":{"runnerInternalURL":"http://git:8084","runnerExternalURL":"https://git.example.com"}}`), nil
	})
	endpoints, err := client.GetServiceEndpoints(context.Background())
	if err != nil || endpoints.ArtifactManagers["art-01"].RunnerInternalURL != "http://art-01:8081" ||
		endpoints.GitServer.RunnerInternalURL != "http://git:8084" || endpoints.GitServer.RunnerExternalURL != "https://git.example.com" {
		t.Fatalf("GetServiceEndpoints = %+v, %v", endpoints, err)
	}
}

func TestClientPatchRunnerStatus(t *testing.T) {
	var gotMethod, gotPath, gotAuth, gotContentType string
	var gotBody struct {
		Status   RunnerStatus    `json:"status"`
		Metadata ObjectMeta      `json:"metadata"`
		Spec     json.RawMessage `json:"spec"`
	}
	client := newTestClient(t, func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodGet {
			return response(200, `{"metadata":{"resourceVersion":"7"},"spec":{"taints":[{"key":"pool","value":"gating","effect":"NoSchedule"}]},"status":{"phase":"Online"}}`), nil
		}
		gotMethod = req.Method
		gotPath = req.URL.RequestURI()
		gotAuth = req.Header.Get("Authorization")
		gotContentType = req.Header.Get("Content-Type")
		if err := json.NewDecoder(req.Body).Decode(&gotBody); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		return response(200, `{}`), nil
	})

	err := client.PatchRunnerStatus(context.Background(), "runner-a", RunnerStatus{Phase: "Online"})
	if err != nil {
		t.Fatalf("patch runner status: %v", err)
	}
	if gotMethod != http.MethodPatch {
		t.Fatalf("method = %s", gotMethod)
	}
	if gotPath != apiPrefix+"/runners/runner-a/status" {
		t.Fatalf("path = %s", gotPath)
	}
	if gotAuth != "Bearer token-a" {
		t.Fatalf("auth = %s", gotAuth)
	}
	if gotContentType != "application/merge-patch+json" {
		t.Fatalf("content type = %s", gotContentType)
	}
	if gotBody.Status.Phase != "Online" || gotBody.Metadata.ResourceVersion != "7" {
		t.Fatalf("unexpected body: %#v", gotBody)
	}
	if gotBody.Spec != nil {
		t.Fatalf("heartbeat changed spec: %s", gotBody.Spec)
	}
	if gotBody.Metadata.Labels != nil {
		t.Fatalf("heartbeat changed labels: %v", gotBody.Metadata.Labels)
	}
}

func TestClientCreateRunnerOmitsStatus(t *testing.T) {
	taints := []RunnerTaint{{Key: "pool", Value: "gating", Effect: "NoSchedule"}}
	client := newTestClient(t, func(req *http.Request) (*http.Response, error) {
		var body map[string]json.RawMessage
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		if _, exists := body["status"]; exists {
			t.Fatalf("create body contains status: %s", body["status"])
		}
		var spec RunnerSpec
		if err := json.Unmarshal(body["spec"], &spec); err != nil {
			t.Fatalf("decode spec: %v", err)
		}
		if spec.InstanceID != testRunnerInstanceID {
			t.Fatalf("instanceID = %q", spec.InstanceID)
		}
		if !reflect.DeepEqual(spec.Taints, taints) {
			t.Fatalf("created taints = %v", spec.Taints)
		}
		var meta ObjectMeta
		if err := json.Unmarshal(body["metadata"], &meta); err != nil {
			t.Fatal(err)
		}
		if meta.Labels["ebs.io/runner-capability.kvm"] != "true" {
			t.Fatalf("initial capability labels = %v", meta.Labels)
		}
		return response(http.StatusCreated, `{}`), nil
	})
	err := client.CreateRunner(context.Background(), RunnerResource{
		TypeMeta: TypeMeta{APIVersion: "ebs/v1", Kind: "Runner"},
		Metadata: ObjectMeta{Name: "runner-a", Labels: map[string]string{
			"ebs.io/runner-type": "ct", "ebs.io/runner-arch": "x86_64",
			"ebs.io/runner-capability.kvm": "true",
		}},
		Spec: RunnerSpec{InstanceID: testRunnerInstanceID, Type: "ct", Arch: "x86_64", Taints: taints},
	})
	if err != nil {
		t.Fatalf("create runner: %v", err)
	}
}

func TestClientUpdateRunnerUsesRestrictedMergePatch(t *testing.T) {
	storedLabels := map[string]any{
		"ebs.io/pool": "community", "ebs.io/runner-capability.old": "preserved",
		"ebs.io/runner-capability.kvm": "false",
	}
	client := newTestClient(t, func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodPatch || req.URL.Path != apiPrefix+"/runners/runner-a" {
			t.Fatalf("unexpected request %s %s", req.Method, req.URL.Path)
		}
		if req.Header.Get("Content-Type") != "application/merge-patch+json" {
			t.Fatalf("content type = %s", req.Header.Get("Content-Type"))
		}
		var patch map[string]any
		if err := json.NewDecoder(req.Body).Decode(&patch); err != nil {
			t.Fatalf("decode patch: %v", err)
		}
		if _, exists := patch["status"]; exists {
			t.Fatalf("runner update included status: %#v", patch)
		}
		if !reflect.DeepEqual(patch["spec"], map[string]any{"instanceID": "", "type": "ct", "arch": "x86_64"}) {
			t.Fatalf("unexpected spec patch: %#v", patch["spec"])
		}
		labels := patch["metadata"].(map[string]any)["labels"]
		if !reflect.DeepEqual(labels, map[string]any{
			"ebs.io/runner-type": "ct", "ebs.io/runner-arch": "x86_64",
		}) {
			t.Fatalf("labels patch = %#v", labels)
		}
		for key, value := range labels.(map[string]any) {
			if value == nil {
				delete(storedLabels, key)
			} else {
				storedLabels[key] = value
			}
		}
		return response(http.StatusOK, `{}`), nil
	})
	err := client.UpdateRunner(context.Background(), RunnerResource{
		Metadata: ObjectMeta{Name: "runner-a", Labels: map[string]string{
			"ebs.io/pool": "community", "ebs.io/runner-capability.kvm": "true",
		}},
		Spec:   RunnerSpec{Type: "ct", Arch: "x86_64", Unschedulable: true, Taints: []RunnerTaint{{Key: "pool", Effect: "NoSchedule"}}},
		Status: RunnerStatus{Phase: "Online"},
	})
	if err != nil {
		t.Fatalf("update runner: %v", err)
	}
	if storedLabels["ebs.io/pool"] != "community" || storedLabels["ebs.io/runner-capability.old"] != "preserved" ||
		storedLabels["ebs.io/runner-capability.kvm"] != "false" {
		t.Fatalf("merged labels = %v", storedLabels)
	}
}

func TestClientListAssignedJobs(t *testing.T) {
	client := newTestClient(t, func(req *http.Request) (*http.Response, error) {
		const fields = "metadata.namespace,metadata.name,metadata.uid,metadata.deletionTimestamp,status.phase,status.runner"
		if req.URL.Path != apiPrefix+"/runners/runner-a/jobs" || req.URL.Query().Get("includeFields") != fields {
			t.Fatalf("unexpected list request: %s", req.URL.RequestURI())
		}
		return response(200, `{"metadata":{"resourceVersion":"10"},"items":[{
			"metadata":{"namespace":"project-a","name":"job-a","uid":"uid-a","deletionTimestamp":"2026-01-01T00:00:00Z"},
			"status":{"phase":"Running","runner":"runner-a"}
		}]}`), nil
	})
	list, err := client.ListAssignedJobs(context.Background(), "runner-a")
	if err != nil || list.Metadata.ResourceVersion != "10" || len(list.Items) != 1 {
		t.Fatalf("unexpected list: %#v err=%v", list, err)
	}
	job := list.Items[0]
	if job.Metadata.Namespace != "project-a" || job.Metadata.Name != "job-a" || job.Metadata.UID != "uid-a" ||
		job.Metadata.DeletionTimestamp == nil || job.Status.Phase != "Running" || job.Status.Runner != "runner-a" {
		t.Fatalf("unexpected assignment: %+v", job)
	}
}

func TestClientWatchAssignedJobsDecodesLineDelimitedEvents(t *testing.T) {
	client := newTestClient(t, func(req *http.Request) (*http.Response, error) {
		want := apiPrefix + "/runners/runner-a/jobs?allowWatchBookmarks=true&resourceVersion=10&timeoutSeconds=300&watch=true"
		if req.URL.RequestURI() != want {
			t.Fatalf("path = %s", req.URL.RequestURI())
		}
		body := `{"type":"ADDED","object":{"metadata":{"name":"job-a","namespace":"project-a","resourceVersion":"11"},"status":{"runner":"runner-a","phase":"Running"}}}` + "\n" +
			`{"type":"MODIFIED","object":{"metadata":{"name":"job-b","namespace":"project-a","resourceVersion":"12"}}}` + "\n"
		return response(200, body), nil
	})

	events, errs := client.WatchAssignedJobs(context.Background(), "runner-a", "10")
	first := <-events
	second := <-events
	if first.Object.Metadata.Name != "job-a" || first.Object.Status.Runner != "runner-a" {
		t.Fatalf("unexpected first event: %#v", first)
	}
	if second.Object.Metadata.ResourceVersion != "12" {
		t.Fatalf("unexpected second event: %#v", second)
	}
	if err := <-errs; err != nil {
		t.Fatalf("watch error: %v", err)
	}
}

func TestWatchOutlivesOrdinaryRequestDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader, writer := io.Pipe()
		client := newTestClient(t, func(req *http.Request) (*http.Response, error) {
			context.AfterFunc(req.Context(), func() { writer.CloseWithError(req.Context().Err()) })
			return &http.Response{StatusCode: http.StatusOK, Body: reader}, nil
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		events, errs := client.WatchAssignedJobs(ctx, "runner-a", "10")
		synctest.Wait()
		time.Sleep(time.Minute)
		if _, err := io.WriteString(writer, `{"type":"BOOKMARK","object":{"metadata":{"resourceVersion":"11"}}}`+"\n"); err != nil {
			t.Fatal(err)
		}
		if event := <-events; event.Object.Metadata.ResourceVersion != "11" {
			t.Fatalf("unexpected event: %+v", event)
		}
		cancel()
		if err := <-errs; !errors.Is(err, context.Canceled) {
			t.Fatalf("watch cancellation: %v", err)
		}
	})
}

func TestRejectedWatchBoundsErrorBodyRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := newTestClient(t, func(req *http.Request) (*http.Response, error) {
			reader, writer := io.Pipe()
			context.AfterFunc(req.Context(), func() { writer.CloseWithError(req.Context().Err()) })
			return &http.Response{
				StatusCode: http.StatusTooManyRequests,
				Header:     http.Header{"Retry-After": {"45"}},
				Body:       reader,
			}, nil
		})
		started := time.Now()
		_, errs := client.WatchAssignedJobs(t.Context(), "runner-a", "10")
		err := <-errs
		var status StatusError
		if !errors.As(err, &status) || status.Code != 429 || status.RetryAfter != 45*time.Second || time.Since(started) != 30*time.Second {
			t.Fatalf("elapsed=%s error=%+v", time.Since(started), err)
		}
	})
}

func TestClientWatchAssignedJobsReturnsWatchError(t *testing.T) {
	client := newTestClient(t, func(req *http.Request) (*http.Response, error) {
		return response(200, `{"type":"ERROR","object":{"code":410,"reason":"Gone","message":"resource version expired"}}`+"\n"), nil
	})
	events, errs := client.WatchAssignedJobs(context.Background(), "runner-a", "10")
	if _, ok := <-events; ok {
		t.Fatal("unexpected watch event")
	}
	err := <-errs
	statusErr, ok := err.(StatusError)
	if !ok || statusErr.Code != 410 {
		t.Fatalf("expected 410 StatusError, got %#v", err)
	}
}

func TestClientRefreshesAndRetriesUnauthorizedOnce(t *testing.T) {
	tokens := &testTokenSource{token: "token-a", refreshed: "token-b"}
	calls := 0
	client, err := NewClient("https://gateway.example", tokens, &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			if req.Header.Get("Authorization") != "Bearer token-a" {
				t.Fatalf("first auth = %q", req.Header.Get("Authorization"))
			}
			return response(http.StatusUnauthorized, "unauthorized"), nil
		}
		if req.Header.Get("Authorization") != "Bearer token-b" {
			t.Fatalf("retry auth = %q", req.Header.Get("Authorization"))
		}
		return response(http.StatusUnauthorized, "still unauthorized"), nil
	})})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	err = client.PatchRunnerStatus(context.Background(), "runner-a", RunnerStatus{Phase: "Online"})
	if err == nil {
		t.Fatal("expected unauthorized error")
	}
	if calls != 2 || tokens.refreshCalls != 1 {
		t.Fatalf("calls=%d refreshes=%d", calls, tokens.refreshCalls)
	}
}

func newTestClient(t *testing.T, fn roundTripFunc) *Client {
	t.Helper()
	client, err := NewClient("https://gateway.example", &testTokenSource{token: "token-a", refreshed: "token-b"}, &http.Client{Transport: fn})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	return client
}

type testTokenSource struct {
	token        string
	refreshed    string
	refreshCalls int
}

func (s *testTokenSource) Token(context.Context) (string, error) { return s.token, nil }

func (s *testTokenSource) RefreshAfterUnauthorized(_ context.Context, rejected string) (string, error) {
	s.refreshCalls++
	if rejected == s.token {
		s.token = s.refreshed
	}
	return s.token, nil
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func response(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Status:     http.StatusText(status),
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestClientStatusPreservesEviction(t *testing.T) {
	for _, reported := range []string{"Online", "Offline"} {
		t.Run(reported, func(t *testing.T) {
			client := newTestClient(t, func(req *http.Request) (*http.Response, error) {
				if req.Method == http.MethodGet {
					return response(200, `{"metadata":{"resourceVersion":"9"},"status":{"phase":"Evicted"}}`), nil
				}
				var body struct {
					Metadata ObjectMeta   `json:"metadata"`
					Status   RunnerStatus `json:"status"`
				}
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					t.Fatal(err)
				}
				if body.Status.Phase != "Evicted" || body.Metadata.ResourceVersion != "9" {
					t.Fatalf("eviction overwritten: %+v", body)
				}
				return response(409, `{"message":"conflict"}`), nil
			})
			if err := client.PatchRunnerStatus(context.Background(), "r", RunnerStatus{Phase: reported}); err == nil {
				t.Fatal("concurrent status conflict must propagate instead of retrying a stale status")
			}
		})
	}
}

func TestJobStatusPatchUsesObservedVersionAndExplicitClears(t *testing.T) {
	client := newTestClient(t, func(req *http.Request) (*http.Response, error) {
		if req.Method != "PATCH" || req.URL.Path != apiPrefix+"/projects/p/jobs/j/status" {
			t.Fatalf("unexpected request %s %s", req.Method, req.URL)
		}
		var body struct {
			Metadata map[string]string `json:"metadata"`
			Status   map[string]any    `json:"status"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body.Metadata["resourceVersion"] != "7" || len(body.Metadata) != 1 {
			t.Fatalf("missing precondition: %v", body.Metadata)
		}
		if message, ok := body.Status["message"]; !ok || message != "" {
			t.Fatal("empty message not explicitly cleared")
		}
		return response(200, `{"metadata":{"uid":"u","resourceVersion":"8"},"status":{"phase":"Succeeded"}}`), nil
	})
	job := JobResource{Metadata: ObjectMeta{Name: "j", Namespace: "p", UID: "u", ResourceVersion: "7"}}
	updated, err := client.UpdateJobStatus(context.Background(), job, JobStatus{Phase: "Succeeded"})
	if err != nil || updated.Metadata.ResourceVersion != "8" {
		t.Fatalf("updated=%+v err=%v", updated, err)
	}
	job.Metadata.ResourceVersion = ""
	if _, err := client.UpdateJobStatus(context.Background(), job, JobStatus{}); err == nil {
		t.Fatal("unconditional update accepted")
	}
}

func TestJobStatusPatchIncludesResourceUsage(t *testing.T) {
	job := JobResource{Metadata: ObjectMeta{Name: "j", Namespace: "p", UID: "u", ResourceVersion: "7"}}
	for _, tc := range []struct {
		name  string
		usage *memory.ResourceUsage
		want  string
	}{
		{"kernel", &memory.ResourceUsage{Memory: &memory.MemoryUsage{
			PeakBytes: memory.Uint(4096), PeakSource: "kernel", OOMKills: memory.Uint(0), CollectionStatus: "complete",
		}}, `{"memory":{"peakBytes":4096,"peakSource":"kernel","oomKills":0,"collectionStatus":"complete"}}`},
		{"sampled", &memory.ResourceUsage{Memory: &memory.MemoryUsage{
			PeakBytes: memory.Uint(2048), PeakSource: "sampled", OOMObserved: memory.Bool(true), CollectionStatus: "partial",
		}}, `{"memory":{"peakBytes":2048,"peakSource":"sampled","oomObserved":true,"collectionStatus":"partial"}}`},
		{"unavailable", &memory.ResourceUsage{Memory: &memory.MemoryUsage{CollectionStatus: "unavailable", Reason: "no sample"}},
			`{"memory":{"collectionStatus":"unavailable","reason":"no sample"}}`},
		{"clear", nil, "null"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := newTestClient(t, func(req *http.Request) (*http.Response, error) {
				var body struct {
					Status map[string]any `json:"status"`
				}
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					t.Fatal(err)
				}
				var want any
				if err := json.Unmarshal([]byte(tc.want), &want); err != nil {
					t.Fatal(err)
				}
				if got, ok := body.Status["resourceUsage"]; !ok || !reflect.DeepEqual(got, want) {
					t.Fatalf("status=%v, want resourceUsage=%s", body.Status, tc.want)
				}
				return response(http.StatusOK, `{"metadata":{"uid":"u","resourceVersion":"8"},"status":{"resourceUsage":`+tc.want+`}}`), nil
			})
			got, err := client.UpdateJobStatus(context.Background(), job, JobStatus{ResourceUsage: tc.usage})
			if err != nil || !reflect.DeepEqual(got.Status.ResourceUsage, tc.usage) {
				t.Fatalf("response=%+v err=%v", got, err)
			}
		})
	}
}
