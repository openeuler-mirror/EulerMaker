package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"ebs-runner/pkg/artifact"
	"ebs-runner/pkg/gateway"
	"ebs-runner/pkg/options"
)

func uidJob(name string) gateway.JobResource {
	return gateway.JobResource{
		Metadata: gateway.ObjectMeta{Namespace: "project", Name: name, UID: "uid-" + name},
		Status:   gateway.JobStatus{Runner: "runner-a", Phase: "Running"},
	}
}

func TestBuildUIDPoolConcurrentAllocation(t *testing.T) {
	cfg := options.Config{RootDir: t.TempDir(), BuildUIDStart: 20000, BuildUIDEnd: 20007}
	p, err := loadBuildUIDPool(cfg, "instance")
	if err != nil {
		t.Fatal(err)
	}
	acquired := make(chan buildUIDLease, 8)
	for i := range 8 {
		go func() {
			l, err := p.acquire(t.Context(), uidJob(fmt.Sprint(i)))
			if err != nil {
				t.Error(err)
			}
			acquired <- l
		}()
	}
	seen := make(map[uint32]bool)
	for range 8 {
		l := <-acquired
		if l.UID < 20000 || l.UID > 20007 || seen[l.UID] {
			t.Fatalf("invalid allocation: %+v", l)
		}
		seen[l.UID] = true
	}
	restored, err := loadBuildUIDPool(cfg, "instance")
	if err != nil {
		t.Fatal(err)
	}
	old, _ := p.lookup(localJobKey{"project", "0"})
	if got, err := restored.acquire(t.Context(), uidJob("0")); err != nil || got != old {
		t.Fatalf("lost reservation: %+v, %v", got, err)
	}
	replacement := uidJob("0")
	replacement.Metadata.UID = "replacement"
	if _, err := restored.acquire(t.Context(), replacement); err == nil {
		t.Fatal("reused a reservation by name alone")
	}
	synctest.Test(t, func(t *testing.T) {
		restored, err := loadBuildUIDPool(cfg, "instance")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := restored.acquire(t.Context(), uidJob("waiting")); err == nil || !strings.Contains(err.Error(), "BuildUIDExhausted") {
			t.Fatalf("full pool: %v", err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := restored.acquire(ctx, uidJob("waiting")); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel: %v", err)
		}
	})
	ready := make(chan buildUIDLease, 1)
	go func() {
		l, err := restored.acquire(t.Context(), uidJob("waiting"))
		if err != nil {
			t.Error(err)
		}
		ready <- l
	}()
	if err := restored.release(old); err != nil {
		t.Fatal(err)
	}
	next := <-ready
	if next.UID != old.UID || next.AllocationID == old.AllocationID {
		t.Fatalf("unexpected new reservation: %+v", next)
	}
	if err := restored.release(old); err != nil {
		t.Fatal(err)
	}
	if l, ok := restored.lookup(next.key()); !ok || l != next {
		t.Fatal("stale release freed a newer allocation")
	}
}

func TestBuildUIDRecoveryRejectsInvalidState(t *testing.T) {
	cfg := options.Config{RootDir: t.TempDir(), BuildUIDStart: 20000, BuildUIDEnd: 20000}
	p, err := loadBuildUIDPool(cfg, "instance")
	if err != nil {
		t.Fatal(err)
	}
	l, err := p.acquire(t.Context(), uidJob("job"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := loadBuildUIDPool(cfg, "different"); err == nil {
		t.Fatal("accepted foreign reservation")
	}
	if _, err := loadBuildUIDPool(options.Config{RootDir: cfg.RootDir}, "instance"); err == nil {
		t.Fatal("disabled pool with outstanding reservations")
	}
	if err := os.WriteFile(filepath.Join(p.dir, l.value()+".json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadBuildUIDPool(cfg, "instance"); err == nil {
		t.Fatal("accepted corrupt reservation")
	}
}

type uidRuntime struct {
	recoveryRuntime
	labels  map[string]string
	listErr error
}

func (r *uidRuntime) List(_ context.Context, filters map[string]string) ([]string, error) {
	if r.labels == nil || r.listErr != nil {
		return nil, r.listErr
	}
	return []string{"leftover"}, nil
}

func (r *uidRuntime) Labels(context.Context, string) (map[string]string, error) {
	return r.labels, nil
}

func TestBuildUIDReleaseAfterCleanup(t *testing.T) {
	for _, mode := range []string{"completed", "retained", "aborted", "lost-create-response", "lease-only", "blocked"} {
		t.Run(mode, func(t *testing.T) {
			cfg := options.Config{RootDir: t.TempDir(), Type: "ct", Name: "runner-a", BuildUIDStart: 20000, BuildUIDEnd: 20000}
			p, err := loadBuildUIDPool(cfg, "instance")
			if err != nil {
				t.Fatal(err)
			}
			job := uidJob("job")
			l, err := p.acquire(t.Context(), job)
			if err != nil {
				t.Fatal(err)
			}
			rt := &uidRuntime{}
			api := &workCleanupAPI{jobs: map[string]gateway.JobResource{}}
			a := &Agent{cfg: cfg, client: api, buildUIDs: p, containers: rt}
			a.cleanup = &artifact.CleanupManager{
				RootDir: cfg.RootDir, FailedRetention: 24 * time.Hour,
				OnCleaned: a.releaseCleanedBuildUID,
			}
			requireHeld := func() {
				t.Helper()
				if _, ok := p.lookup(l.key()); !ok {
					t.Fatal("released UID before cleanup was confirmed")
				}
			}
			switch mode {
			case "completed", "retained":
				_, key, ok := a.registerExecution(t.Context(), job)
				if !ok {
					t.Fatal("register execution")
				}
				if err := saveCompletion(cfg.RootDir, job, completionRecord{}); err != nil {
					t.Fatal(err)
				}
				a.cleanCompletion(job, mode == "retained")
				a.finishJob(key)
				if mode == "retained" {
					requireHeld()
					a.cleanup.Now = func() time.Time { return time.Now().Add(25 * time.Hour) }
					if err := a.cleanup.Sweep(); err != nil {
						t.Fatal(err)
					}
				}
			case "aborted":
				job.Status.Phase = "Aborted"
				api.jobs["project/job"] = job
				_, key, _ := a.registerExecution(t.Context(), job)
				a.sweepJobData(t.Context())
				requireHeld()
				a.cancelExecution(job.Metadata.UID)
				a.finishJob(key)
			case "lost-create-response":
				rt.labels = map[string]string{"ebs.io/runner": cfg.Name, "ebs.io/job-uid": l.JobUID,
					"ebs.io/project": l.Project, "ebs.io/job": l.JobName, "ebs.io/build-uid": "20001"}
				if err := a.recoverContainers(t.Context()); err == nil {
					t.Fatal("accepted mismatched container label")
				}
				rt.labels["ebs.io/build-uid"] = l.value()
				rt.listErr = errors.New("runtime unavailable")
				a.sweepJobData(t.Context())
				requireHeld()
				rt.listErr = nil
				a.sweepJobData(t.Context())
				if len(rt.removed) != 1 {
					t.Fatal("leftover container not removed")
				}
			case "blocked":
				path := filepath.Join(cfg.RootDir, "work")
				if err := os.WriteFile(path, nil, 0600); err != nil {
					t.Fatal(err)
				}
				a.sweepJobData(t.Context())
				requireHeld()
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				a.sweepJobData(t.Context())
			case "lease-only":
				job.Status.Phase = "Failed"
				api.jobs["project/job"] = job
				a.sweepJobData(t.Context())
			}
			if _, ok := p.lookup(l.key()); ok {
				t.Fatal("UID retained after cleanup")
			}
			if _, err := os.Stat(filepath.Join(p.dir, l.value()+".json")); !os.IsNotExist(err) {
				t.Fatalf("reservation not removed: %v", err)
			}
		})
	}
}
