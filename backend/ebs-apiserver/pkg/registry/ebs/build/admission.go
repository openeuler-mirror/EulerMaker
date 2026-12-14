package build

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	ebsv1 "ebs-api/ebs/v1"
	"ebs-apiserver/pkg/storage/es"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/internalversion"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apiserver/pkg/registry/rest"
)

// releaseAdmission is an internal controller action, not exposed by Gateway.
// The caller must first fence publication and durably detach current in Artifact Manager.
type releaseAdmission struct{ manager *ClaimManager }

func NewReleaseAdmissionStorage(manager *ClaimManager) rest.Storage {
	return &releaseAdmission{manager: manager}
}

func (*releaseAdmission) NamespaceScoped() bool                             { return true }
func (*releaseAdmission) New() runtime.Object                               { return &ebsv1.Build{} }
func (*releaseAdmission) Destroy()                                          {}
func (*releaseAdmission) NewConnectOptions() (runtime.Object, bool, string) { return nil, false, "" }
func (*releaseAdmission) ConnectMethods() []string                          { return []string{http.MethodPost} }

func (a *releaseAdmission) Connect(ctx context.Context, name string, _ runtime.Object, responder rest.Responder) (http.Handler, error) {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var pre metav1.Preconditions
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&pre); err != nil {
			responder.Error(apierrors.NewBadRequest("invalid preconditions"))
			return
		}
		if err := decoder.Decode(new(any)); err != io.EOF {
			responder.Error(apierrors.NewBadRequest("expected a single JSON object"))
			return
		}
		if pre.UID == nil || *pre.UID == "" || pre.ResourceVersion == nil || *pre.ResourceVersion == "" {
			responder.Error(apierrors.NewBadRequest("uid and resourceVersion are required"))
			return
		}
		obj, err := a.manager.builds.Get(ctx, name, &metav1.GetOptions{})
		if err != nil {
			responder.Error(err)
			return
		}
		b, ok := obj.(*ebsv1.Build)
		if !ok || b == nil || b.Name != name {
			responder.Error(apierrors.NewInternalError(fmt.Errorf("unexpected Build response for %s", name)))
			return
		}
		if b.UID != *pre.UID || b.ResourceVersion != *pre.ResourceVersion || b.DeletionTimestamp == nil || !b.Status.Phase.IsTerminal() {
			responder.Error(apierrors.NewConflict(ebsv1.Resource("builds"), name, fmt.Errorf("deleting Build identity or version changed")))
			return
		}
		if err := a.manager.releaseDeletionAdmission(ctx, b); err != nil {
			responder.Error(err)
			return
		}
		responder.Object(http.StatusOK, b)
	}), nil
}

func (m *ClaimManager) releaseDeletionAdmission(ctx context.Context, b *ebsv1.Build) error {
	gate, err := m.get(ctx, coordinationID(admissionGate, b.Namespace, b.Spec.Arch))
	if es.IsStatus(err, http.StatusNotFound) {
		return nil
	}
	if err != nil {
		return coordinationError(err)
	}
	// A delayed response/retry must never release another creation or deletion's gate.
	if gate.BuildName != b.Name || gate.Project != b.Namespace {
		return nil
	}
	if gate.State != deletingGate && !(gate.State == releasing && gate.ReleaseReason == "PublicationDetached") {
		return claimConflict(gate.claim)
	}
	// Realtime GET sees deletion before ES search refresh. Baseline readers must
	// stop seeing this Build as live before any new Build is admitted.
	visible, err := m.list.Exists(ctx, &internalversion.ListOptions{
		LabelSelector: labels.Everything(),
		FieldSelector: fields.SelectorFromSet(fields.Set{"metadata.name": b.Name, "metadata.deletionTimestamp": "null"}),
	})
	if err != nil {
		return err
	}
	if visible {
		return apierrors.NewConflict(ebsv1.Resource("builds"), b.Name, fmt.Errorf("Build deletion is not yet visible to baseline queries"))
	}
	if err := m.release(ctx, gate, "PublicationDetached"); err != nil {
		return coordinationError(err)
	}
	return nil
}
