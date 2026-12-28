package upload

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	"artifact-manager/pkg/fileutil"
)

func TestBeginUploadReservedPaths(t *testing.T) {
	s, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		category Category
		wantErr  string
		paths    []string
	}{
		{CategoryArtifact, "reserved upload path", []string{
			".uploads", ".uploads/file.tmp", "packages/../.uploads/file.tmp",
		}},
		{CategoryArtifact, "reserved quarantine path", []string{
			".quarantine", ".quarantine/file.corrupted", "packages/../.quarantine/file.corrupted",
		}},
		{CategoryArtifact, "reserved metadata path", []string{
			".artifacts", ".artifacts/example.json", ".artifacts/example.json.tmp-test", "packages/../.artifacts",
		}},
		{CategoryArtifact, "reserved manifest path", []string{
			".manifest.json", ".manifest.json/child", ".manifest.json.tmp-test", "packages/../.manifest.json",
		}},
		{CategoryArtifact, "reserved seal path", []string{
			".seal.json", ".seal.json/child", ".seal.json.tmp-test", "packages/../.seal.json",
		}},
		{CategoryArtifact, "reserved signing path", []string{
			".signed", ".signed/package.rpm", ".signing", ".signing/work.rpm", "packages/../.signed/package.rpm",
		}},
		{CategoryLog, "reserved log path", []string{
			"logs", "logs/combined.log", "logs/container.log", "logs/combined.log/child",
			"logs/container.log/child", "packages/../logs/combined.log",
			"logs/.combined.json", "logs/.combined.index.jsonl", "logs/.combined.json/child",
			"logs/.combined.index.jsonl/child", "packages/../logs/.combined.json", "logs/.combined.json.tmp-test",
		}},
	} {
		for _, path := range tc.paths {
			t.Run(path, func(t *testing.T) {
				_, _, err := s.BeginUpload("project", "job", "key", UploadMetadata{
					Category: tc.category, FileName: filepath.Base(path), RelativePath: path,
				}, 1024)
				if err == nil || err.Error() != tc.wantErr {
					t.Fatalf("upload to %q: got %v, want %s", path, err, tc.wantErr)
				}
			})
		}
	}
	if _, _, err := s.BeginUpload("project", "job", "custom", UploadMetadata{
		Category: CategoryLog, FileName: "custom.log", RelativePath: "logs/custom.log",
	}, 1024); err != nil {
		t.Fatalf("upload custom log: %v", err)
	}
}

func pendingJob(t *testing.T, s *Store, job string) *Artifact {
	t.Helper()
	a, _, err := s.BeginUpload("project", job, "key", UploadMetadata{
		Category: CategoryArtifact, FileName: "file", RelativePath: "file", Size: 3, SHA256: hashText("rpm"),
	}, 1024)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a crash after final-body rename but before metadata completion.
	if err := os.WriteFile(s.ArtifactPath(a), []byte("rpm"), 0640); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendLog("project", job, "runner", 0, []byte("log"), hashText("log"), 1<<20); err != nil {
		t.Fatal(err)
	}
	body, _, _ := s.LogPaths("project", job)
	appendTestFile(t, body, []byte("uncommitted"))
	return a
}

// A directory at the file path makes reads fail even when tests run as root.
func blockFileRead(t *testing.T, path string) func() {
	t.Helper()
	if err := os.Rename(path, path+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(path+".saved", path); err != nil {
			t.Fatal(err)
		}
	}
}

