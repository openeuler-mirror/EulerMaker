package v1

const DefaultJobTimeoutSeconds = 7200

func SetDefaults_Project(obj *Project) {
	if obj.Labels == nil {
		obj.Labels = map[string]string{}
	}
	if _, exists := obj.Labels[ProjectTypeLabel]; !exists {
		obj.Labels[ProjectTypeLabel] = ProjectTypePersonal
	}
	if len(obj.Spec.DisplayName) == 0 {
		obj.Spec.DisplayName = obj.Name
	}
	if obj.Spec.DefaultRef == "" {
		obj.Spec.DefaultRef = "refs/heads/master"
	}
}

func SetDefaults_Build(obj *Build) {
	if obj.Spec.BuildType.IsValid() && obj.Spec.BuildType != BuildTypeSingle && obj.Spec.Publish == nil {
		publish := true
		obj.Spec.Publish = &publish
	}
}

// DefaultRequests fills missing requests only after all resource overrides have been applied.
func (r *ResourceRequirements) DefaultRequests() {
	for key, limit := range r.Limits {
		if _, ok := r.Requests[key]; ok {
			continue
		}
		if r.Requests == nil {
			r.Requests = make(map[string]string)
		}
		r.Requests[key] = limit
	}
}

func SetDefaults_Job(obj *Job) {
	obj.Spec.Resources.DefaultRequests()
	if len(obj.Spec.Runtime) == 0 {
		obj.Spec.Runtime = "ct"
	}
	if obj.Spec.TimeoutSeconds == 0 {
		obj.Spec.TimeoutSeconds = DefaultJobTimeoutSeconds
	}
}

func SetDefaults_Runner(obj *Runner) {
	if len(obj.Spec.Type) == 0 {
		obj.Spec.Type = "ct"
	}
}
