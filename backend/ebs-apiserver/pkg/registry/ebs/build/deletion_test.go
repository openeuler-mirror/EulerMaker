package build

import (
	"context"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/internalversion"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	request "k8s.io/apiserver/pkg/endpoints/request"

	ebsv1 "ebs-api/ebs/v1"
	"ebs-apiserver/pkg/storage/es"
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
			allowed := scenario == "last" || scenario == "other-arch" || scenario == "deleting"
			if allowed && err != nil || !allowed && !apierrors.IsConflict(err) {
				t.Fatalf("allowed=%v error=%v", allowed, err)
			}
			if !allowed {
				expected := map[string]string{"previous": "BuildNotLatestPublished", "dependency": "BuildDependency", "active": "BuildTargetBusy"}[scenario]
				status := err.(*apierrors.StatusError).ErrStatus
				if len(status.Details.Causes) != 1 || string(status.Details.Causes[0].Type) != expected {
					t.Fatalf("missing structured deletion cause: %+v", status.Details)
				}
			}
		})
	}
}

func TestDeleteGateSurvivesRestartUntilDetachmentOrPhysicalDeletion(t *testing.T) {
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

func TestSingleDeletionIgnoresOtherTargetActivity(t *testing.T) {
	for _, typ := range []string{"full", "incremental", "specified"} {
		for _, state := range []string{creating, deletingGate} {
			for _, dryRun := range []bool{false, true} {
				t.Run(typ+"/"+state+map[bool]string{false: "/delete", true: "/dry-run"}[dryRun], func(t *testing.T) {
					f := newCoordinationFake()
					m := testManager(f)
					single := testBuild("single", "single")
					single.Status.Phase = ebsv1.BuildSuccess
					f.persist(single)()
					other := testBuild("other", typ)
					other.Status.Phase = ebsv1.BuildProcessing
					if state == deletingGate {
						other.Status.Phase = ebsv1.BuildSuccess
						now := metav1.Now()
						other.DeletionTimestamp = &now
					}
					f.persist(other)()
					gate, err := m.reserve(context.Background(), other, admissionGate)
					if err != nil {
						t.Fatal(err)
					}
					gate, err = m.transition(context.Background(), gate, state, "")
					if err != nil {
						t.Fatal(err)
					}
					seq := f.seq
					persisted := false
					_, _, err = m.deleteWithGate(context.Background(), single, dryRun, func() (runtime.Object, bool, error) {
						persisted = true
						return single, false, nil
					})
					if err != nil || !persisted {
						t.Fatalf("single deletion blocked by unrelated target activity: %v", err)
					}
					current, err := m.get(context.Background(), gate.id())
					if err != nil || current.ClaimID != gate.ClaimID || current.State != state || f.seq != seq {
						t.Fatalf("single deletion modified target admission: %+v, %v", current, err)
					}
				})
			}
		}
	}
}

func TestSingleDeletionDoesNotBlockNewBuilds(t *testing.T) {
	f := newCoordinationFake()
	single := testBuild("single", "single")
	single.Status.Phase = ebsv1.BuildSuccess
	f.persist(single)()
	m := testManager(f)
	_, _, err := m.deleteWithGate(context.Background(), single, false, func() (runtime.Object, bool, error) {
		now := metav1.Now()
		single.DeletionTimestamp = &now
		f.builds[single.Namespace+"/"+single.Name] = single.DeepCopy()
		// Another apiserver can admit builds while the single build is still cleaning up.
		for _, typ := range []string{"full", "single"} {
			next := testBuild("next-"+typ, typ)
			if _, err := testManager(f).createWithGate(context.Background(), next, false, f.persist(next)); err != nil {
				t.Fatalf("%s creation blocked by single cleanup: %v", typ, err)
			}
		}
		return single, false, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.get(context.Background(), coordinationID(admissionGate, single.Namespace, single.Spec.Arch)); !es.IsStatus(err, 404) {
		t.Fatalf("single cleanup retained target admission: %v", err)
	}
}

func TestSingleDeletionNeedsNoCoordinationOrBuildQueries(t *testing.T) {
	for _, dryRun := range []bool{false, true} {
		single := testBuild("single", "single")
		single.Status.Phase = ebsv1.BuildSuccess
		// No coordination store or build lister is needed for single deletion.
		m := &ClaimManager{}
		persisted := false
		_, _, err := m.deleteWithGate(context.Background(), single, dryRun, func() (runtime.Object, bool, error) {
			persisted = true
			return single, false, nil
		})
		if err != nil || !persisted {
			t.Fatalf("single deletion failed: %v", err)
		}
	}
}
