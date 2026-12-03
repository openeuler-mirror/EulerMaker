package snapshot

import (
	"context"
	"strings"
	"testing"

	ebsv1 "ebs-api/ebs/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	genericregistry "k8s.io/apiserver/pkg/registry/generic/registry"
)

func TestSnapshotStorageSourceAdmission(t *testing.T) {
	s := NewStorage()
	obj := &ebsv1.Snapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "snapshot",
			Namespace:       "project",
			ResourceVersion: "1",
		},
		Spec: ebsv1.SnapshotSpec{
			PackageRepos: []ebsv1.PackageRepo{{Name: "pkg", URL: "https://example.com/pkg"}},
		},
	}
	obj.Status.PackageRepoStatuses = map[string]ebsv1.PackageRepoStatus{"pkg": {CommitID: strings.Repeat("a", 40)}}
	resource := s.Resource.(*genericregistry.Store)
	resource.CreateStrategy.PrepareForCreate(context.Background(), obj)
	if len(obj.Status.PackageRepoStatuses) != 0 {
		t.Fatal("create accepted client status")
	}
	old := obj.DeepCopy()
	obj.Status.Phase = ebsv1.SnapshotActive
	obj.Status.PackageRepoStatuses = map[string]ebsv1.PackageRepoStatus{"pkg": {CommitID: strings.Repeat("a", 40), CloneURL: "git-server:///pkg"}}
	status := s.Status.(*genericregistry.Store)
	status.UpdateStrategy.PrepareForUpdate(context.Background(), obj, old)
	if errs := status.UpdateStrategy.ValidateUpdate(context.Background(), obj, old); len(errs) == 0 {
		t.Fatal("status validation was not wired")
	}
	obj = old.DeepCopy()
	obj.Spec.DefaultRef = "refs/heads/changed"
	resource.UpdateStrategy.PrepareForUpdate(context.Background(), obj, old)
	if errs := resource.UpdateStrategy.ValidateUpdate(context.Background(), obj, old); len(errs) == 0 {
		t.Fatal("main update changed frozen input")
	}
}
