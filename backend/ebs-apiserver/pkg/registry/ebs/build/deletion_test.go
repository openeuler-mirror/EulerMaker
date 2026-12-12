package build

import (
	"context"
	"ebs-apiserver/pkg/storage/es"
	"k8s.io/apimachinery/pkg/apis/meta/internalversion"
	"testing"

	ebsv1 "ebs-api/ebs/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	request "k8s.io/apiserver/pkg/endpoints/request"
)

func TestDeletionEligibility(t *testing.T) {
	for _, scenario := range []string{"last", "previous", "dependency", "active", "deleting", "other-arch"} {
		t.Run(scenario, func(t *testing.T) {
			f := newCoordinationFake()
			b := testBuild("b", "full")
			b.Status.Phase, b.Status.Stage = ebsv1.BuildSuccess, ebsv1.BuildStagePublish
			f.persist(b)()
			other := testBuild("a", "full")
			other.Status.Phase, other.Status.Stage = ebsv1.BuildSuccess, ebsv1.BuildStagePublish
			switch scenario {
			case "previous":
				other.Name = "c"
			case "dependency":
				other.Status.BaseBuildRef = &ebsv1.BaseBuildRef{Name: b.Name}
			case "active":
				other.Status.Phase = ebsv1.BuildPending
			case "deleting":
				now := metav1.Now()
				other.DeletionTimestamp = &now
			case "other-arch":
				other.Spec.Arch = "other"
				other.Labels[ebsv1.BuildTargetArchLabel] = "other"
				other.Status.Phase = ebsv1.BuildPending
			}
			f.persist(other)()
			err := testManager(f).validateDeletion(request.WithNamespace(context.Background(), b.Namespace), b)
			allowed := scenario == "last" || scenario == "other-arch"
			if allowed && err != nil || !allowed && !apierrors.IsConflict(err) {
				t.Fatalf("allowed=%v error=%v", allowed, err)
			}
			if !allowed {
				expected := map[string]string{"previous": "BuildNotLatestPublished", "dependency": "BuildDependency", "active": "BuildTargetBusy", "deleting": "BuildTargetBusy"}[scenario]
				status := err.(*apierrors.StatusError).ErrStatus
				if len(status.Details.Causes) != 1 || string(status.Details.Causes[0].Type) != expected {
					t.Fatalf("missing structured deletion cause: %+v", status.Details)
				}
			}
		})
	}
}

