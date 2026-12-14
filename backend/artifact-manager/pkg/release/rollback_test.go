package release

import (
	"artifact-manager/pkg/fileutil"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"artifact-manager/pkg/repository"
)

func TestRollbackBuildAndWithdraw(t *testing.T) {
	root := t.TempDir()
	repositories, err := repository.NewManager(root, repository.Config{WorkTTL: time.Hour}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	defer repositories.Stop()
	m := &Manager{root: root, repositories: repositories, records: map[string]*ReleaseRecord{}, running: map[string]bool{}}
	for _, name := range []string{"old", "latest"} {
		r := &ReleaseRecord{Project: "project", TargetArch: "arch", BuildName: name, State: ReleaseReady, ReleaseDigest: strings.Repeat("a", 64)}
		if err := m.persist(r); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(m.Path(r), "repodata"), 0750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(m.Path(r), "repodata/repomd.xml"), []byte("metadata"), 0640); err != nil {
			t.Fatal(err)
		}
		if err := fileutil.AtomicJSON(filepath.Join(m.Path(r), ".release.json"), releaseIndex{BuildName: name, RequestDigest: r.RequestDigest, ReleaseDigest: r.ReleaseDigest}); err != nil {
			t.Fatal(err)
		}
	}
	pointer := filepath.Join(root, "repositories/project/arch/current")
	if err := os.Symlink("releases/latest", pointer); err != nil {
		t.Fatal(err)
	}
	if done, err := m.DeleteBuild("project", "latest"); done || err == nil {
		t.Fatal("direct cleanup must still protect current")
	}
	for range 2 {
		if done, err := m.RollbackBuild("project", "latest", "arch", "old"); !done || err != nil {
			t.Fatalf("rollback: done=%v err=%v", done, err)
		}
	}
	if got, err := os.Readlink(pointer); err != nil || got != "releases/old" {
		t.Fatalf("current=%q %v", got, err)
	}
	if done, err := m.DeleteBuild("project", "latest"); !done || err != nil {
		t.Fatalf("cleanup: %v %v", done, err)
	}
	// Reconstruct manager caches to exercise retries after process restart and source cleanup.
	m = &Manager{root: root, repositories: repositories, records: map[string]*ReleaseRecord{}, running: map[string]bool{}}
	if err := m.recover(time.Hour); err != nil {
		t.Fatal(err)
	}
	if done, err := m.RollbackBuild("project", "latest", "arch", "old"); !done || err != nil {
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
