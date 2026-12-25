package container

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"ebs-runner/pkg/memory"
)

// Monitored retains per-execution observations before the runtime destroys tasks.
type Monitored struct {
	ManagedRuntime
	root    string
	mu      sync.Mutex
	records map[string]*observation
}

type observation struct {
	mu      sync.Mutex
	record  *memory.Record
	cancel  context.CancelFunc
	done    chan struct{}
	stopped bool
}

func WithMemory(runtime ManagedRuntime, root string) *Monitored {
	m := &Monitored{ManagedRuntime: runtime, root: root, records: make(map[string]*observation)}
	if r, ok := runtime.(*Containerd); ok {
		r.beforeDelete = m.Finalize
	}
	return m
}

func (m *Monitored) Create(ctx context.Context, spec Spec) (string, error) {
	id, err := m.ManagedRuntime.Create(ctx, spec)
	if err != nil {
		return id, err
	}
	r := &memory.Record{Version: 1, Project: spec.Labels["ebs.io/project"], Job: spec.Labels["ebs.io/job"], UID: spec.Labels["ebs.io/job-uid"], ContainerID: id}
	r.Memory.CollectionStatus = "unavailable"
	r.Memory.Reason = "container has not produced a memory sample"
	o := &observation{record: r}
	m.mu.Lock()
	m.records[id] = o
	m.mu.Unlock()
	if err := memory.Save(m.root, r); err != nil {
		log.Printf("checkpoint initial container %s memory: %v", id, err)
	}
	return id, nil
}

func (m *Monitored) observation(ctx context.Context, id string) (*observation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if o := m.records[id]; o != nil {
		return o, nil
	}
	labels, err := m.ManagedRuntime.Labels(ctx, id)
	if err != nil {
		return nil, err
	}
	r, err := memory.Load(m.root, labels["ebs.io/project"], labels["ebs.io/job"], labels["ebs.io/job-uid"])
	if err != nil {
		return nil, err
	}
	if r == nil || r.ContainerID != id {
		r = &memory.Record{Version: 1, Project: labels["ebs.io/project"], Job: labels["ebs.io/job"], UID: labels["ebs.io/job-uid"], ContainerID: id}
	}
	o := &observation{record: r}
	m.records[id] = o
	return o, nil
}

func (m *Monitored) Start(ctx context.Context, id string) error {
	if err := m.ManagedRuntime.Start(ctx, id); err != nil {
		return err
	}
	o, err := m.observation(ctx, id)
	if err != nil {
		return err
	}
	o.mu.Lock()
	// A short-lived containerd task can exit before Start returns.
	if o.stopped || o.record.Finalized {
		o.mu.Unlock()
		return nil
	}
	sampleCtx, cancel := context.WithCancel(context.Background())
	o.cancel, o.done = cancel, make(chan struct{})
	done := o.done
	o.mu.Unlock()
	go func() {
		defer close(done)
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for {
			m.sample(sampleCtx, id, o, false)
			select {
			case <-sampleCtx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return nil
}

func (m *Monitored) sample(ctx context.Context, id string, o *observation, final bool) {
	readCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var s memory.Sample
	var err error
	if runtime, ok := m.ManagedRuntime.(MemoryRuntime); ok {
		s, err = runtime.Memory(readCtx, id)
	} else {
		err = errors.New("runtime memory metrics unsupported")
	}
	s.Final = final && s.Final && err == nil
	o.record.Observe(s, err)
	if !final {
		if err := memory.Save(m.root, o.record); err != nil {
			log.Printf("checkpoint container %s memory: %v", id, err)
		}
	}
}

func (o *observation) stop() {
	o.mu.Lock()
	o.stopped = true
	cancel, done := o.cancel, o.done
	o.mu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
}

func (m *Monitored) Finalize(ctx context.Context, id string) error {
	o, err := m.observation(ctx, id)
	if err != nil {
		return err
	}
	o.stop()
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.record.Finalized {
		return nil
	}
	m.sample(ctx, id, o, true)
	o.record.Finalized = true
	for {
		if err = memory.Save(m.root, o.record); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			o.record.Finalized = false
			return fmt.Errorf("persist final memory record: %w", err)
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func (m *Monitored) Remove(ctx context.Context, id string) error {
	if err := m.Finalize(ctx, id); err != nil {
		// A recovered container can disappear before its labels are read.
		return ignoreContainerNotFound(err)
	}
	if err := m.ManagedRuntime.Remove(ctx, id); err != nil {
		return err
	}
	m.mu.Lock()
	delete(m.records, id)
	m.mu.Unlock()
	return nil
}

func (m *Monitored) Close() error {
	m.mu.Lock()
	observations := make([]*observation, 0, len(m.records))
	for _, o := range m.records {
		observations = append(observations, o)
	}
	m.mu.Unlock()
	for _, o := range observations {
		o.stop()
	}
	return m.ManagedRuntime.Close()
}
