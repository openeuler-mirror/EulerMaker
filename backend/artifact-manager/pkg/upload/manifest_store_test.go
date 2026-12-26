package upload

import (
	"context"
	"testing"

	"artifact-manager/pkg/fileutil"
)

func TestValidateSealInputUsesJobReceiptsInManifestOrder(t *testing.T) {
	first := Artifact{ID: "z", State: Completed, RelativePath: "a", Category: CategoryArtifact, SHA256: hashText("a"), Size: 1}
	second := Artifact{ID: "a", State: Completed, RelativePath: "b", Category: CategoryLog, SHA256: hashText("b"), Size: 1}
	files := []ManifestFile{
		{ArtifactID: first.ID, RelativePath: first.RelativePath, Category: first.Category, SHA256: first.SHA256, Size: first.Size},
		{ArtifactID: second.ID, RelativePath: second.RelativePath, Category: second.Category, SHA256: second.SHA256, Size: second.Size},
	}
	uploads := map[string]*Artifact{first.ID: &first, second.ID: &second, "unused": {State: Pending}}
	_, err := validateSealInput(uploads, files)
	assertSealCode(t, err, "ManifestInProgress")
	uploads["unused"].State = Failed
	got, err := validateSealInput(uploads, files)
	if err != nil || len(got) != 2 || got[0] != first || got[1] != second {
		t.Fatalf("ordered receipts = %+v, err = %v", got, err)
	}
}

func TestValidateSealInputRejectsInvalidEntries(t *testing.T) {
	a := Artifact{ID: "id", State: Completed, RelativePath: "file", Category: CategoryArtifact, SHA256: hashText("a"), Size: 1}
	f := ManifestFile{ArtifactID: a.ID, RelativePath: a.RelativePath, Category: a.Category, SHA256: a.SHA256, Size: a.Size}
	for _, tc := range []struct {
		name string
		edit func(*ManifestFile)
	}{
		{"missing", func(f *ManifestFile) { f.ArtifactID = "missing" }},
		{"path", func(f *ManifestFile) { f.RelativePath = "other" }},
		{"category", func(f *ManifestFile) { f.Category = CategoryLog }},
		{"size", func(f *ManifestFile) { f.Size++ }},
		{"digest", func(f *ManifestFile) { f.SHA256 = hashText("b") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := f
			tc.edit(&changed)
			_, err := validateSealInput(map[string]*Artifact{a.ID: &a}, []ManifestFile{changed})
			assertSealCode(t, err, "ArtifactMismatch")
		})
	}
	for _, duplicate := range []ManifestFile{
		{ArtifactID: f.ArtifactID, RelativePath: "other"},
		{ArtifactID: "other", RelativePath: f.RelativePath},
	} {
		_, err := validateSealInput(map[string]*Artifact{a.ID: &a}, []ManifestFile{f, duplicate})
		if err == nil || err.Error() != "duplicate manifest entry" {
			t.Fatalf("duplicate %+v: %v", duplicate, err)
		}
	}
}

func TestCompleteManifestRecoversFinalizingLogBeforeValidation(t *testing.T) {
	root := t.TempDir()
	s, err := NewStore(root)
	if err != nil {
		t.Fatal(err)
	}
	a, err := s.CompleteLog("project", "job", "runner", CompleteLogRequest{
		Stream: "combined", LastSequence: -1, SHA256: hashText(""),
	})
	if err != nil {
		t.Fatal(err)
	}
	log, err := s.GetLog("project", "job")
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a restart after renaming the log body but before committing its receipt.
	a.State, a.CompletedAt = Pending, nil
	if err := s.persistArtifact("project", "job", a); err != nil {
		t.Fatal(err)
	}
	log.State, log.CompletedAt = LogFinalizing, nil
	_, _, meta := s.LogPaths("project", "job")
	if err := fileutil.AtomicJSON(meta, log); err != nil {
		t.Fatal(err)
	}
	s, err = NewStore(root)
	if err != nil {
		t.Fatal(err)
	}
	f := ManifestFile{ArtifactID: a.ID, RelativePath: a.RelativePath, Category: a.Category, Size: a.Size, SHA256: a.SHA256}
	m, err := s.CompleteManifest(context.Background(), "project", "job", "runner", CompleteManifestRequest{Files: []ManifestFile{f}})
	if err != nil || m.State != ManifestCompleted || len(m.Files) != 1 || m.Files[0] != f {
		t.Fatalf("seal recovered log: %+v, %v", m, err)
	}
}
