package v1

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func sourceFixture() *SourceManifest {
	return &SourceManifest{
		Version: 1, Present: true,
		Sources: []SourceRepository{{Name: "kernel", URL: "https://example.com/kernel.git", Ref: "refs/heads/main"}},
		Exports: []SourceExport{{Source: "kernel", Archive: &SourceArchive{Path: "kernel.tar.gz", Prefix: "kernel"}}},
	}
}

func TestPackageRepoSourcesReady(t *testing.T) {
	manifest := sourceFixture()
	manifest.Sources[0].CommitID = strings.Repeat("a", 40)
	complete := PackageRepoStatus{
		CommitID:       strings.Repeat("b", 40),
		CloneURL:       "git-server:///main",
		SourceManifest: manifest,
		Sources: map[string]SourceStatus{
			"kernel": {OriginURL: manifest.Sources[0].URL, CommitID: strings.Repeat("a", 40), CloneURL: "git-server:///kernel"},
		},
	}
	if !complete.SourcesReady() {
		t.Fatal("complete sources are not ready")
	}
	for _, tc := range []struct {
		name   string
		change func(*PackageRepoStatus)
	}{
		{"unread manifest", func(s *PackageRepoStatus) { s.SourceManifest = nil }},
		{"main unresolved", func(s *PackageRepoStatus) { s.CommitID = "" }},
		{"main short commit", func(s *PackageRepoStatus) { s.CommitID = "abc123" }},
		{"main clone URL missing", func(s *PackageRepoStatus) { s.CloneURL = "" }},
		{"package error", func(s *PackageRepoStatus) { s.Error = &PackageRepoError{Retryable: true} }},
		{"source missing", func(s *PackageRepoStatus) { delete(s.Sources, "kernel") }},
		{"extra source", func(s *PackageRepoStatus) { s.Sources["extra"] = s.Sources["kernel"] }},
		{"wrong source name", func(s *PackageRepoStatus) { s.Sources["other"] = s.Sources["kernel"]; delete(s.Sources, "kernel") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status := complete.DeepCopy()
			tc.change(status)
			if status.SourcesReady() {
				t.Fatal("incomplete sources reported ready")
			}
		})
	}
	for _, change := range []func(*SourceStatus){
		func(s *SourceStatus) { s.CommitID = "" },
		func(s *SourceStatus) { s.CommitID = strings.Repeat("c", 40) },
		func(s *SourceStatus) { s.CloneURL = "" },
		func(s *SourceStatus) { s.OriginURL = "https://example.com/other" },
		func(s *SourceStatus) { s.Error = &PackageRepoError{Code: PackageRepoResolveFailed} },
	} {
		status := complete.DeepCopy()
		source := status.Sources["kernel"]
		change(&source)
		status.Sources["kernel"] = source
		if status.SourcesReady() {
			t.Fatal("incomplete or mismatching source reported ready")
		}
	}
	for _, present := range []bool{false, true} {
		status := PackageRepoStatus{CommitID: complete.CommitID, CloneURL: complete.CloneURL, SourceManifest: &SourceManifest{Version: 1, Present: present}}
		if !status.SourcesReady() {
			t.Fatal("confirmed absent or empty manifest must be ready")
		}
	}
}

