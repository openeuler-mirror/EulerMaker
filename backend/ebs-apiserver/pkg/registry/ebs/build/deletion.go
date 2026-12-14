package build

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/internalversion"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	request "k8s.io/apiserver/pkg/endpoints/request"

	ebsv1 "ebs-api/ebs/v1"
	"ebs-apiserver/pkg/storage/es"
	"ebs-apiserver/pkg/storage/esstore"
)

const admissionGate = "target-admission"
const deletingGate = "Deleting"

// The durable gate serializes admission across apiservers, including single builds.
// Creation releases it after persistence; deletion holds it until publication has been detached.
func (m *ClaimManager) createWithGate(ctx context.Context, obj runtime.Object, dryRun bool, persist func() (runtime.Object, error)) (runtime.Object, error) {
	b := obj.(*ebsv1.Build)
	if dryRun {
		if err := m.checkGate(ctx, b); err != nil {
			return nil, err
		}
		return m.create(ctx, obj, true, persist)
	}
	gate, err := m.reserve(ctx, b, admissionGate)
	if err != nil {
		return nil, err
	}
	gate, err = m.transition(ctx, gate, creating, "")
	if err != nil {
		return nil, coordinationError(err)
	}
	sent := false
	result, err := m.create(ctx, obj, false, func() (runtime.Object, error) { sent = true; return persist() })
	if err == nil || !sent || rejectedWrite(err) {
		m.cleanup(context.WithoutCancel(ctx), gate, "Admitted")
	}
	return result, err
}

func rejectedWrite(err error) bool {
	return apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err) || apierrors.IsInvalid(err) || apierrors.IsBadRequest(err) || apierrors.IsForbidden(err) || apierrors.IsNotFound(err)
}

func (m *ClaimManager) deleteWithGate(ctx context.Context, obj runtime.Object, dryRun bool, persist func() (runtime.Object, bool, error)) (runtime.Object, bool, error) {
	b := obj.(*ebsv1.Build)
	ctx = request.WithNamespace(ctx, b.Namespace)

	// Single builds never become publication baselines, so deletion needs neither
	// target-wide admission nor cross-build dependency checks. Accepted deletion
	// retries also bypass admission: cleanup may already have released its gate.
	if b.Spec.BuildType == ebsv1.BuildTypeSingle || b.DeletionTimestamp != nil {
		return persist()
	}

	gate, err := m.get(ctx, coordinationID(admissionGate, b.Namespace, b.Spec.Arch))
	if err == nil && gate.State == deletingGate && gate.BuildName == b.Name {
		// An earlier DELETE may have lost its response before marking deletion.
		// Retry under the same durable gate, without releasing it on a CAS conflict:
		// the earlier request may still be in flight.
		if err := m.validateDeletion(ctx, b); err != nil {
			return nil, false, err
		}
		return persist()
	}
	if err != nil && !es.IsStatus(err, 404) {
		return nil, false, coordinationError(err)
	}
	if err == nil {
		return nil, false, claimConflict(gate.claim)
	}

	if dryRun {
		if err := m.checkGate(ctx, b); err != nil {
			return nil, false, err
		}
		if err := m.validateDeletion(ctx, b); err != nil {
			return nil, false, err
		}
		return persist()
	}
	gate, err = m.reserve(ctx, b, admissionGate)
	if err != nil {
		return nil, false, err
	}
	if err := m.validateDeletion(ctx, b); err != nil {
		m.cleanup(ctx, gate, "DeleteNotSent")
		return nil, false, err
	}
	gate, err = m.transition(ctx, gate, deletingGate, "")
	if err != nil {
		return nil, false, coordinationError(err)
	}
	result, deleted, err := persist()
	if deleted {
		m.cleanup(context.WithoutCancel(ctx), gate, "Deleted")
	}
	return result, deleted, err
}

func (m *ClaimManager) validateDeletion(ctx context.Context, b *ebsv1.Build) error {
	ctx = esstore.WithSourceFilter(ctx, es.SourceFilter{Includes: []string{"data.metadata.name", "data.metadata.deletionTimestamp", "data.status.phase", "data.status.stage", "data.status.baseBuildRef"}})
	options := &internalversion.ListOptions{LabelSelector: labels.SelectorFromSet(labels.Set{ebsv1.BuildTargetArchLabel: b.Spec.Arch}), Limit: 100}
	latestSeen := false
	for {
		obj, err := m.list.List(ctx, options)
		if err != nil {
			return err
		}
		list, ok := obj.(*ebsv1.BuildList)
		if !ok {
			return apierrors.NewInternalError(fmt.Errorf("expected BuildList, got %T", obj))
		}
		for _, other := range list.Items {
			if other.DeletionTimestamp != nil {
				continue
			}
			published := other.Status.Phase == ebsv1.BuildSuccess && other.Status.Stage == ebsv1.BuildStagePublish
			if published && !latestSeen {
				latestSeen = true
				if b.Status.Phase == ebsv1.BuildSuccess && b.Status.Stage == ebsv1.BuildStagePublish && other.Name != b.Name {
					return buildDeletionConflict(b.Name, "BuildNotLatestPublished", fmt.Sprintf("only the latest published build can be deleted; latest is %s", other.Name))
				}
			}
			if other.Name == b.Name {
				continue
			}
			if !other.Status.Phase.IsTerminal() {
				return buildDeletionConflict(b.Name, "BuildTargetBusy", fmt.Sprintf("build %s is still active on this target", other.Name))
			}
			if other.Status.BaseBuildRef != nil && other.Status.BaseBuildRef.Name == b.Name {
				return buildDeletionConflict(b.Name, "BuildDependency", fmt.Sprintf("build %s references this baseline", other.Name))
			}
		}
		if list.Continue == "" {
			return nil
		}
		options.Continue = list.Continue
	}
}

func (m *ClaimManager) checkGate(ctx context.Context, b *ebsv1.Build) error {
	gate, err := m.get(ctx, coordinationID(admissionGate, b.Namespace, b.Spec.Arch))
	if es.IsStatus(err, 404) {
		return nil
	}
	if err != nil {
		return coordinationError(err)
	}
	return claimConflict(gate.claim)
}

// Keep the standard Conflict response while exposing a stable cause for callers.
func buildDeletionConflict(name, cause, message string) *apierrors.StatusError {
	err := apierrors.NewConflict(ebsv1.Resource("builds"), name, fmt.Errorf("%s", message))
	err.ErrStatus.Details.Causes = []metav1.StatusCause{{Type: metav1.CauseType(cause), Message: message}}
	return err
}
