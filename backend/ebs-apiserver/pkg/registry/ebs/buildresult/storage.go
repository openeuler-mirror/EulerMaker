package buildresult

import (
	"context"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/apiserver/pkg/registry/rest"

	ebsv1 "ebs-api/ebs/v1"
	"ebs-apiserver/pkg/apis/ebs/validation"
	"ebs-apiserver/pkg/registry/ebs/scopedresource"
	"ebs-apiserver/pkg/storage/es"
	"ebs-apiserver/pkg/storage/esstore"
)

func NewStorage() *scopedresource.Storage {
	return scopedresource.NewStorage(scopedresource.Config{
		Resource: "buildresults", Singular: "buildresult", Kind: "BuildResult",
		New:     func() runtime.Object { return &ebsv1.BuildResult{} },
		NewList: func() runtime.Object { return &ebsv1.BuildResultList{} },
		Validate: func(obj runtime.Object) field.ErrorList {
			return validation.ValidateBuildResult(obj.(*ebsv1.BuildResult))
		},
	})
}

// The API installer derives verbs from the exposed interfaces. Do not expose
// the backing store's List, Update, Patch or DeleteCollection methods.
type resultStore interface {
	rest.Storage
	rest.Scoper
	rest.SingularNameProvider
	rest.TableConvertor
	rest.Getter
	rest.Creater
	rest.GracefulDeleter
}

type Storage struct{ resultStore }

func NewREST(store *esstore.Store, builds, repos rest.Getter) *Storage {
	store.SetCreateHook(func(ctx context.Context, obj runtime.Object) error {
		result := obj.(*ebsv1.BuildResult)
		buildCtx := esstore.WithSourceFilter(ctx, es.SourceFilter{Includes: []string{
			"data.metadata", "data.spec.buildType", "data.spec.publish", "data.status.phase", "data.status.stage",
		}})
		parent, err := builds.Get(buildCtx, result.Name, &metav1.GetOptions{})
		if err != nil {
			return err
		}
		build, ok := parent.(*ebsv1.Build)
		owner := metav1.GetControllerOf(result)
		if !ok || build == nil || build.Name != result.Name || build.Namespace != result.Namespace ||
			owner == nil || owner.UID != build.UID || build.DeletionTimestamp != nil {
			return apierrors.NewInvalid(ebsv1.Kind("BuildResult"), result.Name, field.ErrorList{
				field.Forbidden(field.NewPath("metadata", "ownerReferences"), "Build owner is deleting or has changed"),
			})
		}
		if !build.Spec.BuildType.IsValid() || build.Spec.BuildType == ebsv1.BuildTypeSingle ||
			build.Spec.Publish != nil && !*build.Spec.Publish ||
			build.Status.Phase != ebsv1.BuildProcessing || build.Status.Stage != ebsv1.BuildStagePublish {
			return apierrors.NewInvalid(ebsv1.Kind("BuildResult"), result.Name, field.ErrorList{
				field.Forbidden(field.NewPath("metadata", "ownerReferences"), "requires a non-single Build with publishing enabled in Processing/publish"),
			})
		}
		repoCtx := esstore.WithSourceFilter(ctx, es.SourceFilter{Includes: []string{"data.metadata", "data.status.release.phase"}})
		value, err := repos.Get(repoCtx, result.Name, &metav1.GetOptions{})
		if err != nil {
			return err
		}
		repo, ok := value.(*ebsv1.RpmRepo)
		if !ok || repo == nil || repo.Name != result.Name || repo.Namespace != result.Namespace ||
			repo.DeletionTimestamp != nil || repo.Status.Release == nil || repo.Status.Release.Phase != ebsv1.RpmRepoReleaseReady {
			return apierrors.NewInvalid(ebsv1.Kind("BuildResult"), result.Name, field.ErrorList{
				field.Forbidden(field.NewPath("status"), "the same-name RpmRepo release must be Ready"),
			})
		}
		return nil
	})
	return &Storage{resultStore: store}
}

func (s *Storage) Delete(ctx context.Context, name string, admission rest.ValidateObjectFunc, opts *metav1.DeleteOptions) (runtime.Object, bool, error) {
	if opts == nil || opts.Preconditions == nil || opts.Preconditions.UID == nil || *opts.Preconditions.UID == "" ||
		opts.Preconditions.ResourceVersion == nil || *opts.Preconditions.ResourceVersion == "" {
		return nil, false, apierrors.NewBadRequest("BuildResult deletion requires UID and resourceVersion preconditions")
	}
	return s.resultStore.Delete(ctx, name, admission, opts)
}
