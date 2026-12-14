package container

import (
	"testing"

	"ebs-runner/pkg/memory"
	v1 "github.com/containerd/cgroups/v3/cgroup1/stats"
	v2 "github.com/containerd/cgroups/v3/cgroup2/stats"
)

func TestContainerdMemoryCapabilities(t *testing.T) {
	tests := []struct {
		name        string
		metrics     any
		peak, count bool
	}{
		{"v2 supported zero OOM", &v2.Metrics{Memory: &v2.MemoryStat{Usage: 100, MaxUsage: 150, UsageLimit: 200}, MemoryEvents: &v2.MemoryEvents{}}, true, true},
		{"v2 old shim", &v2.Metrics{Memory: &v2.MemoryStat{Usage: 100, UsageLimit: 200}}, false, false},
		{"v1 missing peak", &v1.Metrics{Memory: &v1.MemoryStat{Usage: &v1.MemoryEntry{Usage: 100}}}, false, false},
		{"v1 unknown zero OOM", &v1.Metrics{Memory: &v1.MemoryStat{Usage: &v1.MemoryEntry{Usage: 100, Max: 150, Limit: 200}}, MemoryOomControl: &v1.MemoryOomControl{}}, true, false},
		{"v1 observed kills", &v1.Metrics{Memory: &v1.MemoryStat{Usage: &v1.MemoryEntry{Usage: 100, Max: 150, Limit: 200}}, MemoryOomControl: &v1.MemoryOomControl{OomKill: 2}}, true, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, err := containerdMemorySample(memory.Sample{}, tt.metrics)
			if err != nil || (s.PeakBytes != nil) != tt.peak || (s.OOMKills != nil) != tt.count {
				t.Fatalf("%+v %v", s, err)
			}
		})
	}
}