func TestArtifactListAndSealedRPMsUseFinalManifest(t *testing.T) {
	root := t.TempDir()
	s, pool := newSealTestStore(t, root, &sealTestSigner{key: "key"}, 2)
	_, b := sealUpload(t, s, "job", "packages/b.rpm")
	_, log := sealUpload(t, s, "job", "logs/build.log")
	_, a := sealUpload(t, s, "job", "packages/a.src.rpm")
	extra, _ := sealUpload(t, s, "job", "packages/extra.rpm")
	if _, err := s.GetSealedRPMs("project", "job", "key"); !errors.Is(err, ErrManifestNotReady) {
		t.Fatalf("unsealed Job: %v", err)
	}
	manifest, err := s.CompleteManifest(context.Background(), "project", "job", "runner", CompleteManifestRequest{
		Files: []ManifestFile{b, log, a},
	})
	if err != nil {
		t.Fatal(err)
	}
	pool.Close()
	s, err = NewStore(root)
	if err != nil {
		t.Fatal(err)
	}
	// First access reuses recovery's scan. Subsequent calls read only the listed RPM receipts.
	for range 2 {
		rpms, err := s.GetSealedRPMs("project", "job", "key")
		if err != nil || len(rpms) != 2 || rpms[0].ID != a.ArtifactID || rpms[1].ID != b.ArtifactID {
			t.Fatalf("sealed RPMs: %+v, %v", rpms, err)
		}
		list, err := s.ListArtifacts("project", "job", CategoryArtifact)
		if err != nil || len(list) != 3 {
			t.Fatalf("artifact list: %+v, %v", list, err)
		}
		want := map[string]Artifact{extra.ID: extra, rpms[0].ID: rpms[0], rpms[1].ID: rpms[1]}
		for _, got := range list {
			single, err := s.GetJobArtifact("project", "job", got.ID)
			if err != nil || !reflect.DeepEqual(single, &got) || !reflect.DeepEqual(got, want[got.ID]) {
				t.Fatalf("single=%+v list=%+v want=%+v err=%v", single, got, want[got.ID], err)
			}
		}
		for _, rpm := range rpms {
			if rpm.StorageKey != signedStorageKey("project", "job", rpm.ID) {
				t.Fatalf("expected signed copy: %+v", rpm)
			}
			if err := fileutil.VerifyFile(s.ArtifactPath(&rpm), rpm.Size, rpm.SHA256); err != nil {
				t.Fatal(err)
			}
		}
	}
	manifest.Digest = "invalid"
	if err := fileutil.AtomicJSON(s.manifestPath("project", "job"), manifest); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetJobArtifact("project", "job", extra.ID); !errors.Is(err, ErrInvalidManifest) {
		t.Fatalf("single read accepted corrupt manifest: %v", err)
	}
	if _, err := s.ListArtifacts("project", "job", ""); !errors.Is(err, ErrInvalidManifest) {
		t.Fatalf("list accepted corrupt manifest: %v", err)
	}
	if _, err := s.GetSealedRPMs("project", "job", "key"); !errors.Is(err, ErrInvalidManifest) {
		t.Fatalf("repository accepted corrupt manifest: %v", err)
	}
}

