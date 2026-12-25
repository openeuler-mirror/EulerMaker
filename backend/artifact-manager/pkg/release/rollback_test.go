package release

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"artifact-manager/pkg/repository"
)

func TestReleaseHistorySurvivesRestartUntilBuildDeletion(t *testing.T) {
	root := t.TempDir()
	repositories, err := repository.NewManager(root, repository.Config{WorkTTL: time.Hour}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	defer repositories.Stop()
	seed := &Manager{root: root, records: map[string]*ReleaseRecord{}}
	for i, name := range []string{"old", "previous", "latest"} {
		r := &ReleaseRecord{
			Project: "project", TargetArch: "arch", BuildName: name, State: ReleaseReady,
			UpdatedAt: time.Now().UTC().AddDate(0, -3+i, 0),
		}
		writePreparedRelease(t, seed, r)
		if err := seed.persist(r); err != nil {
			t.Fatal(err)
		}
	}
	pointer := filepath.Join(root, "repositories/project/arch/current")
	if err := os.Symlink("releases/latest", pointer); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Workers: 1, QueueCapacity: 3, WorkTTL: time.Hour}
	m, err := NewManager(root, cfg, repositories, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Stop()
	if done, err := m.DeleteBuild("project", "latest"); done || err == nil {
		t.Fatal("direct cleanup must still protect current")
	}
	// Even the oldest release must remain available across successive Build deletions.
	for _, step := range []struct{ build, previous string }{{"latest", "previous"}, {"previous", "old"}} {
		for range 2 {
			if done, err := m.RollbackBuild("project", step.build, "arch", step.previous); !done || err != nil {
				t.Fatalf("rollback %s: done=%v err=%v", step.build, done, err)
			}
		}
		if got, err := os.Readlink(pointer); err != nil || got != "releases/"+step.previous {
			t.Fatalf("current=%q %v", got, err)
		}
		if done, err := m.DeleteBuild("project", step.build); !done || err != nil {
			t.Fatalf("cleanup %s: %v %v", step.build, done, err)
		}
		if _, ok, err := m.Get(step.build); err != nil || ok {
			t.Fatalf("deleted release %s: exists=%v err=%v", step.build, ok, err)
		}
	}
	// Retry after a restart with the deleted builds no longer on disk.
	m.Stop()
	m, err = NewManager(root, cfg, repositories, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Stop()
	if r, ok, err := m.Get("old"); err != nil || !ok || r.State != ReleaseReady {
		t.Fatalf("oldest release after restart: %+v, %v", r, err)
	}
	if done, err := m.RollbackBuild("project", "previous", "arch", "old"); !done || err != nil {
		t.Fatalf("restart retry: %v %v", done, err)
	}
	for range 2 {
		if done, err := m.RollbackBuild("project", "old", "arch", ""); !done || err != nil {
			t.Fatalf("withdrawal: %v %v", done, err)
		}
	}
	if _, err := os.Lstat(pointer); !os.IsNotExist(err) {
		t.Fatalf("current remains after withdrawal: %v", err)
	}
	if done, err := m.DeleteBuild("project", "old"); !done || err != nil {
		t.Fatalf("last cleanup: %v %v", done, err)
	}
	if err := repository.CheckBuildActive(root, "project", "latest"); err == nil {
		t.Fatal("late producers were not fenced")
	}
}

func TestRollbackPreservesOtherCurrentAndRequiresPreviousWhenNeeded(t *testing.T) {
	for _, current := range []string{"newer", "latest", ""} {
		t.Run(current, func(t *testing.T) {
			root := t.TempDir()
			repos, err := repository.NewManager(root, repository.Config{WorkTTL: time.Hour}, nil, "")
			if err != nil {
				t.Fatal(err)
			}
			defer repos.Stop()
			m := &Manager{root: root, repositories: repos, records: map[string]*ReleaseRecord{}, running: map[string]bool{}}
			dir := filepath.Join(root, "repositories/project/arch")
			if err := os.MkdirAll(dir, 0750); err != nil {
				t.Fatal(err)
			}
			if current != "" {
				if err := os.Symlink("releases/"+current, filepath.Join(dir, "current")); err != nil {
					t.Fatal(err)
				}
			}
			done, err := m.RollbackBuild("project", "latest", "arch", "missing")
			var typed *Error
			if current == "latest" && (done || !errors.As(err, &typed) || typed.Status != 409) {
				t.Fatalf("unexpected result: %v %v", done, err)
			}
			if current != "latest" && (!done || err != nil) {
				t.Fatalf("safe retry: %v %v", done, err)
			}
			want := ""
			if current != "" {
				want = "releases/" + current
			}
			if got, _ := os.Readlink(filepath.Join(dir, "current")); got != want {
				t.Fatal("pointer changed on rejected rollback")
			}
		})
	}
}
