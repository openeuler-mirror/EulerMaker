package validation

import (
	"testing"

	"k8s.io/apimachinery/pkg/util/validation/field"

	ebsv1 "ebs-api/ebs/v1"
)

func TestBuildPayloadValidation(t *testing.T) {
	for _, tc := range []struct {
		payload      string
		invalidField string
	}{
		{"", ""},
		{"macros: ['%debug_package %{nil}']", ""},
		{"custom: {source_plan: value, timeout_seconds: 0}", ""},
		{"not: [valid", ""},
		{"source_plan: {}", "source_plan"},
		{"source_plan: null", "source_plan"},
		{`{"source_plan": {"version": 1}}`, "source_plan"},
		{"Source_Plan: {}", "source_plan"},
		{"defaults: &defaults {source_plan: {}}\n<<: *defaults", "source_plan"},
		{"timeout_seconds: 1", ""},
		{"timeout_seconds: 172800", ""},
		{"timeout_seconds: 0", "timeout_seconds"},
		{"timeout_seconds: -1", "timeout_seconds"},
		{"timeout_seconds: 1.5", "timeout_seconds"},
		{"timeout_seconds: 30.0", "timeout_seconds"},
		{"timeout_seconds: '120'", "timeout_seconds"},
		{"timeout_seconds: null", "timeout_seconds"},
		{"timeout_seconds: true", "timeout_seconds"},
		{"timeout_seconds: {kernel: 600}", "timeout_seconds"},
		{"skip_check: []", ""},
		{"skip_check: ['*']", ""},
		{"skip_check: [kernel, haoc-kernel]", ""},
		{"skip_check:\n  - python-requests\n  - gcc-c++", ""},
		{"skip_check: true", "skip_check"},
		{"skip_check: false", "skip_check"},
		{"skip_check: 'true'", "skip_check"},
		{"skip_check: '*'", "skip_check"},
		{"skip_check: null", "skip_check"},
		{"skip_check: 1", "skip_check"},
		{"skip_check: [kernel, '*']", "skip_check"},
		{"skip_check: ['*', '*']", "skip_check"},
		{"skip_check: [kernel, true]", "skip_check[1]"},
		{"skip_check: [null]", "skip_check[0]"},
		{"skip_check: ['']", "skip_check[0]"},
		{"skip_check: [' kernel']", "skip_check[0]"},
		{"skip_check: ['kernel*']", "skip_check[0]"},
		{"skip_check: [kernel/haoc-kernel.spec]", "skip_check[0]"},
	} {
		t.Run(tc.payload, func(t *testing.T) {
			project := validProject()
			project.Spec.BuildPayload = tc.payload
			info := &ebsv1.BuildInfo{Spec: ebsv1.BuildInfoSpec{Image: "registry.example/build:v1", BuildPayload: tc.payload}}
			for _, errs := range []field.ErrorList{
				ValidateProject(project), ValidateProjectUpdate(project, validProject()),
				ValidateBuildInfo(info), ValidateBuildInfoUpdate(info, info.DeepCopy()),
			} {
				if tc.invalidField == "" {
					assertErrorList(t, errs, 0, nil)
					continue
				}
				want := field.ErrorTypeInvalid
				if tc.invalidField == "source_plan" {
					want = field.ErrorTypeForbidden
				}
				assertErrorList(t, errs, 1, map[string]field.ErrorType{"spec.buildPayload." + tc.invalidField: want})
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
