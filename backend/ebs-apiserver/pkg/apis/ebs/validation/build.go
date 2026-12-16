package validation

import (
	"fmt"
	"slices"
	"strings"

	apiequality "k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"

	ebsv1 "ebs-api/ebs/v1"
)

func ValidateBuild(obj *ebsv1.Build) field.ErrorList {
	allErrs := validateBuildGitRef(obj)
	if obj.Spec.BuildType == ebsv1.BuildTypeSingle && obj.Spec.Publish != nil {
		allErrs = append(allErrs, field.Forbidden(field.NewPath("spec", "publish"), "must be omitted for single builds"))
	}
	namePath := field.NewPath("metadata", "name")
	if obj.Name == "" {
		allErrs = append(allErrs, field.Required(namePath, "Build name is required"))
	} else if !uuidPattern.MatchString(obj.Name) {
		allErrs = append(allErrs, field.Invalid(namePath, obj.Name, "must be a canonical lowercase UUID"))
	}
	if len(obj.Spec.BuildType) == 0 {
		allErrs = append(allErrs, field.Required(field.NewPath("spec", "buildType"), "buildType is required"))
	} else if !obj.Spec.BuildType.IsValid() {
		allErrs = append(allErrs, field.NotSupported(field.NewPath("spec", "buildType"), obj.Spec.BuildType, ebsv1.BuildTypeValues()))
	}
	if len(obj.Spec.Packages) == 0 && obj.Spec.BuildType != ebsv1.BuildTypeFull && obj.Spec.BuildType != ebsv1.BuildTypeIncremental {
		allErrs = append(allErrs, field.Required(field.NewPath("spec", "packages"), "at least one package is required"))
	}
	if obj.Spec.BuildType != ebsv1.BuildTypeFull {
		for i, seed := range obj.Spec.Packages {
			repo, file, scoped := strings.Cut(seed, "/")
			if repo == "" || repo == "." || repo == ".." || strings.ContainsAny(seed, "\\\x00\r\n") ||
				scoped && (strings.Contains(file, "/") || !strings.HasSuffix(file, ".spec")) {
				allErrs = append(allErrs, field.Invalid(field.NewPath("spec", "packages").Index(i), seed,
					"expected repository or repository/root-filename.spec"))
			}
		}
	}

	if len(obj.Spec.Arch) == 0 {
		allErrs = append(allErrs, field.Required(field.NewPath("spec", "arch"), "arch is required"))
	}
	for _, message := range validation.IsValidLabelValue(obj.Spec.Arch) {
		allErrs = append(allErrs, field.Invalid(field.NewPath("spec", "arch"), obj.Spec.Arch, message))
	}
	labelsPath := field.NewPath("metadata", "labels")
	if value, ok := obj.Labels[ebsv1.BuildTargetArchLabel]; !ok || len(value) == 0 {
		allErrs = append(allErrs, field.Required(labelsPath.Key(ebsv1.BuildTargetArchLabel), "target architecture label is required"))
	} else if value != obj.Spec.Arch {
		allErrs = append(allErrs, field.Invalid(labelsPath.Key(ebsv1.BuildTargetArchLabel), value, "must match spec.arch"))
	}
	if value, ok := obj.Labels[ebsv1.BuildTypeLabel]; !ok || len(value) == 0 {
		allErrs = append(allErrs, field.Required(labelsPath.Key(ebsv1.BuildTypeLabel), "build type label is required"))
	} else if value != string(obj.Spec.BuildType) {
		allErrs = append(allErrs, field.Invalid(labelsPath.Key(ebsv1.BuildTypeLabel), value, "must match spec.buildType"))
	}
	return allErrs
}

func validateBuildGitRef(build *ebsv1.Build) field.ErrorList {
	ref, exists := build.Annotations[ebsv1.BuildGitRefAnnotation]
	if !exists {
		return nil
	}
	path := field.NewPath("metadata", "annotations").Key(ebsv1.BuildGitRefAnnotation)
	var errs field.ErrorList
	if build.Spec.BuildType != ebsv1.BuildTypeSingle || len(build.Spec.Packages) != 1 {
		errs = append(errs, field.Invalid(path, ref, "requires buildType single and exactly one packages entry"))
	}
	if ref == "" {
		errs = append(errs, field.Required(path, "a full Git ref is required"))
	} else if !validFullGitRef(ref) {
		errs = append(errs, field.Invalid(path, ref, "must be a valid full Git ref starting with refs/"))
	}
	return errs
}

