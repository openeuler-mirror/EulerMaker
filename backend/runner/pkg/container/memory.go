package container

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"ebs-runner/pkg/memory"
	v1 "github.com/containerd/cgroups/v3/cgroup1/stats"
	v2 "github.com/containerd/cgroups/v3/cgroup2/stats"
	"github.com/containerd/typeurl/v2"
	"github.com/moby/moby/client"
)

type MemoryRuntime interface {
	Memory(context.Context, string) (memory.Sample, error)
}

func (d *Docker) Memory(ctx context.Context, id string) (memory.Sample, error) {
	var sample memory.Sample
	inspect, err := d.client.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		return sample, err
	}
	if state := inspect.Container.State; state != nil && state.OOMKilled {
		sample.OOMObserved = memory.Bool(true)
	}
	if state := inspect.Container.State; state != nil && !state.Running && sample.OOMObserved == nil {
		eventCtx, cancel := context.WithTimeout(ctx, time.Second)
		events := d.client.Events(eventCtx, client.EventsListOptions{
			Since: inspect.Container.Created, Until: time.Now().UTC().Format(time.RFC3339Nano),
			Filters: make(client.Filters).Add("container", id).Add("event", "oom").Add("type", "container"),
		})
		select {
		case _, ok := <-events.Messages:
			if ok {
				sample.OOMObserved = memory.Bool(true)
			}
		case <-events.Err:
		case <-eventCtx.Done():
		}
		cancel()
	}
	response, err := d.client.ContainerStats(ctx, id, client.ContainerStatsOptions{})
	if err != nil {
		return sample, err
	}
	defer response.Body.Close()
	// Pointers distinguish absent fields from valid zero measurements.
	var stats struct {
		Memory struct {
			Usage *uint64 `json:"usage"`
			Max   *uint64 `json:"max_usage"`
		} `json:"memory_stats"`
	}
	if err = json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&stats); err != nil {
		return sample, err
	}
	if stats.Memory.Usage == nil {
		return sample, errors.New("Docker memory sample unavailable")
	}
	sample.UsageBytes, sample.PeakBytes = stats.Memory.Usage, stats.Memory.Max
	if sample.PeakBytes != nil && *sample.PeakBytes < *sample.UsageBytes {
		sample.PeakBytes = nil
	}

	return sample, nil
}

func (r *Containerd) Memory(ctx context.Context, id string) (memory.Sample, error) {
	var sample memory.Sample
	c, err := r.client.LoadContainer(r.context(ctx), id)
	if err != nil {
		return sample, err
	}
	task, err := c.Task(r.context(ctx), nil)
	if err != nil {
		return sample, err
	}
	metric, err := task.Metrics(r.context(ctx))
	if err != nil {
		return sample, err
	}
	value, err := typeurl.UnmarshalAny(metric.Data)
	if err != nil {
		return sample, err
	}
	status, statusErr := task.Status(r.context(ctx))
	sample.Final = statusErr == nil && string(status.Status) == "stopped"
	return containerdMemorySample(sample, value)
}

func containerdMemorySample(sample memory.Sample, value any) (memory.Sample, error) {
	switch m := value.(type) {
	case *v1.Metrics:
		if m.Memory == nil || m.Memory.Usage == nil {
			return sample, errors.New("containerd v1 memory metrics unavailable")
		}
		sample.UsageBytes = memory.Uint(m.Memory.Usage.Usage)
		if m.Memory.Usage.Max > 0 {
			sample.PeakBytes = memory.Uint(m.Memory.Usage.Max)
		}
		// Proto3 zero cannot distinguish an unsupported kernel counter from zero kills.
		if m.MemoryOomControl != nil && m.MemoryOomControl.OomKill > 0 {
			sample.OOMKills = memory.Uint(m.MemoryOomControl.OomKill)
		}
	case *v2.Metrics:
		if m.Memory == nil {
			return sample, errors.New("containerd v2 memory metrics unavailable")
		}
		sample.UsageBytes = memory.Uint(m.Memory.Usage)
		if m.Memory.MaxUsage > 0 {
			sample.PeakBytes = memory.Uint(m.Memory.MaxUsage)
		}
		if m.MemoryEvents != nil {
			sample.OOMKills = memory.Uint(m.MemoryEvents.OomKill)
		}
	default:
		return sample, fmt.Errorf("unsupported containerd metrics %T", value)
	}

	return sample, nil
}
