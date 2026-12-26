package repository

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"artifact-manager/pkg/fileutil"
	"artifact-manager/pkg/upload"
)

func TestRepositoryBatchReusesBaseRPMMetadata(t *testing.T) {
	root := t.TempDir()
	base := filepath.Join(root, "base")
	basePackages := filepath.Join(base, "Packages")
	work := filepath.Join(root, "work")
	workPackages := filepath.Join(work, "Packages")
	for _, directory := range []string{basePackages, workPackages, filepath.Join(work, "repodata")} {
		if err := os.MkdirAll(directory, 0750); err != nil {
			t.Fatal(err)
		}
	}
	baseMetadata := make(map[string]RepositoryRPMMeta)
	for name, spec := range map[string]string{"old-a.rpm": "a", "old-b.rpm": "b"} {
		path := filepath.Join(basePackages, name)
		if err := os.WriteFile(path, []byte(name), 0640); err != nil {
			t.Fatal(err)
		}
		sum, err := fileutil.FileSHA256(path)
		if err != nil {
			t.Fatal(err)
		}
		baseMetadata[name] = RepositoryRPMMeta{FileName: name, SpecName: spec, Size: int64(len(name)), SHA256: sum}
	}
	index, err := json.Marshal(Index{RepositoryUID: "base-uid", RPMs: baseMetadata})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, ".repository.json"), index, 0640); err != nil {
		t.Fatal(err)
	}
	loaded, err := loadRepositoryMetadata(base, "base-uid")
	if err != nil {
		t.Fatal(err)
	}
	retained, err := linkRPMDirectory(basePackages, workPackages, loaded, map[string]bool{"a": true})
	if err != nil {
		t.Fatal(err)
	}
	if len(retained) != 1 || retained["old-b.rpm"].SpecName != "b" {
		t.Fatalf("retained RPMs = %+v", retained)
	}
	if _, err := os.Stat(filepath.Join(workPackages, "old-a.rpm")); !os.IsNotExist(err) {
		t.Fatalf("replaced RPM still linked: %v", err)
	}
	baseInfo, err := os.Stat(filepath.Join(basePackages, "old-b.rpm"))
	if err != nil {
		t.Fatal(err)
	}
	workInfo, err := os.Stat(filepath.Join(workPackages, "old-b.rpm"))
	if err != nil || !os.SameFile(baseInfo, workInfo) {
		t.Fatalf("retained RPM was not hard-linked: %v", err)
	}
	newPath := filepath.Join(workPackages, "new-a.rpm")
	if err := os.WriteFile(newPath, []byte("new-a"), 0640); err != nil {
		t.Fatal(err)
	}
	sum, err := fileutil.FileSHA256(newPath)
	if err != nil {
		t.Fatal(err)
	}
	retained["new-a.rpm"] = RepositoryRPMMeta{FileName: "new-a.rpm", SpecName: "a", Size: 5, SHA256: sum}
	if err := os.WriteFile(filepath.Join(work, "repodata", "repomd.xml"), []byte("metadata"), 0640); err != nil {
		t.Fatal(err)
	}
	cachedDigest, err := digestDirectoryWithRPMMetadata(work, retained)
	if err != nil {
		t.Fatal(err)
	}
	fullDigest, err := digestDirectory(work)
	if err != nil {
		t.Fatal(err)
	}
	if cachedDigest != fullDigest {
		t.Fatalf("cached digest = %s, full digest = %s", cachedDigest, fullDigest)
	}
	if err := os.Remove(filepath.Join(basePackages, "old-b.rpm")); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(workPackages, "old-b.rpm")); err != nil || string(got) != "old-b.rpm" {
		t.Fatalf("linked RPM after source deletion = %q, %v", got, err)
	}
	if got, err := digestDirectory(work); err != nil || got != fullDigest {
		t.Fatalf("repository changed after unlinking source: digest=%q error=%v", got, err)
	}
}

func TestMaterializeRejectsChangedSigningKeyBeforeReadingInputs(t *testing.T) {
	m := &filesystemMaterializer{signingFingerprint: "configured"}
	_, err := m.Materialize(context.Background(), RepositoryRecord{SigningFingerprint: "recorded"})
	if typed, ok := err.(*Error); !ok || typed.Code != "SigningConfigurationChanged" || !typed.Retryable {
		t.Fatalf("materialize error = %v", err)
	}
}