func TestDeleteGateSurvivesRestartAndBlocksAllBuildTypes(t *testing.T) {
	f := newCoordinationFake()
	b := testBuild("b", "full")
	b.Status.Phase = ebsv1.BuildSuccess
	f.persist(b)()
	m := testManager(f)
	_, _, err := m.deleteWithGate(context.Background(), b, false, func() (runtime.Object, bool, error) {
		now := metav1.Now()
		f.builds[b.Namespace+"/"+b.Name].DeletionTimestamp = &now
		return b, false, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	m = testManager(f)
	if _, _, err := m.recoverOne(context.Background(), coordinationID(admissionGate, b.Namespace, b.Spec.Arch)); err != nil {
		t.Fatal(err)
	}
	for _, typ := range []string{"full", "single"} {
		next := testBuild("c", typ)
		if _, err := m.createWithGate(context.Background(), next, false, f.persist(next)); !apierrors.IsConflict(err) {
			t.Fatalf("%s admitted during cleanup: %v", typ, err)
		}
	}
	delete(f.builds, b.Namespace+"/"+b.Name)
	if _, _, err := m.recoverOne(context.Background(), coordinationID(admissionGate, b.Namespace, b.Spec.Arch)); err != nil {
		t.Fatal(err)
	}
	next := testBuild("d", "full")
	if _, err := m.createWithGate(context.Background(), next, false, f.persist(next)); err != nil {
		t.Fatal(err)
	}
}

func TestDeleteDryRunDoesNotWriteClaims(t *testing.T) {
	f := newCoordinationFake()
	b := testBuild("b", "full")
	b.Status.Phase = ebsv1.BuildSuccess
	f.persist(b)()
	_, _, err := testManager(f).deleteWithGate(context.Background(), b, true, func() (runtime.Object, bool, error) { return b, false, nil })
	if err != nil || f.seq != 0 || len(f.docs) != 0 {
		t.Fatalf("dry-run mutated coordination: seq=%d err=%v", f.seq, err)
	}
}

func TestCreateAdmissionBlocksDeletionBeforeBuildExists(t *testing.T) {
	f := newCoordinationFake()
	old := testBuild("a", "full")
	old.Status.Phase = ebsv1.BuildSuccess
	f.persist(old)()
	next := testBuild("b", "single")
	m := testManager(f)
	_, err := m.createWithGate(context.Background(), next, false, func() (runtime.Object, error) {
		_, _, err := testManager(f).deleteWithGate(context.Background(), old, false, func() (runtime.Object, bool, error) {
			t.Fatal("delete persisted while creation in flight")
			return nil, false, nil
		})
		if !apierrors.IsConflict(err) {
			t.Fatalf("expected conflict, got %v", err)
		}
		return f.persist(next)()
	})
	if err != nil {
		t.Fatal(err)
	}
}

type gateVisibility struct {
	buildQueries
	visible bool
}

func (v *gateVisibility) Exists(context.Context, *internalversion.ListOptions) (bool, error) {
	return v.visible, nil
}

func TestGateRecoveryWaitsForSearchVisibility(t *testing.T) {
	for _, state := range []string{creating, deletingGate} {
		t.Run(state, func(t *testing.T) {
			f := newCoordinationFake()
			m := testManager(f)
			b := testBuild("b", "single")
			if state == creating {
				f.persist(b)()
			}
			gate, err := m.reserve(context.Background(), b, admissionGate)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = m.transition(context.Background(), gate, state, ""); err != nil {
				t.Fatal(err)
			}
			visibility := &gateVisibility{buildQueries: m.list, visible: state == deletingGate}
			m.list = visibility
			if _, _, err = m.recoverOne(context.Background(), gate.id()); err != nil {
				t.Fatal(err)
			}
			if _, err = m.get(context.Background(), gate.id()); err != nil {
				t.Fatalf("gate released before refresh: %v", err)
			}
			visibility.visible = !visibility.visible
			if _, _, err = m.recoverOne(context.Background(), gate.id()); err != nil {
				t.Fatal(err)
			}
			if _, err = m.get(context.Background(), gate.id()); !es.IsStatus(err, 404) {
				t.Fatalf("gate not released after refresh: %v", err)
			}
		})
	}
}

func TestDeleteRetriesUnknownWriteUnderSameGate(t *testing.T) {
	f := newCoordinationFake()
	b := testBuild("b", "full")
	b.Status.Phase = ebsv1.BuildSuccess
	f.persist(b)()
	m := testManager(f)
	if _, _, err := m.deleteWithGate(context.Background(), b, false, func() (runtime.Object, bool, error) { return nil, false, errUnknown }); err == nil {
		t.Fatal("expected unknown write")
	}
	m = testManager(f)
	_, _, err := m.deleteWithGate(context.Background(), b, false, func() (runtime.Object, bool, error) {
		now := metav1.Now()
		f.builds[b.Namespace+"/"+b.Name].DeletionTimestamp = &now
		return b, false, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	next := testBuild("next", "single")
	if _, err := m.createWithGate(context.Background(), next, false, f.persist(next)); !apierrors.IsConflict(err) {
		t.Fatalf("retry released deletion gate: %v", err)
	}
}

func TestOverlappingDeleteConflictCannotReleaseAcceptedDeletion(t *testing.T) {
	f := newCoordinationFake()
	b := testBuild("b", "full")
	b.Status.Phase = ebsv1.BuildSuccess
	f.persist(b)()
	m := testManager(f)
	_, _, err := m.deleteWithGate(context.Background(), b, false, func() (runtime.Object, bool, error) {
		_, _, retryErr := testManager(f).deleteWithGate(context.Background(), b, false, func() (runtime.Object, bool, error) {
			now := metav1.Now()
			f.builds[b.Namespace+"/"+b.Name].DeletionTimestamp = &now
			return b, false, nil
		})
		if retryErr != nil {
			t.Fatal(retryErr)
		}
		return nil, false, apierrors.NewConflict(ebsv1.Resource("builds"), b.Name, errUnknown)
	})
	if !apierrors.IsConflict(err) {
		t.Fatal(err)
	}
	next := testBuild("next", "single")
	if _, err := m.createWithGate(context.Background(), next, false, f.persist(next)); !apierrors.IsConflict(err) {
		t.Fatalf("stale DELETE released gate: %v", err)
	}
}