func TestSourceManifestValidation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*SourceManifest)
	}{
		{"version", func(m *SourceManifest) { m.Version = 2 }},
		{"absent populated", func(m *SourceManifest) { m.Present = false }},
		{"source limit", func(m *SourceManifest) { m.Sources = make([]SourceRepository, SourceMaxCount+1) }},
		{"export limit", func(m *SourceManifest) { m.Exports = make([]SourceExport, SourceExportMaxCount+1) }},
		{"reserved source", func(m *SourceManifest) { m.Sources[0].Name = "main" }},
		{"duplicate source", func(m *SourceManifest) { m.Sources = append(m.Sources, m.Sources[0]) }},
		{"short commit", func(m *SourceManifest) { m.Sources[0].CommitID = "abc1234" }},
		{"bad ref with valid commit", func(m *SourceManifest) { m.Sources[0].CommitID = strings.Repeat("a", 40); m.Sources[0].Ref = "main" }},
		{"password", func(m *SourceManifest) { m.Sources[0].URL = "ssh://git:secret@example.com/repo" }},
		{"token", func(m *SourceManifest) { m.Sources[0].URL = "https://secret@example.com/repo" }},
		{"local URL", func(m *SourceManifest) { m.Sources[0].URL = "file:///repo" }},
		{"helper", func(m *SourceManifest) { m.Sources[0].URL = "ext::unsafe" }},
		{"unknown source", func(m *SourceManifest) { m.Exports[0].Source = "missing" }},
		{"both outputs", func(m *SourceManifest) { m.Exports[0].Directory = "kernel" }},
		{"no output", func(m *SourceManifest) { m.Exports[0].Archive = nil }},
		{"suffix", func(m *SourceManifest) { m.Exports[0].Archive.Path = "kernel.zip" }},
		{"duplicate output", func(m *SourceManifest) { m.Exports = append(m.Exports, m.Exports[0]) }},
		{"ancestor output", func(m *SourceManifest) {
			m.Exports = append(m.Exports, SourceExport{Source: "main", Directory: "kernel.tar.gz/child"})
		}},
		{"subdir traversal", func(m *SourceManifest) { m.Exports[0].Subdir = "a/../b" }},
		{"absolute archive prefix", func(m *SourceManifest) { m.Exports[0].Archive.Prefix = "/etc" }},
		{"git metadata", func(m *SourceManifest) { m.Exports[0].Archive.Prefix = ".git/config" }},
		{"internal path", func(m *SourceManifest) { m.Exports[0].Archive.Prefix = ".ebs-ready" }},
		{"glob exclusion", func(m *SourceManifest) { m.Exports[0].Exclude = []string{"*.spec"} }},
		{"long path", func(m *SourceManifest) { m.Exports[0].Subdir = strings.Repeat("a", SourcePathMaxBytes+1) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := sourceFixture()
			tc.change(m)
			if err := m.Validate(); err == nil {
				t.Fatal("invalid manifest accepted")
			} else if strings.Contains(err.Error(), "secret") {
				t.Fatal("input leaked")
			}
		})
	}
	for _, url := range []string{"https://example.com/repo.git", "ssh://git@example.com/repo.git", "git@example.com:org/repo.git", "git://example.com/repo"} {
		m := sourceFixture()
		m.Sources[0].URL = url
		m.Sources[0].CommitID = strings.Repeat("a", 40)
		if err := m.Validate(); err != nil {
			t.Fatal(err)
		}
	}

	for _, tc := range []struct {
		path  string
		valid bool
	}{
		{"kernel.tar", true},
		{"kernel.tar.gz", true},
		{"sources/kernel.tar.xz", true},
		{"patches.tar.bz2", true},
		{"kernel", false},
		{"kernel.gz", false},
		{"kernel.tgz", false},
		{"kernel.tar.zst", false},
		{"kernel.tar.gz.bak", false},
		{"kernel.TAR.GZ", false},
	} {
		t.Run(tc.path, func(t *testing.T) {
			m := sourceFixture()
			m.Exports[0].Archive.Path = tc.path
			if err := m.Validate(); (err == nil) != tc.valid {
				t.Fatalf("Validate() = %v, want valid=%t", err, tc.valid)
			}
		})
	}
}

func TestSourceNormalizationAndDeepCopy(t *testing.T) {
	m := sourceFixture()
	m.Sources = append(m.Sources, SourceRepository{Name: "other", URL: "https://example.com/other", CommitID: strings.Repeat("b", 40)})
	m.Exports = append(m.Exports, SourceExport{Source: "main", Directory: "main", Exclude: []string{"z", "a"}})
	statuses := map[string]SourceStatus{
		"kernel": {OriginURL: m.Sources[0].URL, CommitID: strings.Repeat("a", 40), CloneURL: "git-server:///kernel"},
		"other":  {OriginURL: m.Sources[1].URL, CommitID: strings.Repeat("b", 40), CloneURL: "git-server:///other"},
	}
	original := m.DeepCopy()
	original.Normalize()
	m.Sources[0], m.Sources[1] = m.Sources[1], m.Sources[0]
	m.Exports[0], m.Exports[1] = m.Exports[1], m.Exports[0]
	m.Exports[0].Exclude[0], m.Exports[0].Exclude[1] = m.Exports[0].Exclude[1], m.Exports[0].Exclude[0]
	m.Normalize()
	if !reflect.DeepEqual(m, original) {
		t.Fatal("equivalent declarations were not normalized identically")
	}
	state := &PackageRepoStatus{SourceManifest: m, Sources: statuses}
	copy := state.DeepCopy()
	copy.SourceManifest.Exports[0].Archive.Prefix = "changed"
	delete(copy.Sources, "kernel")
	if len(state.Sources) != 2 || state.SourceManifest.Exports[0].Archive.Prefix == "changed" {
		t.Fatal("deep copy shares nested state")
	}
	encoded, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	var decoded PackageRepoStatus
	if err := json.Unmarshal(encoded, &decoded); err != nil || !reflect.DeepEqual(state, &decoded) {
		t.Fatalf("round trip: %v", err)
	}
}

