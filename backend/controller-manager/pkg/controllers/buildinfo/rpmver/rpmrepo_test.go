package rpmver

import (
	"maps"
	"testing"

	ebsv1 "ebs-api/ebs/v1"
)

func BenchmarkFindProvider(b *testing.B) {
	s := &RpmMetaSources{
		RepoLayer: &RpmMetaSource{},
		BootstrapLayer: []*RpmMetaSource{provideSource(map[string]map[string]ProvideEntry{
			"single": {"a": {Version: "0:1-1", SpecName: "a"}},
			"multiple": {
				"a": {Version: "0:1-1", SpecName: "a"},
				"b": {Version: "0:2-1", SpecName: "b"},
			},
		})},
	}
	for _, name := range []string{"single", "multiple"} {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, ok := s.FindProvider(name, ebsv1.VersionConstraint{}, nil); !ok {
					b.Fatal("provider not found")
				}
			}
		})
	}
}

func TestRepoRequiresBySpec(t *testing.T) {
	src, _ := testRepo(t)
	s := &RpmMetaSources{BootstrapLayer: []*RpmMetaSource{src}}
	specs := []string{"glibc", "single", "absent"}
	if got := s.RepoRequiresBySpec(specs); got != nil {
		t.Fatalf("bootstrap must not contribute install edges: %v", got)
	}
	s.RepoLayer, _ = testRepo(t)
	s.RepoLayer.RpmByName["glibc-common"] = RpmMeta{SpecName: "glibc", Requires: map[string]ebsv1.VersionConstraint{
		"basesystem": {GE: "0:12-1"}, "extra": {},
	}}
	s.RepoLayer.RpmByName["single"] = RpmMeta{SpecName: "single", Requires: map[string]ebsv1.VersionConstraint{"other": {}}}
	s.RepoLayer.RpmByName["outside"] = RpmMeta{SpecName: "outside", Requires: map[string]ebsv1.VersionConstraint{"other": {}}}
	got := s.RepoRequiresBySpec(specs)
	want := map[string]ebsv1.VersionConstraint{"basesystem": {GE: "0:12-1"}, "extra": {}}
	if len(got) != 2 || !maps.Equal(got["glibc"], want) || !maps.Equal(got["single"], s.RepoLayer.RpmByName["single"].Requires) {
		t.Fatalf("unexpected requirements by spec: %v", got)
	}
	if s.RepoLayer.RpmByName["glibc"].Requires["basesystem"].GE != "0:11-1" {
		t.Fatal("merging subpackages modified the original RPM")
	}
	s.RepoLayer = src
	if got := s.RepoRequiresBySpec(specs); got["glibc"]["basesystem"].GE != "0:11-1" || got["single"] != nil {
		t.Fatalf("stale requirements after repo change: %v", got)
	}
}
