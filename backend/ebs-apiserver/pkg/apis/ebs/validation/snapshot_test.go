package validation

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/util/validation/field"

	ebsv1 "ebs-api/ebs/v1"
)

func TestSnapshotSourceStatusValidation(t *testing.T) {
	manifest := &ebsv1.SourceManifest{
		Version: 1, Present: true,
		Sources: []ebsv1.SourceRepository{{Name: "kernel", URL: "https://example.com/kernel", CommitID: strings.Repeat("a", 40), Ref: "refs/heads/main"}},
	}
	base := &ebsv1.Snapshot{Spec: ebsv1.SnapshotSpec{PackageRepos: []ebsv1.PackageRepo{{Name: "pkg", URL: "https://example.com/pkg"}}}}
	status := ebsv1.PackageRepoStatus{
		CommitID: strings.Repeat("b", 40), CloneURL: "git-server:///main", SourceManifest: manifest,
		Sources: map[string]ebsv1.SourceStatus{"kernel": {OriginURL: manifest.Sources[0].URL, CommitID: strings.Repeat("a", 40), CloneURL: "git-server:///kernel"}},
	}
	ready := base.DeepCopy()
	ready.Status = ebsv1.SnapshotStatus{Phase: ebsv1.SnapshotActive, PackageRepoStatuses: map[string]ebsv1.PackageRepoStatus{"pkg": status}}
	if errs := ValidateSnapshotStatusUpdate(ready, base); len(errs) != 0 {
		t.Fatal(errs)
	}
	for _, tc := range []struct {
		name   string
		change func(*ebsv1.PackageRepoStatus)
	}{
		{"missing manifest", func(s *ebsv1.PackageRepoStatus) { s.SourceManifest = nil }},
		{"missing source", func(s *ebsv1.PackageRepoStatus) { delete(s.Sources, "kernel") }},
		{"missing main commit", func(s *ebsv1.PackageRepoStatus) { s.CommitID = "" }},
		{"missing main clone URL", func(s *ebsv1.PackageRepoStatus) { s.CloneURL = "" }},
		{"unresolved source", func(s *ebsv1.PackageRepoStatus) {
			v := s.Sources["kernel"]
			v.CommitID = ""
			s.Sources["kernel"] = v
		}},
		{"missing source clone URL", func(s *ebsv1.PackageRepoStatus) {
			v := s.Sources["kernel"]
			v.CloneURL = ""
			s.Sources["kernel"] = v
		}},
		{"source error", func(s *ebsv1.PackageRepoStatus) {
			v := s.Sources["kernel"]
			v.Error = &ebsv1.PackageRepoError{Code: ebsv1.PackageRepoResolveFailed}
			s.Sources["kernel"] = v
		}},
		{"input mismatch", func(s *ebsv1.PackageRepoStatus) {
			v := s.Sources["kernel"]
			v.CommitID = strings.Repeat("c", 40)
			s.Sources["kernel"] = v
		}},
		{"ready with error", func(s *ebsv1.PackageRepoStatus) { s.Error = &ebsv1.PackageRepoError{Retryable: true} }},
		{"wrong source", func(s *ebsv1.PackageRepoStatus) { s.Sources["unknown"] = s.Sources["kernel"] }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obj := ready.DeepCopy()
			s := obj.Status.PackageRepoStatuses["pkg"]
			tc.change(&s)
			obj.Status.PackageRepoStatuses["pkg"] = s
			if errs := ValidateSnapshotStatusUpdate(obj, base); len(errs) == 0 {
				t.Fatal("invalid status accepted")
			}
		})
	}
	partial := base.DeepCopy()
	partial.Status = ebsv1.SnapshotStatus{Phase: ebsv1.SnapshotProcessing, PackageRepoStatuses: map[string]ebsv1.PackageRepoStatus{"pkg": {
		CommitID: status.CommitID, CloneURL: status.CloneURL, SourceManifest: manifest,
		Error: &ebsv1.PackageRepoError{Code: ebsv1.PackageRepoSyncFailed, Retryable: true},
	}}}
	if errs := ValidateSnapshotStatusUpdate(partial, base); len(errs) != 0 {
		t.Fatalf("partial result rejected: %v", errs)
	}
	for _, tc := range []struct {
		name   string
		change func(*ebsv1.Snapshot)
	}{
		{"remove main", func(s *ebsv1.Snapshot) { s.Status.PackageRepoStatuses = nil }},
		{"change manifest", func(s *ebsv1.Snapshot) {
			s.Status.PackageRepoStatuses["pkg"].SourceManifest.Sources[0].Ref = "refs/heads/other"
		}},
		{"remove fixed source", func(s *ebsv1.Snapshot) { delete(s.Status.PackageRepoStatuses["pkg"].Sources, "kernel") }},
		{"completed plan cannot acquire error", func(s *ebsv1.Snapshot) {
			status := s.Status.PackageRepoStatuses["pkg"]
			status.Error = &ebsv1.PackageRepoError{Code: ebsv1.PackageRepoResolveFailed}
			s.Status.PackageRepoStatuses["pkg"] = status
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obj := ready.DeepCopy()
			obj.Status.Phase = ebsv1.SnapshotProcessing
			tc.change(obj)
			if errs := ValidateSnapshotStatusUpdate(obj, ready); len(errs) == 0 {
				t.Fatal("fixed input changed")
			}
		})
	}
	changed := base.DeepCopy()
	changed.Spec.DefaultRef = "refs/heads/changed"
	if errs := ValidateSnapshotUpdate(changed, base); len(errs) == 0 {
		t.Fatal("Snapshot spec changed")
	}
}

