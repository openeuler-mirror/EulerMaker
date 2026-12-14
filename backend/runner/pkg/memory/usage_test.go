package memory

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestObservationRetainsPeakAndUnknownCount(t *testing.T) {
	r := &Record{}
	r.Observe(Sample{UsageBytes: Uint(100)}, nil)
	r.Observe(Sample{UsageBytes: Uint(80)}, nil)
	r.Observe(Sample{}, errors.New("container disappeared"))
	if *r.Memory.PeakBytes != 100 || r.Memory.PeakSource != "sampled" || r.Memory.OOMKills != nil || r.Memory.CollectionStatus != "partial" {
		t.Fatalf("summary: %+v", r.Memory)
	}
	r.Observe(Sample{Final: true, MemoryUsage: MemoryUsage{PeakBytes: Uint(90), OOMKills: Uint(0)}}, nil)
	if r.Memory.CollectionStatus != "partial" || r.Memory.PeakSource != "sampled" {
		t.Fatalf("sampled peak marked complete: %+v", r.Memory)
	}
	r.Observe(Sample{Final: true, MemoryUsage: MemoryUsage{PeakBytes: Uint(120), OOMKills: Uint(0)}}, nil)
	if r.Memory.PeakSource != "kernel" || r.Memory.CollectionStatus != "complete" || r.Memory.OOMKills == nil || *r.Memory.OOMKills != 0 {
		t.Fatalf("final: %+v", r.Memory)
	}
}

func TestRecordPersistenceAndIdentity(t *testing.T) {
	root := t.TempDir()
	r := &Record{Version: 1, Project: "p", Job: "j", UID: "uid", ContainerID: "container", Memory: MemoryUsage{OOMKills: Uint(0)}}
	if err := Save(root, r); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(root, "p", "j", "uid")
	if err != nil || loaded.Memory.OOMKills == nil || *loaded.Memory.OOMKills != 0 {
		t.Fatalf("%+v %v", loaded, err)
	}
	if _, err := Path(root, "../p", "j", "uid"); err == nil {
		t.Fatal("accepted invalid identity")
	}
	path, _ := Path(root, "p", "j", "uid")
	if err := os.WriteFile(path, []byte(`{"version":1,"uid":"other"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(root, "p", "j", "uid"); err == nil {
		t.Fatal("accepted mismatched record")
	}
	if err := os.WriteFile(filepath.Join(root, "blocked"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := Save(filepath.Join(root, "blocked"), r); err == nil {
		t.Fatal("expected persistence failure")
	}
}
