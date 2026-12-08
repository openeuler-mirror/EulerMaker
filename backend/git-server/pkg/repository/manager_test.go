package repository

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"k8s.io/klog/v2"

	"git-server/pkg/gitops"
	"git-server/pkg/storage"
)

type fakeGit struct {
	origin   string
	cloneErr error
	fetchErr error
}

func TestClonePathPreservesRepositoryKey(t *testing.T) {
	now := time.Now()
	m := &Manager{}
	key := "example.com/team/repo%2Bname.git"
	response := m.responseLocked(&state{Key: key, Available: true, SyncTime: &now})
	parsed, err := url.Parse(response.ClonePath)
	if err != nil || parsed.Path != "/git/"+key || response.ClonePath != "/git/example.com/team/repo%252Bname.git" {
		t.Fatalf("clone path does not preserve key: %q, %v", response.ClonePath, err)
	}
}

func TestCloneRepositoryWaitHonorsCancellation(t *testing.T) {
	s := &state{Available: true}
	s.operationLock.Lock()
	defer s.operationLock.Unlock()
	m := &Manager{states: map[string]*state{"example.com/repo.git": s}}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	started := time.Now()
	err := m.WithCloneRepository(ctx, "example.com/repo.git", func(string) error {
		t.Fatal("clone started while a writer held the repository")
		return nil
	})
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(started) > time.Second {
		t.Fatalf("waiting clone = %v after %s", err, time.Since(started))
	}
}

func (f *fakeGit) Clone(_ context.Context, remote gitops.Remote, destination, _ string) error {
	if f.cloneErr != nil {
		return f.cloneErr
	}
	f.origin = remote.URL
	return os.WriteFile(filepath.Join(destination, "HEAD"), []byte("ref: refs/heads/main\n"), 0600)
}
func (f *fakeGit) Fetch(context.Context, gitops.Remote, string, string) error { return f.fetchErr }
func (f *fakeGit) ValidateBare(context.Context, string) error                 { return nil }
func (f *fakeGit) Origin(context.Context, string) (string, error)             { return f.origin, nil }

func TestManagerSyncAndDelete(t *testing.T) {
	store, err := storage.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx, cancel := context.WithCancel(context.Background())
	client := &fakeGit{}
	manager, err := NewManager(ctx, store, client, ManagerConfig{Workers: 1, MaxRetries: 1, RetryBase: time.Millisecond, RetryMax: time.Millisecond, CleanupPeriod: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { manager.Run(ctx); close(done) }()

	origin := "https://example.com/team/repo.git"
	if _, err := manager.Sync(origin); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		response, found, _ := manager.Status(origin)
		return found && response.SyncTime != nil
	})
	if _, queued, err := manager.Delete(origin); err != nil || !queued {
		t.Fatalf("queued=%v err=%v", queued, err)
	}
	waitFor(t, func() bool {
		_, found, _ := manager.Status(origin)
		return !found
	})
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("manager did not stop")
	}
}

