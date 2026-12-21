package validation

import (
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"

	ebsv1 "ebs-api/ebs/v1"
)

func ValidateBuildResult(obj *ebsv1.BuildResult) field.ErrorList {
	var errs field.ErrorList
	metadata := field.NewPath("metadata")
	if !uuidPattern.MatchString(obj.Name) {
		errs = append(errs, field.Invalid(metadata.Child("name"), obj.Name, "must be a canonical lowercase Build UUID"))
	}
	owner := metav1.GetControllerOf(obj)
	if len(obj.OwnerReferences) != 1 || owner == nil || owner.APIVersion != ebsv1.SchemeGroupVersion.String() ||
		owner.Kind != "Build" || owner.Name != obj.Name || owner.UID == "" {
		errs = append(errs, field.Invalid(metadata.Child("ownerReferences"), obj.OwnerReferences, "requires the same-name Build controller owner with UID"))
	}
	if len(obj.Finalizers) != 0 {
		errs = append(errs, field.Forbidden(metadata.Child("finalizers"), "immutable results cannot have finalizers"))
	}
	path := field.NewPath("status", "specResults")
	if obj.Status.SpecResults == nil {
		return append(errs, field.Required(path, "must be an object; an empty result is allowed"))
	}
	for key, phase := range obj.Status.SpecResults {
		p := path.Key(key)
		file, valid := specResultFile(key)
		switch {
		case !valid || strings.ContainsAny(key, "\x00\r\n"):
			errs = append(errs, field.Invalid(p, key, "expected repository/root-spec-filename"))
		case !phase.IsTerminal() || phase == ebsv1.SpecSkipped:
			errs = append(errs, field.Invalid(p, phase, "expected a terminal verdict other than Skipped"))
		case file == "" && phase != ebsv1.SpecPrepareFailed && phase != ebsv1.SpecBuildFailed:
			errs = append(errs, field.Invalid(p, phase, "repository-only entries must be PrepareFailed or BuildFailed"))
		}
	}
	return errs
}
