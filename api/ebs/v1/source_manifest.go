package v1

import (
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"unicode"
)

const (
	SourceManifestFilename = ".ebs-sources.yaml"
	SourceManifestMaxBytes = 64 << 10 // 64 KiB
	SourceMaxCount         = 16
	SourceExportMaxCount   = 32
	SourcePathMaxBytes     = 512
	SourceRefMaxBytes      = 4096
)

// SourceManifest is frozen from the main repository commit. Present is state, not YAML input.
type SourceManifest struct {
	Present bool               `json:"present" yaml:"-"`
	Version int                `json:"version" yaml:"version"`
	Sources []SourceRepository `json:"sources,omitempty" yaml:"sources,omitempty"`
	Exports []SourceExport     `json:"exports,omitempty" yaml:"exports,omitempty"`
}

// SourceRefFrom selects a direct source declaration from a manifest at a fixed source commit.
type SourceRefFrom struct {
	Source         string `json:"source" yaml:"source"`
	ManifestSource string `json:"manifestSource" yaml:"manifestSource"`
}

type SourceRepository struct {
	Name     string         `json:"name" yaml:"name"`
	URL      string         `json:"url" yaml:"url"`
	Ref      string         `json:"ref,omitempty" yaml:"ref,omitempty"`
	CommitID string         `json:"commitID,omitempty" yaml:"commitID,omitempty"`
	RefFrom  *SourceRefFrom `json:"refFrom,omitempty" yaml:"refFrom,omitempty"`
}

type SourceExport struct {
	Source    string         `json:"source" yaml:"source"`
	Subdir    string         `json:"subdir,omitempty" yaml:"subdir,omitempty"`
	Directory string         `json:"directory,omitempty" yaml:"directory,omitempty"`
	Archive   *SourceArchive `json:"archive,omitempty" yaml:"archive,omitempty"`
	Exclude   []string       `json:"exclude,omitempty" yaml:"exclude,omitempty"`
}

type SourceArchive struct {
	Path   string `json:"path" yaml:"path"`
	Prefix string `json:"prefix,omitempty" yaml:"prefix,omitempty"`
}

type SourceStatus struct {
	// RefValue is the frozen selected ref/commit (or legacy SOURCE value), persisted before resolution.
	RefValue  string            `json:"refValue,omitempty"`
	OriginURL string            `json:"originURL"`
	CommitID  string            `json:"commitID,omitempty"`
	CloneURL  string            `json:"cloneURL,omitempty"`
	Error     *PackageRepoError `json:"error,omitempty"`
}

// SourcesReady derives completion from persisted checkpoints; a nil manifest means it has not been read yet.
// Input validation belongs to admission and manifest ingestion, not this completion check.
func (s PackageRepoStatus) SourcesReady() bool {
	if !ValidSourceCommit(s.CommitID) || s.CloneURL == "" || s.Error != nil || s.SourceManifest == nil || len(s.Sources) != len(s.SourceManifest.Sources) {
		return false
	}
	for _, input := range s.SourceManifest.Sources {
		source, exists := s.Sources[input.Name]
		if !ValidSourceRefState(input, source) {
			return false
		}
		if input.RefFrom != nil && (!ValidSourceRefValue(source.RefValue) || input.RefFrom.Source != "main" && !ValidSourceCommit(s.Sources[input.RefFrom.Source].CommitID)) {
			return false
		}
		if !exists || source.OriginURL != input.URL || !ValidSourceCommit(source.CommitID) || source.CloneURL == "" || source.Error != nil || input.CommitID != "" && input.CommitID != source.CommitID {
			return false
		}
	}
	return true
}

