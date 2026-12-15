package runner

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"ebs-runner/pkg/artifact"
	"ebs-runner/pkg/gateway"
	"ebs-runner/pkg/options"
)

type buildUIDLease struct {
	InstanceID   string `json:"instanceID"`
	Project      string `json:"project"`
	JobName      string `json:"jobName"`
	JobUID       string `json:"jobUID"`
	UID          uint32 `json:"buildUID"`
	AllocationID string `json:"allocationID"`
}

func (l buildUIDLease) key() localJobKey {
	return localJobKey{l.Project, l.JobName}
}

func (l buildUIDLease) value() string {
	return strconv.FormatUint(uint64(l.UID), 10)
}

// Keep only occupied IDs in memory. Each host reserves a disjoint range per Runner.
type buildUIDPool struct {
	dir, instanceID string
	start, end      uint32
	mu              sync.Mutex
	byJob           map[localJobKey]buildUIDLease
	used            map[uint32]bool
	changed         chan struct{}
}

func loadBuildUIDPool(cfg options.Config, instanceID string) (*buildUIDPool, error) {
	dir := filepath.Join(cfg.RootDir, "build-uids")
	if cfg.BuildUIDStart != 0 {
		if err := os.Mkdir(dir, 0700); err != nil && !os.IsExist(err) {
			return nil, err
		}
		if err := syncDirectory(cfg.RootDir); err != nil {
			return nil, err
		}
	}
	info, err := os.Lstat(dir)
	if os.IsNotExist(err) && cfg.BuildUIDStart == 0 {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode().Perm() != 0700 {
		return nil, fmt.Errorf("%s must be a private directory (0700)", dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	p := &buildUIDPool{
		dir:        dir,
		instanceID: instanceID,
		start:      cfg.BuildUIDStart,
		end:        cfg.BuildUIDEnd,
		byJob:      make(map[localJobKey]buildUIDLease),
		used:       make(map[uint32]bool),
		changed:    make(chan struct{}),
	}
	seen := make(map[string]bool)
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		if strings.HasPrefix(entry.Name(), ".pending-") && entry.Type().IsRegular() {
			if err := os.Remove(path); err != nil {
				return nil, err
			}
			continue
		}
		l, err := readBuildUIDLease(path)
		if err != nil {
			return nil, err
		}
		if l.InstanceID != instanceID || l.UID < p.start || l.UID > p.end || l.UID == 0 || entry.Name() != l.value()+".json" ||
			!artifact.ValidLocalPathSegment(l.Project) || !artifact.ValidLocalPathSegment(l.JobName) ||
			!artifact.ValidLocalPathSegment(l.JobUID) || l.AllocationID == "" || seen[l.JobUID] || p.byJob[l.key()].UID != 0 {
			return nil, fmt.Errorf("invalid or conflicting build UID reservation %s; check instance and --build-uid-range", path)
		}
		p.byJob[l.key()], p.used[l.UID], seen[l.JobUID] = l, true, true
	}
	if p.start == 0 {
		return nil, nil
	}
	return p, nil
}

func readBuildUIDLease(path string) (buildUIDLease, error) {
	var l buildUIDLease
	info, err := os.Lstat(path)
	if err != nil {
		return l, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		return l, fmt.Errorf("invalid build UID reservation file %s", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return l, err
	}
	if err := json.Unmarshal(data, &l); err != nil {
		return l, fmt.Errorf("decode %s: %w", path, err)
	}
	return l, nil
}

func (p *buildUIDPool) lookup(key localJobKey) (buildUIDLease, bool) {
	if p == nil {
		return buildUIDLease{}, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	l, ok := p.byJob[key]
	return l, ok
}

func (p *buildUIDPool) keys() []localJobKey {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	keys := make([]localJobKey, 0, len(p.byJob))
	for key := range p.byJob {
		keys = append(keys, key)
	}
	return keys
}

func (p *buildUIDPool) acquire(ctx context.Context, job gateway.JobResource) (buildUIDLease, error) {
	if err := artifact.ValidateJobIdentity(job); err != nil {
		return buildUIDLease{}, err
	}
	if !artifact.ValidLocalPathSegment(job.Metadata.UID) {
		return buildUIDLease{}, errors.New("invalid Job UID for build UID reservation")
	}
	key := localJobKey{job.Metadata.Namespace, job.Metadata.Name}
	wait, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	p.mu.Lock()
	defer p.mu.Unlock()
	for {
		if err := wait.Err(); err != nil {
			if ctx.Err() != nil {
				return buildUIDLease{}, ctx.Err()
			}
			return buildUIDLease{}, fmt.Errorf("BuildUIDExhausted: no available UID in %d-%d", p.start, p.end)
		}
		if l, ok := p.byJob[key]; ok {
			if l.JobUID != job.Metadata.UID {
				return buildUIDLease{}, errors.New("build UID reserved by another Job")
			}
			if current, err := readBuildUIDLease(filepath.Join(p.dir, l.value()+".json")); err != nil || current != l {
				return buildUIDLease{}, fmt.Errorf("missing or changed reservation for build UID %d", l.UID)
			}
			return l, nil
		}
		for uid := p.start; uid <= p.end; uid++ {
			if p.used[uid] {
				continue
			}
			l := buildUIDLease{
				InstanceID:   p.instanceID,
				Project:      key.project,
				JobName:      key.name,
				JobUID:       job.Metadata.UID,
				UID:          uid,
				AllocationID: rand.Text(),
			}
			if err := p.persist(l); err != nil {
				return buildUIDLease{}, err
			}
			p.byJob[key], p.used[uid] = l, true
			return l, nil
		}
		changed := p.changed
		p.mu.Unlock()
		select {
		case <-changed:
		case <-wait.Done():
		}
		p.mu.Lock()
	}
}

func (p *buildUIDPool) persist(l buildUIDLease) error {
	f, err := os.CreateTemp(p.dir, ".pending-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := json.NewEncoder(f).Encode(l); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	path := filepath.Join(p.dir, l.value()+".json")
	if err := os.Link(f.Name(), path); err != nil {
		return err
	}
	if err := syncDirectory(p.dir); err != nil {
		return errors.Join(err, os.Remove(path))
	}
	return nil
}

func (p *buildUIDPool) release(l buildUIDLease) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.byJob[l.key()] != l {
		return nil // A delayed callback must not release a newer allocation.
	}
	path := filepath.Join(p.dir, l.value()+".json")
	current, err := readBuildUIDLease(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err == nil {
		if current != l {
			return fmt.Errorf("build UID reservation changed: %s", path)
		}
		if err := os.Remove(path); err != nil {
			return err
		}
	}
	if err := syncDirectory(p.dir); err != nil {
		return err
	}
	delete(p.used, l.UID)
	delete(p.byJob, l.key())
	close(p.changed)
	p.changed = make(chan struct{})
	return nil
}

func (a *Agent) reserveBuildUID(ctx context.Context, job gateway.JobResource) (string, error) {
	if a.buildUIDs == nil {
		return "", nil
	}
	l, err := a.buildUIDs.acquire(ctx, job)
	if err != nil {
		log.Printf("reserve build UID for %s/%s: %v", job.Metadata.Namespace, job.Metadata.Name, err)
		return "", err
	}
	return l.value(), nil
}

// Called by background retention and disk-pressure cleanup. Active executions
// and the terminal sweep perform their own release check under the same exclusion.
func (a *Agent) releaseCleanedBuildUID(project, name string) {
	key := localJobKey{project, name}
	if !a.beginJobCleanup(key) {
		return
	}
	defer a.endJobCleanup(key)
	if l, ok := a.buildUIDs.lookup(key); ok {
		a.tryReleaseBuildUID(l)
	}
}

// Return true if no local data remains, even when runtime confirmation needs a retry.
func (a *Agent) tryReleaseBuildUID(l buildUIDLease) bool {
	if current, ok := a.buildUIDs.lookup(l.key()); !ok || current != l {
		return false
	}
	marker := filepath.Join(a.cfg.RootDir, "cleanup", l.Project, l.JobName+".json")
	paths := []string{marker, marker + ".tmp"}
	for _, dir := range []string{"work", "results", "logs", "uploads", "executions"} {
		paths = append(paths, filepath.Join(a.cfg.RootDir, dir, l.Project, l.JobName))
	}
	for _, path := range paths {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			if err != nil {
				log.Printf("check build UID %d cleanup: %v", l.UID, err)
			}
			return false
		}
	}
	err := a.removeBuildContainers(context.Background(), l)
	if err == nil {
		err = a.buildUIDs.release(l)
	}
	if err != nil {
		log.Printf("retain build UID %d for %s/%s: %v", l.UID, l.Project, l.JobName, err)
	}
	return true
}