func TestSealedRPMsRequireCompletedReceipts(t *testing.T) {
	s, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a, f := sealUpload(t, s, "job", "packages/a.rpm")
	if _, err := s.CompleteManifest(context.Background(), "project", "job", "runner", CompleteManifestRequest{
		Files: []ManifestFile{f},
	}); err != nil {
		t.Fatal(err)
	}
	a.State = Failed
	if err := s.persistArtifact("project", "job", &a); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetSealedRPMs("project", "job", ""); !errors.Is(err, ErrSealedArtifactMissing) {
		t.Fatalf("failed receipt: %v", err)
	}
	if err := os.Remove(s.artifactMeta("project", "job", a.ID)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetSealedRPMs("project", "job", ""); !errors.Is(err, ErrSealedArtifactMissing) {
		t.Fatalf("missing receipt: %v", err)
	}
}

func TestPendingArtifactReadFailure(t *testing.T) {
	for _, scenario := range []string{"restart", "uncertain commit"} {
		t.Run(scenario, func(t *testing.T) {
			root := t.TempDir()
			s, err := NewStore(root)
			if err != nil {
				t.Fatal(err)
			}
			a := pendingJob(t, s, "job")
			restore := blockFileRead(t, s.ArtifactPath(a))
			if scenario == "restart" {
				s, err = NewStore(root)
				if err != nil {
					t.Fatal(err)
				}
			} else if !s.DeferUploadRecovery("project", "job", a) {
				t.Fatal("unreadable commit treated as uncommitted")
			}
			if _, err := s.GetJobArtifact("project", "job", a.ID); !errors.Is(err, ErrJobRecovery) {
				t.Fatalf("expected retryable recovery error: %v", err)
			}
			got, err := s.readArtifact("project", "job", a.ID)
			if err != nil || got.State != Pending || got.Failure != nil {
				t.Fatalf("pending artifact changed: %+v, %v", got, err)
			}
			if _, err := os.Stat(filepath.Join(filepath.Dir(s.ArtifactPath(a)), ".quarantine")); !os.IsNotExist(err) {
				t.Fatalf("unexpected quarantine: %v", err)
			}
			restore()
			got, err = s.GetJobArtifact("project", "job", a.ID)
			if err != nil || got.State != Completed || got.Failure != nil {
				t.Fatalf("recovery after storage repair: %+v, %v", got, err)
			}
		})
	}
}

func TestUploadReplayReadFailure(t *testing.T) {
	s, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a := pendingJob(t, s, "job")
	if err := s.completeArtifact("project", "job", a); err != nil {
		t.Fatal(err)
	}
	meta := UploadMetadata{Category: a.Category, FileName: a.FileName, RelativePath: a.RelativePath, Size: a.Size, SHA256: a.SHA256}
	restore := blockFileRead(t, s.ArtifactPath(a))
	if _, _, err := s.BeginUpload("project", "job", "key", meta, 1024); !errors.Is(err, ErrJobRecovery) {
		t.Fatalf("expected retryable replay error: %v", err)
	}
	got, err := s.readArtifact("project", "job", a.ID)
	if err != nil || got.State != Completed {
		t.Fatalf("replay reset completed artifact: %+v, %v", got, err)
	}
	restore()
	got, replay, err := s.BeginUpload("project", "job", "key", meta, 1024)
	if err != nil || !replay || got.ID != a.ID {
		t.Fatalf("replay after storage repair: %+v, %t, %v", got, replay, err)
	}
}

func TestFailedUploadPersistenceRecovery(t *testing.T) {
	s, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	meta := UploadMetadata{Category: CategoryArtifact, FileName: "file", RelativePath: "file", Size: 3, SHA256: hashText("rpm")}
	a, _, err := s.BeginUpload("project", "job", "key", meta, 1024)
	if err != nil {
		t.Fatal(err)
	}
	other := meta
	other.RelativePath = "other"
	live, _, err := s.BeginUpload("project", "job", "other", other, 1024)
	if err != nil {
		t.Fatal(err)
	}
	tmp := s.TemporaryUploadPath("project", "job", live.ID)
	if err := os.WriteFile(tmp, []byte("rpm"), 0600); err != nil {
		t.Fatal(err)
	}

	// Block the atomic rename even when the test runs as root.
	path := s.artifactMeta("project", "job", a.ID)
	if err := os.Rename(path, path+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if err := s.FailUpload("project", "job", a, "UploadTimeout", "upload timed out"); err == nil {
		t.Fatal("lost failure persistence error")
	}
	if _, _, err := s.BeginUpload("project", "job", "key", meta, 1024); !errors.Is(err, ErrJobRecovery) {
		t.Fatalf("recovery while storage unavailable: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".saved", path); err != nil {
		t.Fatal(err)
	}
	retry, replay, err := s.BeginUpload("project", "job", "key", meta, 1024)
	if err != nil || replay || retry.ID != a.ID {
		t.Fatalf("retry: %+v, replay=%t, err=%v", retry, replay, err)
	}
	for key, metadata := range map[string]UploadMetadata{"other": other, "key": meta} {
		if _, _, err := s.BeginUpload("project", "job", key, metadata, 1024); err == nil || err.Error() != "UploadInProgress" {
			t.Fatalf("active upload %s: %v", key, err)
		}
	}
	if err := s.CompleteUpload("project", "job", live, tmp); err != nil {
		t.Fatalf("concurrent upload interrupted: %v", err)
	}
}

func TestJobRecoveryOnFirstAccess(t *testing.T) {
	for _, operation := range []string{"artifact", "list", "manifest", "seal", "upload", "log", "content", "replay", "append", "complete"} {
		t.Run(operation, func(t *testing.T) {
			root := t.TempDir()
			s, err := NewStore(root)
			if err != nil {
				t.Fatal(err)
			}
			a := pendingJob(t, s, "job")
			other := pendingJob(t, s, "other")
			s, err = NewStore(root)
			if err != nil {
				t.Fatal(err)
			}
			before, err := s.readArtifact("project", "job", a.ID)
			if err != nil || before.State != Pending || len(s.recovered) != 0 {
				t.Fatalf("startup recovered Job: %+v, %v", before, err)
			}
			switch operation {
			case "artifact":
				_, err = s.GetJobArtifact("project", "job", a.ID)
			case "list":
				_, err = s.ListArtifacts("project", "job", "")
			case "manifest":
				_, err = s.GetManifest("project", "job")
				if os.IsNotExist(err) {
					err = nil
				}
			case "seal":
				_, err = s.CompleteManifest(context.Background(), "project", "job", "runner", CompleteManifestRequest{
					Files: []ManifestFile{{ArtifactID: a.ID, RelativePath: a.RelativePath, Category: a.Category, Size: a.Size, SHA256: a.SHA256}},
				})
			case "upload":
				_, _, err = s.BeginUpload("project", "job", "key", UploadMetadata{
					Category: a.Category, FileName: a.FileName, RelativePath: a.RelativePath, Size: a.Size, SHA256: a.SHA256,
				}, 1024)
			case "log":
				_, err = s.GetLog("project", "job")
			case "content":
				var f *os.File
				f, _, err = s.OpenLog("project", "job")
				if f != nil {
					f.Close()
				}
			case "replay":
				_, _, err = s.ReplayLog("project", "job", -1, 10)
			case "append":
				_, err = s.AppendLog("project", "job", "runner", 1, []byte("log"), hashText("log"), 1<<20)
			case "complete":
				_, err = s.CompleteLog("project", "job", "runner", CompleteLogRequest{
					Stream: "combined", LastSequence: 0, Size: 3, SHA256: hashText("log"),
				})
			}
			if err != nil {
				t.Fatal(err)
			}
			got, err := s.GetJobArtifact("project", "job", a.ID)
			if err != nil || got.State != Completed {
				t.Fatalf("artifact recovery: %+v, %v", got, err)
			}
			f, log, err := s.OpenLog("project", "job")
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			info, err := f.Stat()
			if err != nil || info.Size() != log.CommittedBytes {
				t.Fatalf("log recovery did not discard tail: %v, %v", info, err)
			}
			untouched, err := s.readArtifact("project", "other", other.ID)
			if err != nil || untouched.State != Pending || len(s.recovered) != 1 {
				t.Fatalf("unrelated Job recovered: %+v, %v", untouched, err)
			}
			body, _, _ := s.LogPaths("project", "other")
			if data, err := os.ReadFile(body); err != nil || string(data) != "loguncommitted" {
				t.Fatalf("unrelated log changed: %q, %v", data, err)
			}
		})
	}
}

func TestJobRecoveryFailureRetriesAndAllowsDeletion(t *testing.T) {
	root := t.TempDir()
	s, err := NewStore(root)
	if err != nil {
		t.Fatal(err)
	}
	a := pendingJob(t, s, "job")
	_, _, meta := s.LogPaths("project", "job")
	original, err := os.ReadFile(meta)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(meta, []byte("broken"), 0640); err != nil {
		t.Fatal(err)
	}
	s, err = NewStore(root)
	if err != nil {
		t.Fatalf("broken Job blocked startup: %v", err)
	}
	if _, err := s.GetLog("project", "missing"); !os.IsNotExist(err) || len(s.recovered) != 0 {
		t.Fatalf("missing Job retained a recovery marker: %v", err)
	}
	for range 2 {
		_, err := s.GetManifest("project", "job")
		if !errors.Is(err, ErrJobRecovery) || os.IsNotExist(err) || len(s.recovered) != 0 {
			t.Fatalf("recovery failure hidden/cached: %v", err)
		}
	}
	if _, err := s.AppendLog("project", "other", "runner", 0, []byte("ok"), hashText("ok"), 1<<20); err != nil {
		t.Fatalf("broken Job blocked another Job: %v", err)
	}
	if err := os.WriteFile(meta, original, 0640); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetJobArtifact("project", "job", a.ID)
	if err != nil || got.State != Completed {
		t.Fatalf("recovery did not retry after repair: %+v, %v", got, err)
	}
	if err := os.WriteFile(s.artifactMeta("project", "job", a.ID), []byte("broken"), 0640); err != nil {
		t.Fatal(err)
	}
	s, err = NewStore(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetLog("project", "job"); !errors.Is(err, ErrJobRecovery) {
		t.Fatalf("broken artifact metadata ignored: %v", err)
	}
	if err := s.DeleteJob("project", "job"); err != nil {
		t.Fatalf("corrupt metadata prevented deletion: %v", err)
	}
	if _, err := os.Stat(filepath.Dir(meta)); !os.IsNotExist(err) {
		t.Fatalf("deleted Job remains: %v", err)
	}
}

func TestConcurrentRecoveryDoesNotResetActiveUpload(t *testing.T) {
	root := t.TempDir()
	s, err := NewStore(root)
	if err != nil {
		t.Fatal(err)
	}
	m := UploadMetadata{Category: CategoryArtifact, FileName: "file", RelativePath: "file", Size: 3, SHA256: hashText("rpm")}
	a, _, err := s.BeginUpload("project", "job", "key", m, 1024)
	if err != nil {
		t.Fatal(err)
	}
	tmp := s.TemporaryUploadPath("project", "job", a.ID)
	if err := os.WriteFile(tmp, []byte("interrupted"), 0600); err != nil {
		t.Fatal(err)
	}
	s, err = NewStore(root)
	if err != nil {
		t.Fatal(err)
	}
	unlock := s.lockJob("project", "job")
	var once sync.Once
	release := func() { once.Do(unlock) }
	defer release()
	results := make(chan error, 8)
	for range cap(results) {
		go func() {
			got, _, err := s.BeginUpload("project", "job", "key", m, 1024)
			if err == nil {
				err = os.WriteFile(s.TemporaryUploadPath("project", "job", got.ID), []byte("rpm"), 0600)
			}
			results <- err
		}()
	}
	waitJobLockRefs(t, s, "project", "job", cap(results)+1)
	if _, err := s.AppendLog("project", "other", "runner", 0, []byte("ok"), hashText("ok"), 1<<20); err != nil {
		t.Fatal(err)
	}
	release()
	successes := 0
	for range cap(results) {
		err := <-results
		if err == nil {
			successes++
		} else if err.Error() != "UploadInProgress" {
			t.Fatal(err)
		}
	}
	if successes != 1 {
		t.Fatalf("recovery reset active reservation: successful uploads=%d", successes)
	}
	if err := fileutil.VerifyFile(tmp, m.Size, m.SHA256); err != nil {
		t.Fatalf("active temporary body removed: %v", err)
	}
	if err := s.CompleteUpload("project", "job", a, tmp); err != nil {
		t.Fatal(err)
	}
}
