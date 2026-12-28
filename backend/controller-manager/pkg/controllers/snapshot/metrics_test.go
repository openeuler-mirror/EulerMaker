package snapshot

import (
	"bytes"
	"fmt"
	"log"
	"maps"
	"slices"
	"strings"
	"testing"

	ebsv1 "ebs-api/ebs/v1"
)

func TestRecordStatusTruncatesPackageNames(t *testing.T) {
	for _, count := range []int{1, 3, 4, 5000} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			before, _ := baseObjects(nil)
			after := before.DeepCopy()
			after.Status.PackageRepoStatuses = make(map[string]ebsv1.PackageRepoStatus)
			for i := count - 1; i >= 0; i-- {
				after.Status.PackageRepoStatuses[fmt.Sprintf("pkg-%04d", i)] = ebsv1.PackageRepoStatus{CommitID: "commit"}
			}
			var output bytes.Buffer
			oldWriter := log.Writer()
			log.SetOutput(&output)
			t.Cleanup(func() { log.SetOutput(oldWriter) })
			c := newTestController(t, &fakeClient{}, &fakeGitClient{}, Config{})
			c.recordStatus(before, after, slices.Collect(maps.Keys(after.Status.PackageRepoStatuses)))
			shown := min(count, 3)
			names := make([]string, shown)
			for i := range names {
				names[i] = fmt.Sprintf("pkg-%04d", i)
			}
			want := fmt.Sprintf("package_count=%d package_names=%q omitted_count=%d", count, names, count-shown)
			if !strings.Contains(output.String(), want) || strings.Count(output.String(), "\n") != 1 || strings.Contains(output.String(), "pkg-0003") {
				t.Fatalf("unexpected summary: %s", output.String())
			}
		})
	}
}

func TestRecordStatusGroupsSuccessAndSeparatesErrors(t *testing.T) {
	before, _ := baseObjects(nil)
	before.Status.Phase = ebsv1.SnapshotProcessing
	before.Status.PackageRepoStatuses = map[string]ebsv1.PackageRepoStatus{
		"unchanged": {CommitID: "old"},
	}
	after := before.DeepCopy()
	after.Status.PackageRepoStatuses["z"] = ebsv1.PackageRepoStatus{CommitID: "z-commit"}
	after.Status.PackageRepoStatuses["a"] = ebsv1.PackageRepoStatus{CommitID: "a-commit"}
	after.Status.PackageRepoStatuses["bad"] = ebsv1.PackageRepoStatus{Error: &ebsv1.PackageRepoError{Code: ebsv1.PackageRepoSyncFailed, Retryable: true, Message: "secret remote error"}}
	after.Status.PackageRepoStatuses["empty"] = ebsv1.PackageRepoStatus{}
	c := newTestController(t, &fakeClient{}, &fakeGitClient{}, Config{})
	var output bytes.Buffer
	oldWriter := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(oldWriter) })
	c.recordStatus(before, after, []string{"z", "bad", "empty", "a"})
	lines := strings.Split(strings.TrimSpace(output.String()), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], `package_name="bad"`) || !strings.Contains(lines[0], `reason="SyncFailed"`) {
		t.Fatalf("unexpected error logs: %s", output.String())
	}
	if !strings.Contains(lines[1], `package_count=2 package_names=["a" "z"]`) || !strings.Contains(lines[1], "reason=PackagesResolved") {
		t.Fatalf("unexpected success log: %s", lines[1])
	}
	if strings.Contains(output.String(), "unchanged") || strings.Contains(output.String(), "secret") || strings.Contains(output.String(), "empty") {
		t.Fatalf("unexpected package or sensitive data: %s", output.String())
	}
	output.Reset()
	c.recordStatus(after, after.DeepCopy(), nil)
	if output.Len() != 0 {
		t.Fatalf("unchanged status logged: %s", output.String())
	}
	output.Reset()
	onlyError := after.DeepCopy()
	onlyError.Status.PackageRepoStatuses["bad"].Error.Code = ebsv1.PackageRepoRetryExhausted
	c.recordStatus(after, onlyError, []string{"bad"})
	if strings.Contains(output.String(), "PackagesResolved") || strings.Count(output.String(), "\n") != 1 {
		t.Fatalf("error-only cycle emitted summary: %s", output.String())
	}
}
