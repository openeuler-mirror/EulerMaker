// rpmrepo.go selects RPM providers and checks dependency availability.
package rpmver

import (
	"maps"
	"sort"
	"strings"

	ebsv1 "ebs-api/ebs/v1"
)

// ProviderSelection contains the selected provider, normalized RPM name, and selection reason.
type ProviderSelection struct {
	Provider ProvideEntry
	RPMName  string
	Reason   SelectionReason
}

type SelectionReason string

const (
	SelectionSingle         SelectionReason = "Single"
	SelectionPrefer         SelectionReason = "Prefer"
	SelectionHighestVersion SelectionReason = "HighestVersion"
)

// FindProvider searches the RpmRepo layer first, then bootstrap layers in order, and returns the first matching
// provider.
func (s *RpmMetaSources) FindProvider(
	name string,
	constraint ebsv1.VersionConstraint,
	prefer []string,
) (ProviderSelection, bool) {
	for _, src := range s.layers() {
		if selected := GetProvideInfo(name, src, prefer, constraint); selected.Provider.SpecName != "" {
			return selected, true
		}
	}
	return ProviderSelection{}, false
}

// GetProvideInfo filters one source by version, then selects the sole candidate, the first preferred candidate, or the
// highest version. A zero result means no provider was selected.
func GetProvideInfo(name string, src *RpmMetaSource, prefer []string, constraint ebsv1.VersionConstraint) ProviderSelection {
	candidates := src.ProvidesInfo[name]
	if len(candidates) == 0 {
		return ProviderSelection{}
	}
	// An unversioned Provides matches by name regardless of the requested version. Only versioned capabilities are
	// compared against constraints.
	filtered := make(map[string]ProvideEntry, len(candidates))
	for rpmName, entry := range candidates {
		if entry.Version != "" {
			ok, err := VersionSatisfies(entry.Version, constraint)
			if err != nil || !ok {
				continue
			}
		}
		filtered[rpmName] = entry
	}
	switch len(filtered) {
	case 0:
		return ProviderSelection{}
	case 1:
		for rpmName, entry := range filtered {
			return ProviderSelection{Provider: entry, RPMName: baseName(rpmName), Reason: SelectionSingle}
		}
	}
	// Sort candidate names for deterministic tie-breaking.
	names := make([]string, 0, len(filtered))
	for rpmName := range filtered {
		names = append(names, rpmName)
	}
	sort.Strings(names)
	// Match prefer entries in order against normalized RPM names.
	for _, want := range prefer {
		for _, rpmName := range names {
			if baseName(rpmName) == want {
				return ProviderSelection{Provider: filtered[rpmName], RPMName: want, Reason: SelectionPrefer}
			}
		}
	}
	// Fall back to the highest version. An unversioned capability has no comparable version of its own, so rank it by the
	// providing RPM's version.
	rankVersion := func(rpmName string, entry ProvideEntry) string {
		if entry.Version != "" {
			return entry.Version
		}
		return src.RpmByName[rpmName].Version
	}
	bestName := names[0]
	best := filtered[bestName]
	bestVersion := rankVersion(bestName, best)
	if bestVersion == "" {
		return ProviderSelection{}
	}
	for _, rpmName := range names[1:] {
		entry := filtered[rpmName]
		version := rankVersion(rpmName, entry)
		if version == "" {
			return ProviderSelection{}
		}
		if less, err := VRCompare(bestVersion, OpLT, version); err == nil && less {
			best = entry
			bestName = rpmName
			bestVersion = version
		}
	}
	return ProviderSelection{Provider: best, RPMName: baseName(bestName), Reason: SelectionHighestVersion}
}

// Available checks each layer for a matching provide, then for an RPM with the requested name and version. A miss
// continues to the next layer.
func (s *RpmMetaSources) Available(name string, constraint ebsv1.VersionConstraint) bool {
	for _, src := range s.layers() {
		if GetProvideInfo(name, src, nil, constraint).Provider.SpecName != "" {
			return true
		}
		if meta, ok := src.RpmByName[name]; ok && meta.Version != "" {
			if ok, err := VersionSatisfies(meta.Version, constraint); err == nil && ok {
				return true
			}
		}
	}
	return false
}

// RepoRequiresBySpec indexes the current RpmRepo layer for one graph build. Callers must treat the maps as read-only.
func (s *RpmMetaSources) RepoRequiresBySpec(specs []string) map[string]map[string]ebsv1.VersionConstraint {
	if len(specs) == 0 || s.RepoLayer == nil || len(s.RepoLayer.RpmByName) == 0 {
		return nil
	}
	bySpec := make(map[string][]string, len(specs))
	for _, spec := range specs {
		bySpec[spec] = nil
	}
	for name, rpm := range s.RepoLayer.RpmByName {
		if names, ok := bySpec[rpm.SpecName]; ok && len(rpm.Requires) != 0 {
			bySpec[rpm.SpecName] = append(names, name)
		}
	}
	out := make(map[string]map[string]ebsv1.VersionConstraint, len(specs))
	for spec, names := range bySpec {
		switch len(names) {
		case 0:
			continue
		case 1:
			out[spec] = s.RepoLayer.RpmByName[names[0]].Requires
		default:
			// For duplicate requirements the lexicographically last RPM wins.
			sort.Strings(names)
			merged := make(map[string]ebsv1.VersionConstraint)
			for _, name := range names {
				maps.Copy(merged, s.RepoLayer.RpmByName[name].Requires)
			}
			out[spec] = merged
		}
	}
	return out
}

// baseName normalizes a candidate key to its @ base name (a key without "@" is its own base name).
func baseName(key string) string {
	if i := strings.Index(key, "@"); i >= 0 {
		return key[:i]
	}
	return key
}