func TestSnapshotAllowsEmptyPackageRef(t *testing.T) {
	obj := &ebsv1.Snapshot{Spec: ebsv1.SnapshotSpec{
		DefaultRef:   "refs/tags/v1",
		PackageRepos: []ebsv1.PackageRepo{{Name: "gcc"}},
	}}
	errs := ValidateSnapshot(obj)
	if len(errs) != 0 {
		t.Fatalf("unexpected errors=%v", errs)
	}
	if obj.Spec.PackageRepos[0].Ref != "" {
		t.Fatal("validation mutated package ref")
	}
}

func TestValidateSnapshot(t *testing.T) {
	tests := []struct {
		name       string
		snapshot   *ebsv1.Snapshot
		wantErrs   int
		wantFields map[string]field.ErrorType
	}{
		{
			name:     "valid",
			snapshot: validSnapshot(),
		},
		{
			name:     "valid with empty spec commits",
			snapshot: &ebsv1.Snapshot{},
		},
		{
			name: "valid package refs",
			snapshot: &ebsv1.Snapshot{Spec: ebsv1.SnapshotSpec{PackageRepos: []ebsv1.PackageRepo{
				{Ref: "refs/heads/openEuler-24.03-LTS"},
				{Ref: "refs/tags/v1.0.0"},
				{Ref: "refs/merge-requests/501/head"},
			}}},
		},
		{
			name:     "allows empty ref",
			snapshot: &ebsv1.Snapshot{Spec: ebsv1.SnapshotSpec{PackageRepos: []ebsv1.PackageRepo{{}}}},
		},
		{
			name: "rejects bare commit ID",
			snapshot: &ebsv1.Snapshot{Spec: ebsv1.SnapshotSpec{PackageRepos: []ebsv1.PackageRepo{{
				Ref: "0123456789abcdef0123456789abcdef01234567",
			}}}},
			wantErrs: 1,
			wantFields: map[string]field.ErrorType{
				"spec.packageRepos[0].ref": field.ErrorTypeInvalid,
			},
		},
		{
			name: "rejects unsafe ref values",
			snapshot: &ebsv1.Snapshot{Spec: ebsv1.SnapshotSpec{PackageRepos: []ebsv1.PackageRepo{
				{Ref: "refs/heads/../main"},
				{Ref: "abc123"},
			}}},
			wantErrs: 2,
			wantFields: map[string]field.ErrorType{
				"spec.packageRepos[0].ref": field.ErrorTypeInvalid,
				"spec.packageRepos[1].ref": field.ErrorTypeInvalid,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs := ValidateSnapshot(tt.snapshot)
			assertErrorList(t, errs, tt.wantErrs, tt.wantFields)
		})
	}
}

