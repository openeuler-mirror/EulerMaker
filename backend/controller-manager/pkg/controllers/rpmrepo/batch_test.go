package rpmrepo

import (
	"strings"
	"testing"
	"time"

	ebsv1 "ebs-api/ebs/v1"
)

func TestSelectBatchBreaksCreationTimeTiesByNameAndUID(t *testing.T) {
	created := time.Unix(5, 0)
	jobs := []ebsv1.Job{
		newSucceededJob("job-b", "kernel", "uid-a", created),
		newSucceededJob("job-a", "gcc", "uid-c", created),
		newSucceededJob("job-a", "glibc", "uid-b", created),
	}
	candidates := []candidate{{&jobs[0], "kernel"}, {&jobs[1], "gcc"}, {&jobs[2], "glibc"}}
	inputs := selectBatch(candidates, 2)
	if len(inputs) != 2 || inputs[0].SpecName != "glibc" || inputs[1].SpecName != "gcc" {
		t.Fatalf("unexpected tie breaking: %+v", inputs)
	}
	if jobs[0].Name != "job-b" || jobs[1].UID != "uid-c" {
		t.Fatal("batch selection reordered the source Job list")
	}
}

func TestRepositoryUIDIsStableAndOrderIndependent(t *testing.T) {
	base := []ebsv1.RepositoryInput{{JobName: "job-a", SpecName: "gcc"}, {JobName: "job-b", SpecName: "kernel"}}
	first, err := repositoryUID("project", "build-a", "base-1", repositoryRequests(base))
	if err != nil {
		t.Fatalf("repositoryUID: %v", err)
	}
	reordered, err := repositoryUID("project", "build-a", "base-1", repositoryRequests([]ebsv1.RepositoryInput{base[1], base[0]}))
	if err != nil {
		t.Fatalf("repositoryUID: %v", err)
	}
	if first != reordered {
		t.Fatalf("repositoryUID must not depend on input order: %s != %s", first, reordered)
	}
	if len(first) != 64 || strings.ToLower(first) != first {
		t.Fatalf("repositoryUID must be a lowercase hex digest, got %q", first)
	}
	for _, changed := range []struct {
		project, buildName, base string
		inputs                   []ebsv1.RepositoryInput
	}{
		{"project-2", "build-a", "base-1", base},
		{"project", "build-b", "base-1", base},
		{"project", "build-a", "base-2", base},
		{"project", "build-a", "base-1", []ebsv1.RepositoryInput{base[0]}},
	} {
		other, err := repositoryUID(changed.project, changed.buildName, changed.base, repositoryRequests(changed.inputs))
		if err != nil {
			t.Fatalf("repositoryUID: %v", err)
		}
		if other == first {
			t.Fatalf("repositoryUID must change with project/build name/base/inputs")
		}
	}
	if _, err := repositoryUID("project", "build-a", "base-1", nil); err == nil {
		t.Fatalf("repositoryUID must reject an empty batch")
	}
}

func TestUnionSortedNamesDeduplicatesAndSorts(t *testing.T) {
	got := unionSortedNames([]string{"b", "a"}, []ebsv1.RepositoryInput{{JobName: "a"}, {JobName: "c"}, {JobName: ""}})
	want := []string{"a", "b", "c"}
	if len(got) != len(want) {
		t.Fatalf("unionSortedNames = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("unionSortedNames = %v, want %v", got, want)
		}
	}
}

func TestRepositoryRequestsAreOrderedByJobName(t *testing.T) {
	manifests := repositoryRequests([]ebsv1.RepositoryInput{{JobName: "job-b"}, {JobName: "job-a"}})
	if len(manifests) != 2 || manifests[0].JobName != "job-a" || manifests[1].JobName != "job-b" {
		t.Fatalf("repositoryRequests must order manifests by Job name, got %+v", manifests)
	}
}

func TestBatchHelpersHandleInvalidInput(t *testing.T) {
	if _, err := repositoryUID("", testBuild, "", []ManifestReference{{JobName: "job-a"}}); err == nil {
		t.Fatalf("an empty project must be rejected")
	}
	if _, err := repositoryUID(testProject, "", "", []ManifestReference{{JobName: "job-a"}}); err == nil {
		t.Fatalf("an empty build name must be rejected")
	}
	if got := unionSortedNames([]string{"", "job-a"}, []ebsv1.RepositoryInput{{JobName: ""}, {JobName: "job-b"}}); len(got) != 2 {
		t.Fatalf("empty names must be skipped, got %v", got)
	}
}
