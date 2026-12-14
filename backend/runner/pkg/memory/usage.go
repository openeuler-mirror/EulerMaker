// Package memory stores runtime observations independently of build artifacts.
package memory

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

type ResourceUsage struct {
	Memory *MemoryUsage `json:"memory,omitempty"`
}

type MemoryUsage struct {
	PeakBytes        *uint64 `json:"peakBytes,omitempty"`
	PeakSource       string  `json:"peakSource,omitempty"`
	OOMKills         *uint64 `json:"oomKills,omitempty"`
	OOMObserved      *bool   `json:"oomObserved,omitempty"`
	CollectionStatus string  `json:"collectionStatus"`
	Reason           string  `json:"reason,omitempty"`
}

type Sample struct {
	MemoryUsage
	UsageBytes *uint64
	Final      bool
}

type Record struct {
	Version     int         `json:"version"`
	Project     string      `json:"project"`
	Job         string      `json:"job"`
	UID         string      `json:"uid"`
	ContainerID string      `json:"containerID"`
	Finalized   bool        `json:"finalized"`
	Memory      MemoryUsage `json:"memory"`
}

func Uint(v uint64) *uint64 { return &v }
func Bool(v bool) *bool     { return &v }

func (r *Record) Observe(s Sample, err error) {
	m := &r.Memory
	if s.OOMObserved != nil && *s.OOMObserved {
		m.OOMObserved = Bool(true)
	}
	if s.OOMKills != nil {
		if m.OOMKills == nil || *s.OOMKills > *m.OOMKills {
			m.OOMKills = s.OOMKills
		}
		if *s.OOMKills > 0 {
			m.OOMObserved = Bool(true)
		}
	}
	peak, source := s.PeakBytes, "kernel"
	if peak == nil {
		peak, source = s.UsageBytes, "sampled"
	}
	if peak != nil {
		if m.PeakBytes == nil || *peak > *m.PeakBytes {
			m.PeakBytes, m.PeakSource = peak, source
		} else if source == "kernel" && *peak >= *m.PeakBytes {
			m.PeakSource = source
		}
	}
	m.CollectionStatus, m.Reason = "partial", "final or complete runtime metrics unavailable"
	if m.PeakBytes == nil && m.OOMKills == nil && m.OOMObserved == nil {
		m.CollectionStatus = "unavailable"
	}
	if err != nil {
		m.Reason = strings.ToValidUTF8(err.Error(), "?")
		if len(m.Reason) > 4096 {
			m.Reason = strings.ToValidUTF8(m.Reason[:4096], "")
		}
	}
	if err == nil && s.Final && s.PeakBytes != nil && m.PeakSource == "kernel" && s.OOMKills != nil {
		m.CollectionStatus, m.Reason = "complete", ""
	}
}

func Path(root, project, job, uid string) (string, error) {
	for _, part := range []string{project, job, uid} {
		if part == "" || part == "." || part == ".." || filepath.Base(part) != part {
			return "", fmt.Errorf("invalid memory record identity")
		}
	}
	return filepath.Join(root, "memory", project, job, uid+".json"), nil
}

func Load(root, project, job, uid string) (*Record, error) {
	path, err := Path(root, project, job, uid)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var r Record
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, err
	}
	if r.Version != 1 || r.Project != project || r.Job != job || r.UID != uid || r.ContainerID == "" {
		return nil, errors.New("invalid memory record identity")
	}
	return &r, nil
}

func Save(root string, r *Record) error {
	path, err := Path(root, r.Project, r.Job, r.UID)
	if err != nil {
		return err
	}
	if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".memory-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if err = json.NewEncoder(f).Encode(r); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