func ValidateBuildTarget(build *ebsv1.Build, project *ebsv1.Project, content *ebsv1.BuildTargetContent) field.ErrorList {
	path := field.NewPath("spec", "arch")
	if !slices.Contains(project.Spec.BuildArches, build.Spec.Arch) {
		return field.ErrorList{field.Invalid(path, build.Spec.Arch, "architecture is not configured in Project.spec.buildArches")}
	}
	if _, exists := content.Targets[project.Spec.Distro].Arches[build.Spec.Arch]; !exists {
		return field.ErrorList{field.Invalid(path, build.Spec.Arch,
			fmt.Sprintf("distro %q and arch %q are not configured in build-target Config", project.Spec.Distro, build.Spec.Arch))}
	}
	return nil
}

func ValidateBuildPackages(build *ebsv1.Build, project *ebsv1.Project) field.ErrorList {
	names := make(map[string]struct{}, len(project.Spec.PackageRepos))
	for _, repo := range project.Spec.PackageRepos {
		names[repo.Name] = struct{}{}
	}
	var errs field.ErrorList
	for i, seed := range build.Spec.Packages {
		if _, exists := names[ebsv1.SpecResultRepo(seed)]; !exists {
			errs = append(errs, field.Invalid(field.NewPath("spec", "packages").Index(i), seed,
				"package does not exist in Project.spec.packageRepos"))
		}
	}
	return errs
}

func ValidateBuildDelete(obj *ebsv1.Build) field.ErrorList {
	if !obj.Status.Phase.IsTerminal() {
		return field.ErrorList{field.Forbidden(field.NewPath("status", "phase"), "only terminal builds can be deleted; abort the build first")}
	}

	return nil
}

func ValidateBuildUpdate(newObj, oldObj *ebsv1.Build) field.ErrorList {
	allErrs := ValidateBuild(newObj)
	newPurpose, newSet := newObj.Labels[ebsv1.BuildPurposeLabel]
	oldPurpose, oldSet := oldObj.Labels[ebsv1.BuildPurposeLabel]
	if newSet != oldSet || newPurpose != oldPurpose {
		allErrs = append(allErrs, field.Invalid(field.NewPath("metadata", "labels").Key(ebsv1.BuildPurposeLabel), newPurpose, "field is immutable"))
	}
	newRef, newExists := newObj.Annotations[ebsv1.BuildGitRefAnnotation]
	oldRef, oldExists := oldObj.Annotations[ebsv1.BuildGitRefAnnotation]
	if newExists != oldExists || newRef != oldRef {
		path := field.NewPath("metadata", "annotations").Key(ebsv1.BuildGitRefAnnotation)
		allErrs = append(allErrs, field.Invalid(path, newRef, "field is immutable"))
	}
	if !apiequality.Semantic.DeepEqual(newObj.Spec, oldObj.Spec) {
		previous, next := oldObj.Spec, newObj.Spec
		previous.Packages, next.Packages = nil, nil
		if oldObj.DeletionTimestamp != nil || oldObj.Spec.BuildType != ebsv1.BuildTypeIncremental || oldObj.Status.Phase != ebsv1.BuildPending || !apiequality.Semantic.DeepEqual(previous, next) {
			allErrs = append(allErrs, field.Invalid(field.NewPath("spec"), newObj.Spec, "field is immutable except incremental packages while Pending"))
		}
	}
	return allErrs
}

func ValidateBuildStatusUpdate(newObj, oldObj *ebsv1.Build) field.ErrorList {
	var allErrs field.ErrorList
	if stage := newObj.Status.Stage; stage != "" && !stage.IsValid() {
		allErrs = append(allErrs, field.NotSupported(field.NewPath("status", "stage"), stage, ebsv1.BuildStageValues()))
	}
	if oldObj.Status.Phase.IsTerminal() && newObj.Status.Phase != oldObj.Status.Phase {
		allErrs = append(allErrs, field.Forbidden(field.NewPath("status", "phase"), "terminal Build phase is immutable"))
	}
	if oldObj.Status.Phase.IsTerminal() && (newObj.Status.Stage != oldObj.Status.Stage ||
		!apiequality.Semantic.DeepEqual(newObj.Status.BaseBuildRef, oldObj.Status.BaseBuildRef)) {
		allErrs = append(allErrs, field.Forbidden(field.NewPath("status"), "terminal Build stage and baseline are immutable"))
	}
	if !newObj.Status.Phase.IsValid() {
		allErrs = append(allErrs, field.NotSupported(field.NewPath("status", "phase"), newObj.Status.Phase, ebsv1.BuildPhaseValues()))
	}
	return allErrs
}
