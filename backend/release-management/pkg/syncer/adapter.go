package syncer

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	ebsv1 "ebs-api/ebs/v1"
)

type Manifest struct {
	Path       string
	PackageRef string
	Data       []byte
}

type Change struct {
	Name   string             `json:"name"`
	Before *ebsv1.PackageRepo `json:"before,omitempty"`
	After  *ebsv1.PackageRepo `json:"after,omitempty"`
}

type Difference struct {
	Added    int      `json:"added"`
	Removed  int      `json:"removed"`
	Modified int      `json:"modified"`
	Changes  []Change `json:"changes,omitempty"`
}

func buildList(files []Manifest, defaultRef string) ([]ebsv1.PackageRepo, error) {
	repos := []ebsv1.PackageRepo{}
	total := 0
	needsDefaultRef := false
	if len(files) == 0 || len(files) > maxFiles {
		return nil, fmt.Errorf("manifest file count outside limits")
	}
	for _, file := range files {
		total += len(file.Data)
		if len(file.Data) > maxYAMLBytes || total > maxTotalBytes {
			return nil, fmt.Errorf("manifest size limit exceeded")
		}
		value, err := decodeYAML(file.Data)
		if err != nil {
			return nil, fmt.Errorf("manifest %s: %w", file.Path, err)
		}
		items, ok := value.(map[string]any)["packages"].([]any)
		if !ok {
			return nil, fmt.Errorf("manifest %s requires a packages array", file.Path)
		}
		if len(items) > 0 {
			if file.PackageRef == "" {
				needsDefaultRef = true
			} else if !validRef(file.PackageRef) {
				return nil, fmt.Errorf("manifest %s has invalid packageRef", file.Path)
			}
		}
		for _, item := range items {
			entry, ok := item.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("manifest %s contains an invalid package", file.Path)
			}
			name, ok := entry["name"].(string)
			if !ok || !safeName.MatchString(name) {
				return nil, fmt.Errorf("manifest %s contains an invalid package name", file.Path)
			}
			repos = append(repos, ebsv1.PackageRepo{Name: name, Ref: file.PackageRef})
			if len(repos) > 100000 {
				return nil, fmt.Errorf("manifest package entry limit exceeded")
			}
		}
	}
	repos, err := sortAndDeduplicate(repos)
	if err != nil {
		return nil, err
	}
	if needsDefaultRef && !validRef(defaultRef) {
		return nil, fmt.Errorf("Project defaultRef is required for packages without an explicit reference")
	}
	return repos, nil
}

func normalizeProjectRepos(repos []ebsv1.PackageRepo) ([]ebsv1.PackageRepo, error) {
	for _, r := range repos {
		if !safeName.MatchString(r.Name) {
			return nil, fmt.Errorf("invalid package name")
		}
		if r.URL != "" {
			if _, err := httpURL(r.URL); err != nil {
				return nil, fmt.Errorf("package %s requires an HTTP(S) URL", r.Name)
			}
		}
		if r.Ref != "" && !validRef(r.Ref) || r.CommitID != "" && !commitID.MatchString(r.CommitID) {
			return nil, fmt.Errorf("package %s has invalid ref or commitID", r.Name)
		}
	}
	return sortAndDeduplicate(repos)
}

// The manifest and Project response slices belong to this cycle and can be normalized in place.
func sortAndDeduplicate(repos []ebsv1.PackageRepo) ([]ebsv1.PackageRepo, error) {
	byName := func(a, b ebsv1.PackageRepo) int { return strings.Compare(a.Name, b.Name) }
	if !slices.IsSortedFunc(repos, byName) {
		slices.SortFunc(repos, byName)
	}
	repos = slices.Compact(repos)
	for i := 1; i < len(repos); i++ {
		if repos[i-1].Name == repos[i].Name {
			return nil, fmt.Errorf("conflicting package %s", repos[i].Name)
		}
	}
	return repos, nil
}

func digest(value any) string {
	data, _ := json.Marshal(value)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// Both inputs are sorted and unique by name, so changes are emitted in name order.
func difference(old, next []ebsv1.PackageRepo) Difference {
	d := Difference{}
	for len(old) > 0 || len(next) > 0 {
		switch {
		case len(next) == 0 || len(old) > 0 && old[0].Name < next[0].Name:
			before := old[0]
			d.Removed++
			d.Changes = append(d.Changes, Change{Name: before.Name, Before: &before})
			old = old[1:]
		case len(old) == 0 || next[0].Name < old[0].Name:
			after := next[0]
			d.Added++
			d.Changes = append(d.Changes, Change{Name: after.Name, After: &after})
			next = next[1:]
		default:
			if old[0] != next[0] {
				before, after := old[0], next[0]
				d.Modified++
				d.Changes = append(d.Changes, Change{Name: before.Name, Before: &before, After: &after})
			}
			old, next = old[1:], next[1:]
		}
	}
	return d
}