func TestSourceManifestAllowsInheritedBranch(t *testing.T) {
	m := sourceFixture()
	m.Sources[0].Ref = ""
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestSourceNames(t *testing.T) {
	for _, name := range []string{"a", "kata_integration", "kernel-package", "a_-b", strings.Repeat("a", 63)} {
		m := sourceFixture()
		m.Sources[0].Name = name
		m.Exports[0].Source = name
		m.Sources = append(m.Sources, SourceRepository{Name: "consumer", URL: "https://example.com/repo", RefFrom: &SourceRefFrom{Source: name, ManifestSource: name}})
		if err := m.Validate(); err != nil {
			t.Fatalf("valid source %q: %v", name, err)
		}
	}
	for _, name := range []string{"", "_kata", "kata_", "-kata", "kata-", "Kata", "kata.integration", "../kata", "kata/integration", "kata integration", "kata\n", strings.Repeat("a", 64)} {
		for _, selector := range []bool{false, true} {
			m := sourceFixture()
			if selector {
				m.Sources[0].Ref = ""
				m.Sources[0].RefFrom = &SourceRefFrom{Source: "main", ManifestSource: name}
			} else {
				m.Sources[0].Name = name
				m.Exports[0].Source = name
			}
			if err := m.Validate(); err == nil {
				t.Fatalf("invalid name %q accepted (manifestSource=%v)", name, selector)
			}
		}
	}
}

func TestRefFromValidation(t *testing.T) {
	m := sourceFixture()
	m.Sources[0].Ref = ""
	m.Sources[0].RefFrom = &SourceRefFrom{Source: "package", ManifestSource: "kernel"}
	m.Sources = append(m.Sources, SourceRepository{Name: "package", URL: "https://example.com/package", Ref: "refs/heads/main"})
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		change func(*SourceManifest)
	}{
		{"missing manifest source", func(m *SourceManifest) { m.Sources[0].RefFrom.ManifestSource = "" }},
		{"reserved manifest source", func(m *SourceManifest) { m.Sources[0].RefFrom.ManifestSource = "main" }},
		{"unknown", func(m *SourceManifest) { m.Sources[0].RefFrom.Source = "missing" }},
		{"self", func(m *SourceManifest) { m.Sources[0].RefFrom.Source = "kernel" }},
		{"cycle", func(m *SourceManifest) {
			m.Sources[1].Ref = ""
			m.Sources[1].RefFrom = &SourceRefFrom{Source: "kernel", ManifestSource: "kernel"}
		}},
		{"ref conflict", func(m *SourceManifest) { m.Sources[0].Ref = "refs/heads/main" }},
		{"commit conflict", func(m *SourceManifest) { m.Sources[0].CommitID = strings.Repeat("a", 40) }},
		{"invalid source name", func(m *SourceManifest) { m.Sources[0].RefFrom.ManifestSource = "../SOURCE" }},
		{"space", func(m *SourceManifest) { m.Sources[0].RefFrom.ManifestSource = "file --option" }},
		{"control", func(m *SourceManifest) { m.Sources[0].RefFrom.ManifestSource = "file\x00" }},
		{"slash in source name", func(m *SourceManifest) { m.Sources[0].RefFrom.ManifestSource = "/SOURCE" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			copy := m.DeepCopy()
			tc.change(copy)
			if copy.Validate() == nil {
				t.Fatal("accepted invalid refFrom")
			}
		})
	}
	copy := m.DeepCopy()
	copy.Sources[0].RefFrom.Source = "main"
	if err := copy.Validate(); err != nil {
		t.Fatal(err)
	}
	if m.Sources[0].RefFrom.Source != "package" {
		t.Fatal("DeepCopy shares refFrom")
	}
}

func TestSourceRefValue(t *testing.T) {
	for _, value := range []string{strings.Repeat("a", 40), "refs/tags/v7.3", "v7.3", "openEuler-24.03-LTS-Next", "release/next"} {
		if !ValidSourceRefValue(value) {
			t.Errorf("rejected %q", value)
		}
	}
	for _, value := range []string{"", "abc1234", "HEAD", "-option", "main\nnext", "main next", "main~1", "refs/heads/../main", "$(command arg)", strings.Repeat("a", 4097)} {
		if ValidSourceRefValue(value) {
			t.Errorf("accepted %q", value)
		}
	}
}
