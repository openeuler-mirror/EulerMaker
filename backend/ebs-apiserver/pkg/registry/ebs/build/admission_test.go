package build

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	ebsv1 "ebs-api/ebs/v1"
	"ebs-apiserver/pkg/storage/es"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	request "k8s.io/apiserver/pkg/endpoints/request"
)

func TestReleaseDeletionAdmissionPreconditions(t *testing.T) {
	for _, scenario := range []string{"release", "missing uid", "wrong uid", "stale version", "not deleting", "nonterminal", "search stale", "unknown field"} {
		t.Run(scenario, func(t *testing.T) {
			f := newCoordinationFake()
			b := testBuild("old", "full")
			b.ResourceVersion = "1"
			b.Status.Phase = ebsv1.BuildSuccess
			now := metav1.Now()
			b.DeletionTimestamp = &now
			if scenario == "not deleting" {
				b.DeletionTimestamp = nil
			}
			if scenario == "nonterminal" {
				b.Status.Phase = ebsv1.BuildProcessing
			}
			f.persist(b)()
			m := testManager(f)
			gate, err := m.reserve(context.Background(), b, admissionGate)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := m.transition(context.Background(), gate, deletingGate, ""); err != nil {
				t.Fatal(err)
			}
			if scenario == "search stale" {
				m.list = &gateVisibility{buildQueries: m.list, visible: true}
			}
			body := `{"uid":"uid-old","resourceVersion":"1"}`
			switch scenario {
			case "missing uid":
				body = `{"resourceVersion":"1"}`
			case "wrong uid":
				body = `{"uid":"other","resourceVersion":"1"}`
			case "stale version":
				body = `{"uid":"uid-old","resourceVersion":"0"}`
			case "unknown field":
				body = `{"uid":"uid-old","resourceVersion":"1","force":true}`
			}
			responder := &fakeResponder{}
			ctx := request.WithNamespace(context.Background(), b.Namespace)
			handler, err := NewReleaseAdmissionStorage(m).(*releaseAdmission).Connect(ctx, b.Name, nil, responder)
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPost, "/release-admission", strings.NewReader(body))
			handler.ServeHTTP(httptest.NewRecorder(), req)
			_, gateErr := m.get(context.Background(), gate.id())
			if scenario == "release" {
				if responder.err != nil || !es.IsStatus(gateErr, 404) {
					t.Fatalf("release: %v gate: %v", responder.err, gateErr)
				}
			} else if responder.err == nil || gateErr != nil {
				t.Fatalf("unsafe release: error=%v gate=%v", responder.err, gateErr)
			}
		})
	}
}

func TestReleasedDeletionDoesNotBlockOrUnlockNewBuild(t *testing.T) {
	f := newCoordinationFake()
	b := testBuild("old", "full")
	b.Status.Phase = ebsv1.BuildSuccess
	f.persist(b)()
	m := testManager(f)
	ctx := request.WithNamespace(context.Background(), b.Namespace)
	_, _, err := m.deleteWithGate(ctx, b, false, func() (runtime.Object, bool, error) {
		now := metav1.Now()
		b.DeletionTimestamp = &now
		f.builds[b.Namespace+"/"+b.Name] = b.DeepCopy()
		return b, false, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.releaseDeletionAdmission(ctx, b); err != nil {
		t.Fatal(err)
	}
	// Old Build and its children still exist, but both kinds of new Build can enter.
	for _, typ := range []string{"single", "full"} {
		next := testBuild("new-"+typ, typ)
		if _, err := testManager(f).createWithGate(ctx, next, false, f.persist(next)); err != nil {
			t.Fatalf("%s blocked: %v", typ, err)
		}
	}
	next := testBuild("new-owner", "full")
	gate, err := m.reserve(ctx, next, admissionGate)
	if err != nil {
		t.Fatal(err)
	}
	gate, err = m.transition(ctx, gate, creating, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := testManager(f).releaseDeletionAdmission(ctx, b); err != nil {
		t.Fatal(err)
	}
	if _, _, err := m.deleteWithGate(ctx, b, false, func() (runtime.Object, bool, error) { return b, false, nil }); err != nil {
		t.Fatalf("delete retry blocked: %v", err)
	}
	m.afterWrite(ctx, b, true)
	current, err := m.get(ctx, gate.id())
	if err != nil || current.ClaimID != gate.ClaimID || current.State != creating {
		t.Fatalf("new owner's gate changed: %+v %v", current, err)
	}
}

func TestDeletingFullBuildIsNotAnIncrementalBaseline(t *testing.T) {
	f := newCoordinationFake()
	old := testBuild("z-deleting", "full")
	old.Status.Phase, old.Status.Stage = ebsv1.BuildSuccess, ebsv1.BuildStagePublish
	now := metav1.Now()
	old.DeletionTimestamp = &now
	f.persist(old)()
	m := testManager(f)
	ctx := request.WithNamespace(context.Background(), old.Namespace)
	next := testBuild("incremental", "incremental")
	if err := validateFullBuildBaseline(ctx, m.list, next); err == nil {
		t.Fatal("deleting full Build accepted as baseline")
	}
	earlier := testBuild("a-earlier", "full")
	earlier.Status.Phase, earlier.Status.Stage = ebsv1.BuildSuccess, ebsv1.BuildStagePublish
	f.persist(earlier)()
	if err := validateFullBuildBaseline(ctx, m.list, next); err != nil {
		t.Fatal(err)
	}
	// A deleting latest entry must not hide an earlier nonterminal Build.
	earlier.Status.Phase = ebsv1.BuildProcessing
	f.builds[earlier.Namespace+"/"+earlier.Name] = earlier
	if err := validateLatestBuild(ctx, m.list, next); !apierrors.IsConflict(err) {
		t.Fatalf("active earlier Build ignored: %v", err)
	}
}

func TestAdmissionReleaseRecoversLostCASResponse(t *testing.T) {
	f := newCoordinationFake()
	b := testBuild("old", "full")
	b.Status.Phase = ebsv1.BuildSuccess
	now := metav1.Now()
	b.DeletionTimestamp = &now
	f.persist(b)()
	m := testManager(f)
	ctx := request.WithNamespace(context.Background(), b.Namespace)
	gate, err := m.reserve(ctx, b, admissionGate)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.transition(ctx, gate, deletingGate, ""); err != nil {
		t.Fatal(err)
	}
	f.transitionUnknown = releasing
	if err := m.releaseDeletionAdmission(ctx, b); err == nil {
		t.Fatal("expected lost release response")
	}
	// The release decision survived the crash; the next apiserver may finish it.
	if _, _, err := testManager(f).recoverOne(ctx, gate.id()); err != nil {
		t.Fatal(err)
	}
	if _, err := m.get(ctx, gate.id()); !es.IsStatus(err, 404) {
		t.Fatalf("release not recovered: %v", err)
	}
	if err := m.releaseDeletionAdmission(ctx, b); err != nil {
		t.Fatalf("retry not idempotent: %v", err)
	}
}
