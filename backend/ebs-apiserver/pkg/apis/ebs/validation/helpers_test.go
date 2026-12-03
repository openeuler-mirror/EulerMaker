package validation

import (
	"testing"

	"k8s.io/apimachinery/pkg/util/validation/field"

	ebsv1 "ebs-api/ebs/v1"
)

func TestBuildPayloadReservesSourcePlan(t *testing.T) {
	for _, tc := range []struct {
		payload   string
		forbidden bool
	}{
		{"", false},
		{"macros: ['%debug_package %{nil}']", false},
		{"custom: {source_plan: value}", false},
		{"not: [valid", false},
		{"source_plan: {}", true},
		{"source_plan: null", true},
		{`{"source_plan": {"version": 1}}`, true},
		{"Source_Plan: {}", true},
		{"defaults: &defaults {source_plan: {}}\n<<: *defaults", true},
	} {
		t.Run(tc.payload, func(t *testing.T) {
			project := validProject()
			project.Spec.BuildPayload = tc.payload
			info := &ebsv1.BuildInfo{Spec: ebsv1.BuildInfoSpec{Image: "registry.example/build:v1", BuildPayload: tc.payload}}
			for _, errs := range []field.ErrorList{
				ValidateProject(project), ValidateProjectUpdate(project, validProject()),
				ValidateBuildInfo(info), ValidateBuildInfoUpdate(info, info.DeepCopy()),
			} {
				if (len(errs) != 0) != tc.forbidden || len(errs) > 0 && errs[0].Field != "spec.buildPayload.source_plan" {
					t.Fatalf("errors = %v, want forbidden=%t", errs, tc.forbidden)
				}
			}
		})
	}
}

func assertErrorList(t *testing.T, errs field.ErrorList, wantErrs int, wantFields map[string]field.ErrorType) {
	t.Helper()

	if len(errs) != wantErrs {
		t.Fatalf("expected %d errors, got %d: %v", wantErrs, len(errs), errs)
	}

	for wantField, wantType := range wantFields {
		if !hasFieldError(errs, wantField, wantType) {
			t.Fatalf("expected %s error for field %q, got: %v", wantType, wantField, errs)
		}
	}
}

func hasFieldError(errs field.ErrorList, wantField string, wantType field.ErrorType) bool {
	for _, err := range errs {
		if err.Field == wantField && err.Type == wantType {
			return true
		}
	}
	return false
}