func TestInspectRPMSourceIdentityAndSubpackageOrigin(t *testing.T) {
	dir := t.TempDir()
	rpmCommand := filepath.Join(dir, "rpm")
	command := `#!/bin/sh
case "$2" in
  --qf)
    case "${4##*/}" in
      chrpath-0.16-14.aarch64.rpm) printf 'chrpath\t0\t0.16\t14\taarch64\tchrpath-0.16-14.src.rpm' ;;
      chrpath-0.16-14.src.rpm|artifact-id.rpm) printf 'chrpath\t0\t0.16\t14\taarch64\t(none)' ;;
      texlive-dhua-svn24035.0.11-2.noarch.rpm) printf 'texlive-dhua\t0\tsvn24035.0.11\t2\tnoarch\ttexlive-split-g-2021-2.src.rpm' ;;
      *) exit 1 ;;
    esac ;;
  --provides|--requires) ;;
  *) exit 1 ;;
esac
`
	if err := os.WriteFile(rpmCommand, []byte(command), 0755); err != nil {
		t.Fatal(err)
	}
	materializer := &filesystemMaterializer{rpmQueryCommand: rpmCommand}
	inspect := func(storedName, fileName string) RepositoryRPMMeta {
		t.Helper()
		// Only the fake RPM query knows this path. Inspection must not reopen the verified body.
		artifact := upload.Artifact{
			RelativePath: "packages/" + fileName,
			Size:         int64(len(storedName)),
			SHA256:       fmt.Sprintf("%x", sha256.Sum256([]byte(storedName))),
		}
		meta, err := materializer.inspectRPM(context.Background(), filepath.Join(dir, storedName), artifact)
		if err != nil {
			t.Fatalf("inspectRPM(%s): %v", storedName, err)
		}
		if meta.FileName != fileName || meta.Size != artifact.Size || meta.SHA256 != artifact.SHA256 {
			t.Fatalf("did not reuse verified artifact metadata: %+v, want %+v", meta, artifact)
		}
		return meta
	}

	binary := inspect("chrpath-0.16-14.aarch64.rpm", "chrpath-0.16-14.aarch64.rpm")
	source := inspect("chrpath-0.16-14.src.rpm", "chrpath-0.16-14.src.rpm")
	if binary.SpecName != "chrpath" || source.SpecName != "chrpath" || binary.Arch != "aarch64" || source.Arch != "src" {
		t.Fatalf("unexpected chrpath metadata: binary=%+v source=%+v", binary, source)
	}
	if rpmIdentity(binary) == rpmIdentity(source) {
		t.Fatalf("binary and source RPM share identity: %q", rpmIdentity(binary))
	}
	signedSource := inspect("artifact-id.rpm", source.FileName)
	if signedSource.Arch != "src" || signedSource.SpecName != source.SpecName {
		t.Fatalf("signed source identity = %+v", signedSource)
	}

	subpackage := inspect("texlive-dhua-svn24035.0.11-2.noarch.rpm", "texlive-dhua-svn24035.0.11-2.noarch.rpm")
	if subpackage.SpecName != "texlive-split-g" || subpackage.Version != "svn24035.0.11" {
		t.Fatalf("subpackage origin = %+v", subpackage)
	}
}

