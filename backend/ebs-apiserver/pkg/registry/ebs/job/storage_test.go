package job

import (
	"context"
	"reflect"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	genericregistry "k8s.io/apiserver/pkg/registry/generic/registry"

	ebsv1 "ebs-api/ebs/v1"
)

func TestMatchJobByRunner(t *testing.T) {
	store := NewStorage().Resource.(*genericregistry.Store)
	predicate := store.PredicateFunc(labels.Everything(), fields.OneTermEqualSelector("status.runner", "runner-a"))
	matched, err := predicate.Matches(&ebsv1.Job{Status: ebsv1.JobStatus{Runner: "runner-a"}})
	if err != nil || !matched {
		t.Fatalf("expected assigned job to match: matched=%v err=%v", matched, err)
	}
	matched, err = predicate.Matches(&ebsv1.Job{Status: ebsv1.JobStatus{Runner: "runner-b"}})
	if err != nil || matched {
		t.Fatalf("expected other runner job not to match: matched=%v err=%v", matched, err)
	}
}

func TestJobStorageStrategies(t *testing.T) {
	s := NewStorage()
	store := s.Resource.(*genericregistry.Store)
	statusStore := s.Status.(*genericregistry.Store)
	ctx := context.Background()
	created := &ebsv1.Job{ObjectMeta: metav1.ObjectMeta{Finalizers: []string{"example.test/other"},
		Annotations: map[string]string{ebsv1.JobArchiveActionAnnotation: "delete"}},
		Status: ebsv1.JobStatus{Phase: ebsv1.JobRunning}}
	store.CreateStrategy.PrepareForCreate(ctx, created)
	if created.Status.Phase != ebsv1.JobPending || created.Status.Stage != ebsv1.JobStagePending {
		t.Fatalf("initial status=%+v", created.Status)
	}
	if !reflect.DeepEqual(created.Finalizers, []string{"example.test/other", ebsv1.JobArchiveFinalizer}) || len(created.Annotations) != 0 {
		t.Fatalf("initial lifecycle=%+v", created.ObjectMeta)
	}
	old := &ebsv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name: "job-a", Namespace: "project-a",
			Labels: map[string]string{"owner": "build-a", ebsv1.JobRetentionPeriodLabel: "12h"},
		},
		Status: ebsv1.JobStatus{Phase: ebsv1.JobRunning, Runner: "runner-a"},
	}
	old.Spec.Payload = "payload"
	updated := old.DeepCopy()
	updated.Spec.Resources.Limits = map[string]string{"memory": "4Gi"}
	updated.Status = ebsv1.JobStatus{}
	store.UpdateStrategy.PrepareForUpdate(ctx, updated, old)
	if updated.Spec.Resources.Requests["memory"] != "4Gi" {
		t.Fatalf("updated resources=%+v", updated.Spec.Resources)
	}
	if !reflect.DeepEqual(updated.Status, old.Status) {
		t.Fatalf("ordinary update status=%+v", updated.Status)
	}
	updated.Spec.Payload = "modified"
	updated.Labels = map[string]string{"owner": "other"}
	updated.Status.Phase = ebsv1.JobSucceeded
	statusStore.UpdateStrategy.PrepareForUpdate(ctx, updated, old)
	if !reflect.DeepEqual(updated.Spec, old.Spec) || !reflect.DeepEqual(updated.Labels, old.Labels) || updated.Status.Phase != ebsv1.JobSucceeded {
		t.Fatalf("status update=%+v", updated)
	}
}

func TestJobStorageRejectsPrivilegedRuntime(t *testing.T) {
	store := NewStorage().Resource.(*genericregistry.Store)
	ctx := context.Background()
	old := &ebsv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "job", Namespace: "project"}}
	store.CreateStrategy.PrepareForCreate(ctx, old)
	job := old.DeepCopy()
	job.Spec.RuntimeSpec = runtime.RawExtension{Raw: []byte(`{"image":"build:test","privileged":true}`)}
	store.CreateStrategy.PrepareForCreate(ctx, job)
	createErrs := store.CreateStrategy.Validate(ctx, job)
	store.UpdateStrategy.PrepareForUpdate(ctx, job, old)
	updateErrs := store.UpdateStrategy.ValidateUpdate(ctx, job, old)
	for _, errs := range []field.ErrorList{createErrs, updateErrs} {
		if len(errs) != 1 || errs[0].Field != "spec.runtimeSpec.privileged" || errs[0].Type != field.ErrorTypeForbidden {
			t.Fatalf("privileged runtime validation = %v", errs)
		}
	}
	job.Spec.RuntimeSpec.Raw = []byte(`{"image":"build:test","privileged":false}`)
	if errs := store.CreateStrategy.Validate(ctx, job); len(errs) != 0 {
		t.Fatalf("non-privileged create rejected: %v", errs)
	}
	if errs := store.UpdateStrategy.ValidateUpdate(ctx, job, old); len(errs) != 0 {
		t.Fatalf("non-privileged update rejected: %v", errs)
	}
}

func TestJobSourcePlanStrategies(t *testing.T) {
	s := NewStorage()
	store := s.Resource.(*genericregistry.Store)
	statusStore := s.Status.(*genericregistry.Store)
	ctx := context.Background()
	job := &ebsv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "job", Namespace: "project"}}
	job.Spec.Payload = `{"origin_url":"https://example.com/pkg.git","clone_url":"git-server:///git/example.com/pkg.git",` +
		`"commit_id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","source_plan":{"version":1,"manifest_present":false,` +
		`"sources":[{"name":"main","origin_url":"https://example.com/pkg.git",` +
		`"clone_url":"git-server:///git/example.com/pkg.git","commit_id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}]}}`
	store.CreateStrategy.PrepareForCreate(ctx, job)
	if errs := store.CreateStrategy.Validate(ctx, job); len(errs) != 0 {
		t.Fatal(errs)
	}
	invalid := job.DeepCopy()
	invalid.Spec.Payload = strings.ReplaceAll(job.Spec.Payload, strings.Repeat("a", 40), "refs/heads/main")
	store.CreateStrategy.PrepareForCreate(ctx, invalid)
	if errs := store.CreateStrategy.Validate(ctx, invalid); len(errs) == 0 {
		t.Fatal("create accepted moving source reference")
	}
	updated := job.DeepCopy()
	updated.Spec.Payload = "{}"
	store.UpdateStrategy.PrepareForUpdate(ctx, updated, job)
	if errs := store.UpdateStrategy.ValidateUpdate(ctx, updated, job); len(errs) != 1 || errs[0].Field != "spec.payload.source_plan" {
		t.Fatalf("update removed plan: %v", errs)
	}
	statusStore.UpdateStrategy.PrepareForUpdate(ctx, updated, job)
	if updated.Spec.Payload != job.Spec.Payload {
		t.Fatal("status update changed source plan")
	}
}