// Source identifiers allow repository-style underscores while remaining safe directory names.
var sourceNamePattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9_-]{0,61}[a-z0-9])?$`)

var shortSourceCommitPattern = regexp.MustCompile(`^[0-9a-fA-F]{4,40}$`)

var sourceCommitPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

func ValidSourceCommit(value string) bool { return sourceCommitPattern.MatchString(value) }

func ValidSourceRef(value string) bool {
	if !strings.HasPrefix(value, "refs/") || strings.HasSuffix(value, ".") || strings.Contains(value, "..") || strings.Contains(value, "@{") || strings.ContainsAny(value, " ~^:?*[\\") {
		return false
	}
	for _, r := range value {
		if unicode.IsControl(r) {
			return false
		}
	}
	for _, part := range strings.Split(value, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}

// Validate checks the same input contract at repository ingestion and API admission.
// Errors intentionally exclude repository URLs and input values.
func (m *SourceManifest) Validate() error {
	if m == nil || m.Version != 1 {
		return fmt.Errorf("source manifest version must be 1")
	}
	if !m.Present && (len(m.Sources) != 0 || len(m.Exports) != 0) {
		return fmt.Errorf("absent manifest must be empty")
	}
	if len(m.Sources) > SourceMaxCount || len(m.Exports) > SourceExportMaxCount {
		return fmt.Errorf("source manifest exceeds entry limits")
	}
	names := map[string]bool{"main": true}
	for i, s := range m.Sources {
		if !sourceNamePattern.MatchString(s.Name) || names[s.Name] {
			return fmt.Errorf("sources[%d]: invalid or duplicate name", i)
		}
		names[s.Name] = true
		if !validSourceURL(s.URL) {
			return fmt.Errorf("sources[%d]: invalid repository URL", i)
		}
		if s.RefFrom != nil {
			if s.Ref != "" || s.CommitID != "" || !sourceNamePattern.MatchString(s.RefFrom.ManifestSource) || s.RefFrom.ManifestSource == "main" {
				return fmt.Errorf("sources[%d]: refFrom requires a valid manifestSource and excludes ref/commitID", i)
			}
		} else if s.Ref != "" && !ValidSourceRef(s.Ref) || s.CommitID != "" && !ValidSourceCommit(s.CommitID) {
			return fmt.Errorf("sources[%d]: invalid commitID or ref", i)
		}
	}
	dependencies := make(map[string]string)
	for _, source := range m.Sources {
		if source.RefFrom != nil {
			if !names[source.RefFrom.Source] {
				return fmt.Errorf("source %s: unknown refFrom source", source.Name)
			}
			dependencies[source.Name] = source.RefFrom.Source
		}
	}
	for name := range dependencies {
		seen := make(map[string]bool)
		for current := name; current != "" && current != "main"; current = dependencies[current] {
			if seen[current] {
				return fmt.Errorf("source %s: cyclic refFrom dependency", name)
			}
			seen[current] = true
		}
	}
	var outputs []string
	for i, e := range m.Exports {
		if !names[e.Source] {
			return fmt.Errorf("exports[%d]: unknown source", i)
		}
		if e.Subdir != "" && !validSourcePath(e.Subdir) {
			return fmt.Errorf("exports[%d]: invalid subdir", i)
		}
		if (e.Directory == "") == (e.Archive == nil) {
			return fmt.Errorf("exports[%d]: exactly one output required", i)
		}
		output := e.Directory
		if a := e.Archive; a != nil {
			output = a.Path
			if !strings.HasSuffix(a.Path, ".tar") && !strings.HasSuffix(a.Path, ".tar.gz") &&
				!strings.HasSuffix(a.Path, ".tar.xz") && !strings.HasSuffix(a.Path, ".tar.bz2") {
				return fmt.Errorf("exports[%d]: unsupported archive suffix", i)
			}
			if a.Prefix != "" && !validSourcePath(a.Prefix) {
				return fmt.Errorf("exports[%d]: invalid archive prefix", i)
			}
		}
		if !validSourcePath(output) {
			return fmt.Errorf("exports[%d]: invalid output path", i)
		}
		for _, old := range outputs {
			if output == old || strings.HasPrefix(output, old+"/") || strings.HasPrefix(old, output+"/") {
				return fmt.Errorf("exports[%d]: conflicting output", i)
			}
		}
		outputs = append(outputs, output)
		seen := map[string]bool{}
		for _, path := range e.Exclude {
			if !validSourcePath(path) || seen[path] {
				return fmt.Errorf("exports[%d]: invalid or duplicate exclusion", i)
			}
			seen[path] = true
		}
	}
	return nil
}

func validSourcePath(value string) bool {
	if value == "" || len(value) > SourcePathMaxBytes || strings.ContainsAny(value, "\\\x00*?[]") {
		return false
	}
	for _, part := range strings.Split(value, "/") {
		if part == "" || part == "." || part == ".." || part == ".git" || strings.HasPrefix(part, ".ebs-") {
			return false
		}
	}
	return true
}

func validSourceURL(raw string) bool {
	if raw == "" || strings.IndexFunc(raw, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return false
	}
	if !strings.Contains(raw, "://") {
		at, colon := strings.Index(raw, "@"), strings.Index(raw, ":")
		if at <= 0 || colon <= at+1 {
			return false
		}
		raw = "ssh://" + raw[:colon] + "/" + raw[colon+1:]
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "ssh" && u.Scheme != "git" {
		return false
	}
	if u.User != nil {
		if _, password := u.User.Password(); password || u.Scheme != "ssh" {
			return false
		}
	}
	return validSourcePath(strings.TrimPrefix(u.Path, "/"))
}

// Normalize orders unordered declarations without modifying their meaning.
func (m *SourceManifest) Normalize() {
	if len(m.Sources) == 0 {
		m.Sources = nil
	}
	if len(m.Exports) == 0 {
		m.Exports = nil
	}
	sort.Slice(m.Sources, func(i, j int) bool { return m.Sources[i].Name < m.Sources[j].Name })
	for i := range m.Exports {
		if len(m.Exports[i].Exclude) == 0 {
			m.Exports[i].Exclude = nil
		}
		sort.Strings(m.Exports[i].Exclude)
	}
	sort.Slice(m.Exports, func(i, j int) bool { return sourceOutput(m.Exports[i]) < sourceOutput(m.Exports[j]) })
}

func sourceOutput(e SourceExport) string {
	if e.Archive != nil {
		return e.Archive.Path
	}
	return e.Directory
}

// ValidSourceRefValue accepts full commits, full refs and unambiguous branch/tag names.
// Short hexadecimal object names are deliberately unsupported.
func ValidSourceRefValue(value string) bool {
	if value == "" || len(value) > SourceRefMaxBytes || strings.IndexFunc(value, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return false
	}
	if ValidSourceCommit(value) {
		return true
	}
	if strings.HasPrefix(value, "refs/") {
		return ValidSourceRef(value)
	}
	if strings.HasPrefix(value, "-") || value == "HEAD" || value == "@" {
		return false
	}
	if shortSourceCommitPattern.MatchString(value) {
		return false
	}
	return ValidSourceRef("refs/heads/" + value)
}

// ValidSourceRefState checks the persisted selector before and after commit resolution.
func ValidSourceRefState(input SourceRepository, status SourceStatus) bool {
	if input.RefFrom == nil {
		return status.RefValue == ""
	}
	if status.RefValue == "" {
		return status.CommitID == ""
	}
	return ValidSourceRefValue(status.RefValue) && (status.CommitID == "" || !ValidSourceCommit(status.RefValue) || status.CommitID == status.RefValue)
}
