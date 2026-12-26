package release

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestReleaseRecoveryClassifiesReadErrors(t *testing.T) {
	for _, cause := range []error{syscall.EIO, syscall.ESTALE, os.ErrPermission} {
		if !isReleaseStorageError(&os.PathError{Op: "read", Path: ".release.json", Err: cause}) {
			t.Errorf("classified %v as a content failure", cause)
		}
	}
}

func TestReleaseRecoveryPreservesRecordOnReadFailure(t *testing.T) {
	for _, tc := range []struct {
		state ReleaseState
		file  string
	}{
		{ReleaseReady, ".release.json"},
		{ReleasePrepared, ".release.json"},
		{ReleaseCreating, ".release.json"},
		{ReleasePrepared, "repodata/repomd.xml"},
		{ReleaseCreating, "repodata/repomd.xml"},
	} {
		t.Run(string(tc.state)+"/"+tc.file, func(t *testing.T) {
			m := &Manager{root: t.TempDir(), records: map[string]*ReleaseRecord{}}
			record := &ReleaseRecord{Project: "project", TargetArch: "arch", BuildName: "build", State: tc.state}
			writePreparedRelease(t, m, record)
			if tc.state == ReleaseCreating {
				record.ReleaseDigest = ""
			}
			if err := m.persist(record); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(m.Path(record), tc.file)
			if err := os.Chmod(path, 0); err != nil {
				t.Fatal(err)
			}
			if _, err := os.ReadFile(path); err == nil {
				t.Skip("test process can bypass file permissions")
			} else if !errors.Is(err, os.ErrPermission) {
				t.Fatal(err)
			}
			meta := m.recordMetaPath(record)
			before, err := os.ReadFile(meta)
			if err != nil {
				t.Fatal(err)
			}
			restarted := &Manager{root: m.root, records: map[string]*ReleaseRecord{}}
			if err := restarted.recover(time.Hour); !errors.Is(err, os.ErrPermission) {
				t.Fatalf("expected storage error, got %v", err)
			}
			after, err := os.ReadFile(meta)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatalf("recovery changed the release record: %s, %v", after, err)
			}
			if err := os.Chmod(path, 0640); err != nil {
				t.Fatal(err)
			}
			if err := restarted.recover(time.Hour); err != nil {
				t.Fatal(err)
			}
			want := ReleasePrepared
			if tc.state == ReleaseReady {
				want = ReleaseReady
			}
			got, ok, err := restarted.Get(record.BuildName)
			if err != nil || !ok || got.State != want || got.Failure != nil {
				t.Fatalf("recovery after storage repair: %+v, %v", got, err)
			}
		})
	}
}

func TestReleaseRecoveryPreservesCurrentReadyRecord(t *testing.T) {
	m := &Manager{root: t.TempDir(), records: map[string]*ReleaseRecord{}}
	completed := time.Unix(1700000000, 0).UTC()
	record := &ReleaseRecord{
		Project:     "project",
		TargetArch:  "arch",
		BuildName:   "build",
		State:       ReleaseReady,
		UpdatedAt:   completed,
		CompletedAt: &completed,
	}
	writePreparedRelease(t, m, record)
	if err := m.persist(record); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("releases/build", filepath.Join(m.releaseTargetDir(record), "current")); err != nil {
		t.Fatal(err)
	}
	path := m.recordMetaPath(record)
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	restarted := &Manager{root: m.root, records: map[string]*ReleaseRecord{}}
	if err := restarted.recover(time.Hour); err != nil {
		t.Fatal(err)
	}
	got, ok, err := restarted.Get(record.BuildName)
	if err != nil || !ok || got.State != ReleaseReady || got.CompletedAt == nil ||
		!got.CompletedAt.Equal(completed) || !got.UpdatedAt.Equal(record.UpdatedAt) {
		t.Fatalf("recovery changed Ready release: %+v, %v", got, err)
	}
	after, err := os.Stat(path)
	if err != nil || !os.SameFile(before, after) {
		t.Fatalf("recovery replaced Ready metadata: %v", err)
	}
}

func TestReleaseRecoveryRejectsMissingOrInvalidContent(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state ReleaseState
		code  string
	}{
		{"missing-index", ReleaseReady, "ReleaseContentMissing"},
		{"malformed-index", ReleasePrepared, "ReleaseContentInvalid"},
		{"symlink-in-release", ReleasePrepared, "ReleaseContentInvalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &Manager{root: t.TempDir(), records: map[string]*ReleaseRecord{}}
			record := &ReleaseRecord{Project: "project", TargetArch: "arch", BuildName: "build", State: tc.state}
			writePreparedRelease(t, m, record)
			if err := m.persist(record); err != nil {
				t.Fatal(err)
			}
			index := filepath.Join(m.Path(record), ".release.json")
			var err error
			switch tc.name {
			case "missing-index":
				err = os.Remove(index)
			case "malformed-index":
				err = os.WriteFile(index, []byte("{"), 0640)
			case "symlink-in-release":
				err = os.Symlink("repodata", filepath.Join(m.Path(record), "link"))
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := m.recover(time.Hour); err != nil {
				t.Fatal(err)
			}
			got, err := m.readRecord(record.BuildName)
			if err != nil || got == nil || got.State != ReleaseFailed || got.Failure == nil || got.Failure.Code != tc.code {
				t.Fatalf("expected Failed/%s, got %+v, %v", tc.code, got, err)
			}
		})
	}
}