func TestManagerSyncCoalescesPendingRequest(t *testing.T) {
	store, err := storage.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	manager, err := NewManager(context.Background(), store, &fakeGit{}, ManagerConfig{
		Workers: 1, MaxRetries: 1, RetryBase: time.Millisecond, RetryMax: time.Millisecond,
		CleanupPeriod: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	origin := "https://example.com/team/repo.git"
	if _, err := manager.Sync(origin); err != nil {
		t.Fatal(err)
	}
	state := manager.states["example.com/team/repo.git"]
	revision := state.Revision
	state.RetryCount = 1
	state.Error = &RepositoryError{Code: "FetchFailed", Retryable: true}
	state.ResetBackoff = false

	response, err := manager.Sync(origin)
	if err != nil {
		t.Fatal(err)
	}
	if state.Revision != revision || state.RetryCount != 1 || state.Error == nil || state.ResetBackoff {
		t.Fatalf("pending sync was reset: state=%+v", state)
	}
	if response.RetryCount != 1 || response.Error == nil {
		t.Fatalf("response=%+v", response)
	}
	if manager.queue.Len() != 1 {
		t.Fatalf("queue length=%d, want 1", manager.queue.Len())
	}
}

func TestManagerSyncRecoversAfterExecutionFailure(t *testing.T) {
	for _, tc := range []struct {
		name     string
		existing bool
		exhaust  bool
	}{
		{name: "clone automatic retry"},
		{name: "fetch automatic retry", existing: true},
		{name: "clone after exhausted retries", exhaust: true},
		{name: "fetch after exhausted retries", existing: true, exhaust: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, err := storage.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			client := &fakeGit{}
			manager, err := NewManager(context.Background(), store, client, ManagerConfig{
				Workers: 1, MaxRetries: 1, RetryBase: time.Millisecond, RetryMax: time.Millisecond,
				CleanupPeriod: time.Hour,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer manager.queue.ShutDown()
			origin := "https://example.com/repo.git"
			sync := func() {
				t.Helper()
				if _, err := manager.Sync(origin); err != nil {
					t.Fatal(err)
				}
			}
			if tc.existing {
				sync()
				manager.processNext(context.Background())
			}
			failure := &gitops.OperationError{Code: "GitOperationFailed", Message: "unrecognized upstream failure", Retryable: true}
			client.cloneErr, client.fetchErr = failure, failure
			sync()
			manager.processNext(context.Background())
			s := manager.states["example.com/repo.git"]
			revision := s.Revision
			if !s.OperationPending || s.RetryCount != 1 || s.Error == nil || !s.Error.Retryable {
				t.Fatalf("execution failure did not schedule retry: %+v", s)
			}
			if tc.exhaust {
				manager.processNext(context.Background())
				if s.OperationPending || s.RetryCount != 1 || manager.queue.NumRequeues(s.Key) != 0 {
					t.Fatalf("retry budget did not terminate the cycle: %+v", s)
				}
				sync()
				if s.Revision <= revision {
					t.Fatal("new sync did not reactivate exhausted repository")
				}
			}
			client.cloneErr, client.fetchErr = nil, nil
			manager.processNext(context.Background())
			if s.OperationPending || s.Error != nil || s.RetryCount != 0 || s.SyncTime == nil || !s.Available {
				t.Fatalf("repository did not recover: %+v", s)
			}
			if !tc.exhaust && s.Revision != revision {
				t.Fatal("automatic recovery started a new sync cycle")
			}
		})
	}
}

func waitFor(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("condition was not satisfied")
}

func TestManagerFailureLogs(t *testing.T) {
	for _, tc := range []struct {
		name      string
		existing  bool
		retryable bool
		canceled  bool
	}{
		{name: "clone retry exhaustion", retryable: true},
		{name: "fetch retry exhaustion", existing: true, retryable: true},
		{name: "nonretryable failure"},
		{name: "shutdown cancellation", canceled: true},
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
			store, err := storage.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			client := &fakeGit{}
			manager, err := NewManager(context.Background(), store, client, ManagerConfig{
				Workers: 1, MaxRetries: 1, RetryBase: time.Millisecond, RetryMax: time.Millisecond,
				CleanupPeriod: time.Hour,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer manager.queue.ShutDown()
			origin := "ssh://private-user:private-password@example.com/team/repo.git"
			if tc.existing {
				if _, err := manager.Sync(origin); err != nil {
					t.Fatal(err)
				}
				manager.processNext(context.Background())
				if output.Len() != 0 {
					t.Fatalf("successful sync logged: %s", &output)
				}
			}
			failure := &gitops.OperationError{Code: "RemoteUnavailable", Message: "private-token private-stderr", Retryable: tc.retryable}
			client.cloneErr, client.fetchErr = failure, failure
			if _, err := manager.Sync(origin); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.canceled {
				cancel()
			}
			manager.processNext(ctx)
			if strings.Contains(output.String(), "Repository retries exhausted") {
				t.Fatalf("exhaustion logged before retry: %s", &output)
			}
			attempts := 1
			if tc.retryable {
				manager.processNext(ctx)
				attempts++
			}
			klog.Flush()
			logs := output.String()
			if tc.canceled {
				if logs != "" {
					t.Fatalf("shutdown logged as failure: %s", logs)
				}
				return
			}
			if strings.Count(logs, "Repository operation failed") != attempts ||
				strings.Contains(logs, "Repository retries exhausted") != tc.retryable {
				t.Fatalf("unexpected failure logs: %s", logs)
			}
			for _, field := range []string{`key="example.com/team/repo.git"`, `operation="Sync"`, `code="RemoteUnavailable"`, "retryCount=0", "maxRetries=1", "revision=", "duration="} {
				if !strings.Contains(logs, field) {
					t.Errorf("missing %s in logs: %s", field, logs)
				}
			}
			if tc.retryable && !strings.Contains(logs, "retryCount=1") {
				t.Errorf("missing final retry count: %s", logs)
			}
			for _, secret := range []string{origin, "private-user", "private-password", "private-token", "private-stderr"} {
				if strings.Contains(logs, secret) {
					t.Errorf("sensitive data logged: %s", secret)
				}
			}
			state := manager.states["example.com/team/repo.git"]
			if state.OperationPending || state.Error == nil || state.Error.Code != failure.Code {
				t.Fatalf("failure did not settle: %+v", state)
			}
		})
	}
}