func TestValidateSnapshotUpdate(t *testing.T) {
	errs := ValidateSnapshotUpdate(&ebsv1.Snapshot{}, validSnapshot())
	assertErrorList(t, errs, 0, nil)
}

func validSnapshot() *ebsv1.Snapshot {
	return &ebsv1.Snapshot{
		Status: ebsv1.SnapshotStatus{
			PackageRepoStatuses: map[string]ebsv1.PackageRepoStatus{
				"pkg-a": {
					CloneURL: "http://git-server:8080/git/gitee.com/src-openeuler/pkg-a.git",
					CommitID: "abc123",
				},
			},
		},
	}
}

func TestSnapshotRefFromCheckpoints(t *testing.T) {
	base := &ebsv1.Snapshot{Spec: ebsv1.SnapshotSpec{PackageRepos: []ebsv1.PackageRepo{{Name: "pkg", URL: "https://example.com/main"}}}}
	partial := base.DeepCopy()
	partial.Status = ebsv1.SnapshotStatus{Phase: ebsv1.SnapshotProcessing, PackageRepoStatuses: map[string]ebsv1.PackageRepoStatus{"pkg": {
		CommitID: strings.Repeat("a", 40), CloneURL: "git-server:///main",
		SourceManifest: &ebsv1.SourceManifest{Version: 1, Present: true, Sources: []ebsv1.SourceRepository{
			{Name: "kernel", URL: "https://example.com/kernel", RefFrom: &ebsv1.SourceRefFrom{Source: "package", ManifestSource: "kernel"}},
			{Name: "package", URL: "https://example.com/package", Ref: "refs/heads/next"},
		}},
		Sources: map[string]ebsv1.SourceStatus{
			"package": {OriginURL: "https://example.com/package", CommitID: strings.Repeat("b", 40), CloneURL: "git-server:///package"},
			"kernel":  {OriginURL: "https://example.com/kernel", RefValue: strings.Repeat("c", 40)},
		},
	}}}
	if errs := ValidateSnapshotStatusUpdate(partial, base); len(errs) != 0 {
		t.Fatal(errs)
	}
	ready := partial.DeepCopy()
	entry := ready.Status.PackageRepoStatuses["pkg"].Sources["kernel"]
	entry.CommitID = entry.RefValue
	entry.CloneURL = "git-server:///kernel"
	ready.Status.PackageRepoStatuses["pkg"].Sources["kernel"] = entry
	ready.Status.Phase = ebsv1.SnapshotActive
	if errs := ValidateSnapshotStatusUpdate(ready, partial); len(errs) != 0 {
		t.Fatal(errs)
	}
	for _, tc := range []struct {
		name   string
		change func(*ebsv1.Snapshot)
	}{
		{"missing dependency", func(s *ebsv1.Snapshot) { delete(s.Status.PackageRepoStatuses["pkg"].Sources, "package") }},
		{"change frozen value", func(s *ebsv1.Snapshot) {
			v := s.Status.PackageRepoStatuses["pkg"].Sources["kernel"]
			v.RefValue = "v8"
			s.Status.PackageRepoStatuses["pkg"].Sources["kernel"] = v
		}},
		{"remove frozen value", func(s *ebsv1.Snapshot) {
			v := s.Status.PackageRepoStatuses["pkg"].Sources["kernel"]
			v.RefValue = ""
			s.Status.PackageRepoStatuses["pkg"].Sources["kernel"] = v
		}},
		{"mismatched SHA", func(s *ebsv1.Snapshot) {
			v := s.Status.PackageRepoStatuses["pkg"].Sources["kernel"]
			v.CommitID = strings.Repeat("d", 40)
			v.CloneURL = "git-server:///kernel"
			s.Status.PackageRepoStatuses["pkg"].Sources["kernel"] = v
		}},
		{"direct source value", func(s *ebsv1.Snapshot) {
			v := s.Status.PackageRepoStatuses["pkg"].Sources["package"]
			v.RefValue = "v8"
			s.Status.PackageRepoStatuses["pkg"].Sources["package"] = v
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obj := partial.DeepCopy()
			tc.change(obj)
			if errs := ValidateSnapshotStatusUpdate(obj, partial); len(errs) == 0 {
				t.Fatal("invalid checkpoint accepted")
			}
		})
	}
}