func TestMaterializeSkipsOnlyConflictingRPMs(t *testing.T) {
	root := t.TempDir()
	store, err := upload.NewStore(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	// Each test RPM contains the header fields returned by rpm -qp.
	seal := func(job string, packages map[string]string) {
		t.Helper()
		var files []upload.ManifestFile
		for filename, name := range packages {
			data := []byte(name + "\t0\t1\t1\tnoarch\t" + job + "-1-1.src.rpm")
			meta := upload.UploadMetadata{
				Category: upload.CategoryArtifact, FileName: filename, RelativePath: "packages/" + filename,
				Size: int64(len(data)), SHA256: fmt.Sprintf("%x", sha256.Sum256(data)),
			}
			a, _, err := store.BeginUpload("project", job, filename, meta, 4096)
			if err != nil {
				t.Fatal(err)
			}
			tmp := store.TemporaryUploadPath("project", job, a.ID)
			if err := os.WriteFile(tmp, data, 0600); err != nil {
				t.Fatal(err)
			}
			if err := store.CompleteUpload("project", job, a, tmp); err != nil {
				t.Fatal(err)
			}
			files = append(files, upload.ManifestFile{
				ArtifactID: a.ID, Category: a.Category, RelativePath: a.RelativePath, Size: a.Size, SHA256: a.SHA256, Required: true,
			})
		}
		if _, err := store.CompleteManifest(ctx, "project", job, "runner", upload.CompleteManifestRequest{Files: files}); err != nil {
			t.Fatal(err)
		}
	}
	seal("split-v", map[string]string{"soul.rpm": "soul", "doc.rpm": "doc"})
	seal("split-y", map[string]string{"soul.rpm": "soul", "alias.rpm": "doc", "unique.rpm": "unique"})
	query := filepath.Join(root, "rpm")
	if err := os.WriteFile(query, []byte("#!/bin/sh\nif [ \"$2\" = --qf ]; then cat \"$4\"; fi\n"), 0755); err != nil {
		t.Fatal(err)
	}
	create := filepath.Join(root, "createrepo")
	if err := os.WriteFile(create, []byte("#!/bin/sh\nset -e\nmkdir -p \"$4/repodata\"\nls \"$4/Packages\" > \"$4/repodata/repomd.xml\"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	m := NewFilesystemMaterializer(root, Config{RPMQueryCommand: query, CreateRepoCommand: create, CreateRepoWorkers: 1}, store, "")
	materialize := func(t *testing.T, uid, base string, jobs ...string) (string, []RepositoryWarning) {
		t.Helper()
		record := RepositoryRecord{
			Project: "project", BuildName: "build", TargetArch: "x86_64",
			RepositoryUID: uid, BaseRepositoryUID: base, baseBuildName: "build",
		}
		for _, job := range jobs {
			record.Manifests = append(record.Manifests, ManifestReference{JobName: job})
		}
		result, err := m.Materialize(ctx, record)
		if err != nil {
			t.Fatal(err)
		}
		return VersionPath(root, record.Project, record.TargetArch, record.BuildName, uid), result.Warnings
	}
	if _, warnings := materialize(t, "base", "", "split-v"); len(warnings) != 0 {
		t.Fatalf("unexpected base warnings: %+v", warnings)
	}
	for _, tc := range []struct {
		uid, base string
		jobs      []string
	}{
		{"same-batch", "", []string{"split-v", "split-y"}},
		{"inherited", "base", []string{"split-y"}},
	} {
		t.Run(tc.uid, func(t *testing.T) {
			output := captureRepositoryLogs(t)
			path, warnings := materialize(t, tc.uid, tc.base, tc.jobs...)
			logs := output.String()
			if len(warnings) != 2 {
				t.Fatalf("expected two file conflicts, got %+v", warnings)
			}
			for _, message := range []string{
				"RPM filename conflict: soul.rpm from split-y has a different SHA-256, keeping the file from split-v",
				"RPM NEVRA conflict: skipping alias.rpm from split-y, keeping doc.rpm from split-v",
			} {
				want := RepositoryWarning{Code: "PackageConflict", JobName: "split-y", Message: message}
				if !slices.Contains(warnings, want) || !strings.Contains(logs, fmt.Sprintf("cause=%q", message)) {
					t.Fatalf("missing conflict details %+v in warnings %+v or logs %s", want, warnings, logs)
				}
			}
			for _, unwanted := range []string{" file=", " keptFile=", " spec=", " keptSpec=", root} {
				if strings.Contains(logs, unwanted) {
					t.Fatalf("unexpected conflict log field or local path: %s", logs)
				}
			}
			index, err := LoadIndex(path, tc.uid)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(index.Warnings, warnings) {
				t.Fatalf("index warnings = %+v, want %+v", index.Warnings, warnings)
			}
			if len(index.RPMs) != 3 || index.RPMs["soul.rpm"].SpecName != "split-v" || index.RPMs["doc.rpm"].SpecName != "split-v" || index.RPMs["unique.rpm"].SpecName != "split-y" {
				t.Fatalf("unexpected repository contents: %+v", index.RPMs)
			}
			files, err := os.ReadFile(filepath.Join(path, "repodata", "repomd.xml"))
			if err != nil || string(files) != "doc.rpm\nsoul.rpm\nunique.rpm\n" {
				t.Fatalf("createrepo saw %q, error: %v", files, err)
			}
			if digest, err := digestDirectory(path); err != nil || digest != index.RepositoryDigest {
				t.Fatalf("digest mismatch: %q, want %q, error: %v", digest, index.RepositoryDigest, err)
			}
		})
	}
}
