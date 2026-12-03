package filesigning

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"artifact-manager/pkg/signing"
)

func testManager(t *testing.T, workers int) *Manager {
	t.Helper()
	m, err := newManager(Config{Workers: workers, Timeout: time.Second}, &signing.FileSigner{}, filepath.Join(t.TempDir(), "signing"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := m.Close(); err != nil {
			t.Error(err)
		}
	})
	return m
}

func TestRequestCapacityAndCleanup(t *testing.T) {
	m := testManager(t, 1)
	m.waitTimeout = 20 * time.Millisecond
	r, err := m.Begin(context.Background(), "project", "job")
	if err != nil {
		t.Fatal(err)
	}
	f, err := r.CreateInput("kernel-module")
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if _, err := m.Begin(context.Background(), "project", "other"); !errors.Is(err, ErrBusy) {
		t.Fatalf("capacity: %v", err)
	}
	if err := r.Finish(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(m.root.Name(), r.dir)); !os.IsNotExist(err) {
		t.Fatal("request directory retained")
	}
	next, err := m.Begin(context.Background(), "project", "job")
	if err != nil {
		t.Fatal(err)
	}
	if next.dir == r.dir {
		t.Fatal("request directory reused")
	}
	if err := next.Finish(); err != nil {
		t.Fatal(err)
	}
	m.Stop()
	if _, err := m.Begin(context.Background(), "project", "job"); !errors.Is(err, ErrUnavailable) {
		t.Fatal("server shutdown must be retryable, not a Job rejection")
	}
}

func TestJobCleanupWaitsAndRetainsFence(t *testing.T) {
	m := testManager(t, 2)
	r, err := m.Begin(context.Background(), "project", "job")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	called := false
	err = m.CleanupJob(ctx, "project", "job", func() error { called = true; return nil })
	if !errors.Is(err, context.DeadlineExceeded) || called {
		t.Fatalf("delete did not wait: %v called=%v", err, called)
	}
	if !errors.Is(context.Cause(r.Context), ErrStopped) {
		t.Fatal("request not canceled")
	}
	if _, err := m.Begin(context.Background(), "project", "job"); !errors.Is(err, ErrStopped) {
		t.Fatalf("fence lost: %v", err)
	}
	other, err := m.Begin(context.Background(), "project", "other")
	if err != nil {
		t.Fatal("other Job blocked:", err)
	}
	other.Finish()
	r.Finish()
	err = m.CleanupJob(context.Background(), "project", "job", func() error { return errors.New("storage failure") })
	if err == nil {
		t.Fatal("storage failure ignored")
	}
	if _, err := m.Begin(context.Background(), "project", "job"); !errors.Is(err, ErrStopped) {
		t.Fatal("failed deletion removed fence")
	}
	if err := m.CleanupJob(context.Background(), "project", "job", func() error { called = true; return nil }); err != nil {
		t.Fatal(err)
	}
	next, err := m.Begin(context.Background(), "project", "job")
	if err != nil {
		t.Fatal(err)
	}
	next.Finish()
	if !called {
		t.Fatal("Job cleanup not executed")
	}
}

