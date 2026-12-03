package v1

import (
	"strings"
	"testing"
)

func sourcePlanFixture() *SourcePlan {
	return &SourcePlan{
		Version: 1, ManifestPresent: true,
		Sources: []SourcePlanSource{
			{Name: "main", OriginURL: "https://example.com/package.git", CloneURL: "git-server:///git/example.com/package.git", CommitID: strings.Repeat("a", 40)},
			{Name: "kernel", OriginURL: "https://example.com/kernel.git", CloneURL: "git-server:///git/example.com/kernel.git", CommitID: strings.Repeat("b", 40)},
		},
		Exports: []SourceExport{{Source: "kernel", Archive: &SourceArchive{Path: "kernel.tar.gz", Prefix: "kernel"}}},
	}
}

func TestSourcePlanValidate(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*SourcePlan)
		valid  bool
	}{
		{"fixed sources", func(*SourcePlan) {}, true},
		{"absent manifest", func(p *SourcePlan) { p.ManifestPresent = false; p.Sources = p.Sources[:1]; p.Exports = nil }, true},
		{"main export", func(p *SourcePlan) { p.Exports[0].Source = "main" }, true},
		{"directory export", func(p *SourcePlan) { p.Exports[0] = SourceExport{Source: "kernel", Directory: "kernel"} }, true},
		{"same origin different commit", func(p *SourcePlan) { p.Sources[1].OriginURL = p.Sources[0].OriginURL }, true},
		{"version", func(p *SourcePlan) { p.Version = 2 }, false},
		{"no sources", func(p *SourcePlan) { p.Sources = nil }, false},
		{"missing main", func(p *SourcePlan) { p.Sources = p.Sources[1:] }, false},
		{"duplicate main", func(p *SourcePlan) { p.Sources = append(p.Sources, p.Sources[0]) }, false},
		{"duplicate name", func(p *SourcePlan) { p.Sources = append(p.Sources, p.Sources[1]) }, false},
		{"invalid name", func(p *SourcePlan) { p.Sources[1].Name = "../kernel" }, false},
		{"source limit", func(p *SourcePlan) { p.Sources = make([]SourcePlanSource, SourceMaxCount+2) }, false},
		{"absent with sources", func(p *SourcePlan) { p.ManifestPresent = false }, false},
		{"moving ref", func(p *SourcePlan) { p.Sources[1].CommitID = "refs/heads/main" }, false},
		{"short main commit", func(p *SourcePlan) { p.Sources[0].CommitID = "abc1234" }, false},
		{"origin credentials", func(p *SourcePlan) { p.Sources[1].OriginURL = "https://user:secret@example.com/repo.git" }, false},
		{"unknown export source", func(p *SourcePlan) { p.Exports[0].Source = "missing" }, false},
		{"export traversal", func(p *SourcePlan) { p.Exports[0].Archive.Path = "../kernel.tar.gz" }, false},
		{"output conflict", func(p *SourcePlan) { p.Exports = append(p.Exports, p.Exports[0]) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan := sourcePlanFixture()
			tc.change(plan)
			err := plan.Validate()
			if (err == nil) != tc.valid {
				t.Fatalf("Validate() = %v, want valid=%t", err, tc.valid)
			}
			if err != nil && strings.Contains(err.Error(), "secret") {
				t.Fatal("validation leaked credentials")
			}
		})
	}
}

func TestSourcePlanCloneURL(t *testing.T) {
	for _, value := range []string{
		"", "https://example.com/repo.git", "file:///repo", "git-server://host/git/repo.git",
		"git-server:///git/../repo.git", "git-server:///git/%2e%2e/repo.git", "git-server:///git/repo.git?token=secret",
		"git-server:///git/repo.git#fragment", "git-server:///git/repo.git?", "git-server:///git/repo%00.git",
		"git-server:///git/repo%0a.git",
		"git-server:///git/", "git-server:///other/repo.git",
	} {
		plan := sourcePlanFixture()
		plan.Sources[0].CloneURL = value
		if err := plan.Validate(); err == nil {
			t.Fatalf("accepted invalid clone URL %q", value)
		}
	}
	plan := sourcePlanFixture()
	plan.Sources[0].CloneURL = "git-server:///git/host/team/repo%252B.git"
	if err := plan.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestSourcePlanDeepCopy(t *testing.T) {
	plan := sourcePlanFixture()
	copy := plan.DeepCopy()
	copy.Sources[0].CommitID = strings.Repeat("c", 40)
	copy.Exports[0].Archive.Prefix = "changed"
	if plan.Sources[0].CommitID != strings.Repeat("a", 40) || plan.Exports[0].Archive.Prefix != "kernel" {
		t.Fatal("copy changed the original source plan")
	}
}
