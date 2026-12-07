package server

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"k8s.io/klog/v2"

	"git-server/pkg/command"
	"git-server/pkg/repository"
)

type fakeManager struct {
	ready        bool
	syncResponse repository.Response
	syncCalls    int
}

func (f *fakeManager) Ready() bool { return f.ready }
func (f *fakeManager) Sync(string) (repository.Response, error) {
	f.syncCalls++
	return f.syncResponse, nil
}
func (f *fakeManager) Status(string) (repository.Response, bool, error) {
	return f.syncResponse, f.syncResponse.SyncTime != nil, nil
}
func (f *fakeManager) Delete(string) (repository.Response, bool, error) {
	return repository.Response{}, false, nil
}
func (f *fakeManager) WithRepository(_ context.Context, _ string, fn func(string) error) error {
	return fn("/repository")
}

func TestSync(t *testing.T) {
	manager := &fakeManager{ready: true, syncResponse: repository.Response{Key: "example.com/repo.git"}}
	handler := New(manager, nil, 1024, nil)
	request := httptest.NewRequest(http.MethodPost, "/api/v1/repo/sync", bytes.NewBufferString(`{"origin_url":"https://example.com/repo.git"}`))
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusAccepted || manager.syncCalls != 1 {
		t.Fatalf("status=%d calls=%d body=%s", recorder.Code, manager.syncCalls, recorder.Body.String())
	}
}

func TestSyncedRepositoryResponses(t *testing.T) {
	now := time.Now().UTC()
	manager := &fakeManager{ready: true, syncResponse: repository.Response{
		Key: "example.com/repo%2Bname.git", ClonePath: "/git/example.com/repo%252Bname.git", SyncTime: &now,
	}}
	handler := New(manager, nil, 1024, nil)
	for _, tc := range []struct {
		operation string
		status    int
	}{{"sync", http.StatusAccepted}, {"status", http.StatusOK}} {
		t.Run(tc.operation, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/api/v1/repo/"+tc.operation,
				bytes.NewBufferString(`{"origin_url":"https://example.com/repo+name.git"}`))
			request.Header.Set("Content-Type", "application/json")
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, request)
			var body map[string]any
			if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if recorder.Code != tc.status || body["clone_path"] != manager.syncResponse.ClonePath ||
				body["sync_time"] != now.Format(time.RFC3339Nano) {
				t.Fatalf("status=%d body=%v", recorder.Code, body)
			}
		})
	}
}

func TestDecodeErrorWritesOneResponse(t *testing.T) {
	manager := &fakeManager{ready: true}
	handler := New(manager, nil, 1024, nil)
	request := httptest.NewRequest(http.MethodPost, "/api/v1/repo/sync", bytes.NewBufferString(`{"unknown":true}`))
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	var response ErrorResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil || response.Code != "InvalidRequest" {
		t.Fatalf("response=%#v err=%v body=%q", response, err, recorder.Body.String())
	}
}

func TestNotReadyBeforeDecode(t *testing.T) {
	handler := New(&fakeManager{}, nil, 1024, nil)
	request := httptest.NewRequest(http.MethodPost, "/api/v1/repo/status", bytes.NewBufferString("not-json"))
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
	}
}

func TestCommandFailureLogs(t *testing.T) {
	for _, tc := range []struct {
		name   string
		script string
		status int
		code   string
	}{
		{name: "start failure", status: http.StatusInternalServerError, code: "InternalError"},
		{name: "timeout", script: "printf private-stderr >&2\nexec /bin/sleep 30\n", status: http.StatusGatewayTimeout, code: "CommandTimeout"},
		{name: "success", script: "printf private-stdout\n", status: http.StatusOK},
		{name: "query failure", script: "printf private-stderr >&2\nexit 1\n", status: http.StatusUnprocessableEntity},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var output bytes.Buffer
			logging := klog.CaptureState()
			t.Cleanup(func() { klog.Flush(); logging.Restore() })
			flags := flag.NewFlagSet("logging-test", flag.ContinueOnError)
			klog.InitFlags(flags)
			for name, value := range map[string]string{"logtostderr": "false", "alsologtostderr": "false", "stderrthreshold": "FATAL", "one_output": "true"} {
				if err := flags.Set(name, value); err != nil {
					t.Fatal(err)
				}
			}
			klog.SetOutput(&output)
			bin := t.TempDir()
			t.Setenv("PATH", bin)
			if tc.script != "" {
				if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\n"+tc.script), 0700); err != nil {
					t.Fatal(err)
				}
			}
			handler := New(&fakeManager{ready: true}, command.New(200*time.Millisecond, 1024), 4096, nil)
			request := httptest.NewRequest(http.MethodPost, "/command", strings.NewReader(
				`{"repo":"ssh://private-user:private-password@example.com/repo.git","command":["git-show","private-argument"]}`))
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Authorization", "Bearer private-token")
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, request)
			if recorder.Code != tc.status {
				t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
			}
			klog.Flush()
			logs := output.String()
			if tc.code == "" {
				if logs != "" {
					t.Fatalf("ordinary query logged: %s", logs)
				}
				return
			}
			for _, field := range []string{"Git command failed", `command="git-show"`, `key="example.com/repo.git"`, `code="` + tc.code + `"`, "duration="} {
				if !strings.Contains(logs, field) {
					t.Errorf("missing %s: %s", field, logs)
				}
			}
			for _, secret := range []string{"private-user", "private-password", "private-argument", "private-token", "private-stderr", "private-stdout", bin} {
				if strings.Contains(logs, secret) {
					t.Errorf("sensitive data logged: %s", secret)
				}
			}
		})
	}
}