func TestQueuedRequestsResumeAndCancel(t *testing.T) {
	for _, action := range []string{"release", "cancel", "cleanup", "stop"} {
		t.Run(action, func(t *testing.T) {
			m := testManager(t, 1)
			first, err := m.Begin(context.Background(), "project", "active")
			if err != nil {
				t.Fatal(err)
			}
			defer first.Finish()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				r, err := m.Begin(ctx, "project", "queued")
				if err == nil {
					err = r.Finish()
				}
				done <- err
			}()
			deadline := time.Now().Add(time.Second)
			for {
				m.mu.Lock()
				count := len(m.active)
				m.mu.Unlock()
				if count == 2 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("request not queued")
				}
				time.Sleep(time.Millisecond)
			}
			entries, _ := filepath.Glob(filepath.Join(m.root.Name(), "request-*"))
			if len(entries) != 1 {
				t.Fatal("queued request allocated disk")
			}
			select {
			case err := <-done:
				t.Fatalf("contention rejected: %v", err)
			default:
			}
			var want error
			switch action {
			case "release":
				first.Finish()
			case "cancel":
				cancel()
				want = context.Canceled
			case "stop":
				m.Stop()
				want = ErrUnavailable
			case "cleanup":
				if err := m.CleanupJob(context.Background(), "project", "queued", func() error { return nil }); err != nil {
					t.Fatal(err)
				}
				want = ErrStopped
			}
			select {
			case err := <-done:
				if !errors.Is(err, want) {
					t.Fatalf("result=%v want=%v", err, want)
				}
			case <-time.After(time.Second):
				t.Fatal("queued request did not finish")
			}
			first.Finish()
			m.mu.Lock()
			count := len(m.active)
			m.mu.Unlock()
			if count != 0 || len(m.slots) != 0 {
				t.Fatal("admission leaked")
			}
		})
	}
}

func TestWaitingCapacityIsBounded(t *testing.T) {
	m := testManager(t, 1)
	first, err := m.Begin(context.Background(), "p", "j")
	if err != nil {
		t.Fatal(err)
	}
	defer first.Finish()
	done := make(chan error, queueCapacity)
	for range queueCapacity {
		go func() { _, err := m.Begin(context.Background(), "p", "waiting"); done <- err }()
	}
	deadline := time.Now().Add(time.Second)
	for {
		m.mu.Lock()
		count := len(m.active)
		m.mu.Unlock()
		if count == 1+queueCapacity {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("queue not full")
		}
		time.Sleep(time.Millisecond)
	}
	if _, err := m.Begin(context.Background(), "p", "overflow"); !errors.Is(err, ErrBusy) {
		t.Fatalf("queue overflow: %v", err)
	}
	m.Stop()
	for range queueCapacity {
		select {
		case err := <-done:
			if !errors.Is(err, ErrUnavailable) {
				t.Fatalf("shutdown: %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("shutdown left waiting request")
		}
	}
}

func TestRootOwnershipAndRestart(t *testing.T) {
	m := testManager(t, 1)
	if _, err := newManager(m.config, m.signer, m.root.Name()); err == nil {
		t.Fatal("second process acquired root")
	}
	root := m.root.Name()
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(root, "request-abandoned")
	if err := os.Mkdir(stale, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stale, "client.toml"), []byte("secret"), 0600); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "keep"), []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "request-link")); err != nil {
		t.Fatal(err)
	}
	next, err := newManager(m.config, m.signer, root)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	entries, _ := os.ReadDir(root)
	if len(entries) != 1 || entries[0].Name() != ".lock" {
		t.Fatal("orphan directories not cleaned")
	}
	if _, err := os.Stat(filepath.Join(outside, "keep")); err != nil {
		t.Fatal("cleanup followed symlink")
	}
}

func TestPendingCleanupBlocksAdmission(t *testing.T) {
	m := testManager(t, 1)
	// A closed root deterministically simulates a storage failure, including when tests run as root.
	root := m.root.Name()
	failed, err := m.Begin(context.Background(), "project", "job")
	if err != nil {
		t.Fatal(err)
	}
	m.root.Close()
	if err := failed.Finish(); err == nil {
		t.Fatal("cleanup failure was ignored")
	}
	if _, err := m.Begin(context.Background(), "project", "job"); !errors.Is(err, ErrStorage) {
		t.Fatalf("dirty root accepted: %v", err)
	}
	m.root, err = os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	r, err := m.Begin(context.Background(), "project", "job")
	if err != nil {
		t.Fatal(err)
	}
	r.Finish()
	if len(m.dirty) != 0 {
		t.Fatal("cleanup retry did not remove dirty marker")
	}
}
