package container

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"ebs-runner/pkg/memory"
)

type memoryRuntime struct {
	ManagedRuntime
	root    string
	labels  map[string]string
	removed bool
}

func (f *memoryRuntime) Create(_ context.Context, s Spec) (string, error) {
	f.labels = s.Labels
	return "id", nil
}

func (f *memoryRuntime) Labels(context.Context, string) (map[string]string, error) {
	return f.labels, nil
}

func (f *memoryRuntime) Memory(context.Context, string) (memory.Sample, error) {
	return memory.Sample{Final: true, MemoryUsage: memory.MemoryUsage{PeakBytes: memory.Uint(120), OOMKills: memory.Uint(2)}}, nil
}

func (f *memoryRuntime) Remove(context.Context, string) error {
	r, err := memory.Load(f.root, "p", "j", "uid")
	if err != nil {
		return err
	}
	if r == nil || !r.Finalized {
		panic("removed before persistence")
	}
	f.removed = true
	return nil
}

func TestMemorySavedBeforeRemovalAndRecovered(t *testing.T) {
	root := t.TempDir()
	f := &memoryRuntime{root: root}
	m := WithMemory(f, root)
	_, err := m.Create(context.Background(), Spec{Labels: map[string]string{"ebs.io/project": "p", "ebs.io/job": "j", "ebs.io/job-uid": "uid"}})
	if err != nil {
		t.Fatal(err)
	}
	// A fresh wrapper simulates a Runner restart without an in-memory observation.
	m = WithMemory(f, root)
	if err := m.Remove(context.Background(), "id"); err != nil {
		t.Fatal(err)
	}
	r, err := memory.Load(root, "p", "j", "uid")
	if err != nil || !f.removed || r.Memory.OOMKills == nil || *r.Memory.OOMKills != 2 {
		t.Fatalf("record=%+v error=%v", r, err)
	}
}

func TestMonitoredRemoveMissingDockerContainer(t *testing.T) {
	runtime := dockerTestRuntime(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1.44/containers/job/json" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"message":"No such container: job"}`)
	})
	// After restart, removal first inspects the container to recover its memory record.
	m := WithMemory(runtime, t.TempDir())
	if err := m.Remove(t.Context(), "job"); err != nil {
		t.Fatal(err)
	}
}

func TestMemoryWriteFailureRetainsContainer(t *testing.T) {
	root := t.TempDir()
	f := &memoryRuntime{root: root}
	m := WithMemory(f, root)
	_, err := m.Create(context.Background(), Spec{Labels: map[string]string{"ebs.io/project": "p", "ebs.io/job": "j", "ebs.io/job-uid": "uid"}})
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "memory")
	if err := os.Rename(dir, dir+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, nil, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := m.Remove(ctx, "id"); err == nil || f.removed {
		t.Fatal("removed without durable statistics")
	}
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(dir+".saved", dir); err != nil {
		t.Fatal(err)
	}
	if err := m.Remove(context.Background(), "id"); err != nil {
		t.Fatal(err)
	}
}

func TestDockerMemoryIntegration(t *testing.T) {
	image := os.Getenv("EBS_TEST_DOCKER_MEMORY_IMAGE")
	if image == "" {
		t.Skip("set EBS_TEST_DOCKER_MEMORY_IMAGE to an existing image with /bin/sh")
	}
	runtime, err := NewDocker()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	monitored := WithMemory(runtime, root)
	defer monitored.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	id, err := monitored.Create(ctx, Spec{Name: fmt.Sprintf("ebs-memory-test-%d", time.Now().UnixNano()), Image: image, MemoryLimit: 128 << 20,
		Entrypoint: "/bin/sh", Args: []string{"-c", "sleep 4"}, Labels: map[string]string{"ebs.io/project": "p", "ebs.io/job": "j", "ebs.io/job-uid": "uid"}})
	if err != nil {
		t.Fatal(err)
	}
	defer monitored.Remove(ctx, id)
	if err := monitored.Start(ctx, id); err != nil {
		t.Fatal(err)
	}
	if code, err := monitored.Wait(ctx, id); err != nil || code != 0 {
		t.Fatalf("exit=%d err=%v", code, err)
	}
	if err := monitored.Finalize(ctx, id); err != nil {
		t.Fatal(err)
	}
	record, err := memory.Load(root, "p", "j", "uid")
	if err != nil || record == nil {
		t.Fatalf("record=%+v err=%v", record, err)
	}
	if !record.Finalized || record.Memory.PeakBytes == nil || record.Memory.OOMKills != nil {
		t.Fatalf("record=%+v", record)
	}
	t.Logf("memory=%+v peak=%d", record.Memory, *record.Memory.PeakBytes)
}
