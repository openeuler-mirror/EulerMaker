package build

import (
	"context"
	"fmt"
	"net/http"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/internalversion"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/selection"
	request "k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/apiserver/pkg/registry/rest"
	"sigs.k8s.io/yaml"

	ebsv1 "ebs-api/ebs/v1"
	"ebs-apiserver/pkg/apis/ebs/validation"
	"ebs-apiserver/pkg/storage/es"
	"ebs-apiserver/pkg/storage/esstore"
)

func limitedBuild(build *ebsv1.Build) bool {
	switch build.Spec.BuildType {
	case "", ebsv1.BuildTypeFull, ebsv1.BuildTypeIncremental, ebsv1.BuildTypeSpecified:
		return true
	default:
		return false
	}
}

var _ coordinationBackend = (*es.Client)(nil)

func validateLatestBuild(ctx context.Context, builds rest.Lister, build *ebsv1.Build) error {
	selector := labels.SelectorFromSet(labels.Set{
		ebsv1.BuildTargetArchLabel: build.Spec.Arch,
	})
	nonSingle, err := labels.NewRequirement(ebsv1.BuildTypeLabel, selection.NotEquals, []string{string(ebsv1.BuildTypeSingle)})
	if err != nil {
		return err
	}
	// ES lists newest creationTimestamp first. Do not filter phase: only the
	// latest non-single Build is the gate, not all historical active Builds.
	ctx = esstore.WithSourceFilter(ctx, es.SourceFilter{Includes: []string{"data.metadata.name", "data.status.phase"}})
	obj, err := builds.List(ctx, &internalversion.ListOptions{LabelSelector: selector.Add(*nonSingle), FieldSelector: fields.OneTermEqualSelector("metadata.deletionTimestamp", "null"), Limit: 1})
	if err != nil {
		return err
	}
	list, ok := obj.(*ebsv1.BuildList)
	if !ok {
		return apierrors.NewInternalError(fmt.Errorf("expected BuildList, got %T", obj))
	}
	if len(list.Items) == 0 || list.Items[0].Status.Phase.IsTerminal() {
		return nil
	}
	previous := &list.Items[0]
	return apierrors.NewConflict(ebsv1.Resource("builds"), build.Name,
		fmt.Errorf("latest non-single build %q for target %s is not terminal (phase %q)", previous.Name, build.Spec.Arch, previous.Status.Phase))
}

func validateFullBuildBaseline(ctx context.Context, builds buildQueries, build *ebsv1.Build) error {
	if build.Spec.BuildType != ebsv1.BuildTypeIncremental && build.Spec.BuildType != ebsv1.BuildTypeSpecified {
		return nil
	}
	exists, err := builds.Exists(ctx, &internalversion.ListOptions{
		LabelSelector: labels.SelectorFromSet(labels.Set{
			ebsv1.BuildTargetArchLabel: build.Spec.Arch,
			ebsv1.BuildTypeLabel:       string(ebsv1.BuildTypeFull),
		}),
		FieldSelector: fields.SelectorFromSet(fields.Set{
			"status.phase":               string(ebsv1.BuildSuccess),
			"status.stage":               string(ebsv1.BuildStagePublish),
			"metadata.deletionTimestamp": "null",
		}),
	})
	if err != nil {
		return err
	}
	if exists {
		return nil
	}
	return &apierrors.StatusError{ErrStatus: metav1.Status{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"},
		Status:   metav1.StatusFailure,
		Reason:   metav1.StatusReason("FullBuildRequired"),
		Message:  "No complete full build exists yet for this project and target",
		Code:     http.StatusPreconditionFailed,
	}}
}

// PrepareBuildInputs checks inputs and resolves priority and purpose using one Project read.
func PrepareBuildInputs(configs, projects rest.Getter) func(context.Context, runtime.Object) error {
	return func(ctx context.Context, obj runtime.Object) error {
		build, ok := obj.(*ebsv1.Build)
		if !ok || build == nil {
			return apierrors.NewInternalError(fmt.Errorf("expected Build, got %T", obj))
		}
		name, ok := request.NamespaceFrom(ctx)
		if !ok || name == "" {
			return apierrors.NewBadRequest("project namespace is required")
		}
		checkPackages := build.Spec.BuildType == ebsv1.BuildTypeSingle || build.Spec.BuildType == ebsv1.BuildTypeSpecified
		includes := []string{"data.metadata.labels", "data.spec.distro", "data.spec.buildArches"}
		if checkPackages {
			// Membership checks need only the name set, not array positions.
			includes = append(includes, "data.spec.packageRepos.name")
		}
		projectCtx := esstore.WithSourceFilter(request.WithNamespace(ctx, ""), es.SourceFilter{Includes: includes})
		parent, err := projects.Get(projectCtx, name, &metav1.GetOptions{})
		if err != nil {
			return err
		}
		project, ok := parent.(*ebsv1.Project)
		if !ok || project == nil {
			return apierrors.NewInternalError(fmt.Errorf("expected Project, got %T", parent))
		}
		configuration, err := configs.Get(request.WithNamespace(ctx, ""), ebsv1.BuildTargetConfigName, &metav1.GetOptions{})
		if err != nil {
			return apierrors.NewServiceUnavailable("build-target Config is unavailable")
		}
		conf, ok := configuration.(*ebsv1.Config)
		if !ok || conf == nil {
			return apierrors.NewServiceUnavailable("invalid build-target Config response")
		}
		var content ebsv1.BuildTargetContent
		if err := yaml.UnmarshalStrict([]byte(conf.Spec.Content), &content); err != nil {
			return apierrors.NewServiceUnavailable("invalid build-target Config content")
		}
		errs := validation.ValidateBuildTarget(build, project, &content)
		if checkPackages {
			errs = append(errs, validation.ValidateBuildPackages(build, project)...)
		}
		if len(errs) > 0 {
			return apierrors.NewInvalid(ebsv1.Kind("Build"), build.Name, errs)
		}
		// The Project is authoritative; callers cannot opt into or out of the gating pool.
		if project.Labels[ebsv1.BuildPurposeLabel] == ebsv1.BuildPurposeGating {
			if build.Labels == nil {
				build.Labels = make(map[string]string)
			}
			build.Labels[ebsv1.BuildPurposeLabel] = ebsv1.BuildPurposeGating
		} else {
			delete(build.Labels, ebsv1.BuildPurposeLabel)
		}
		if build.Spec.Priority == nil {
			priority := int64(0)
			if project.Labels[ebsv1.ProjectTypeLabel] == ebsv1.ProjectTypeCommunity {
				priority = 5
			}
			build.Spec.Priority = &priority
		}
		return nil
	}
}
