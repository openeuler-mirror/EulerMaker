package auth

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"artifact-manager/pkg/diagnostics"
	ebsv1 "ebs-api/ebs/v1"
)

// SigningAuthorizer checks live ownership; token caching must not cache Job or Project state.
type SigningAuthorizer interface {
	Authorizer
	CheckSigningJob(context.Context, string, Identity, string, string, string) (string, error)
}

type SigningAccessError struct {
	Status int
	Code   string
}

func (e *SigningAccessError) Error() string { return e.Code }

func signingDenied(reason string) error {
	return diagnostics.Wrap(reason, &SigningAccessError{http.StatusForbidden, "SigningDenied"})
}

func (a *GatewayAuthorizer) CheckSigningJob(ctx context.Context, token string, identity Identity, project, job, uid string) (string, error) {
	if identity.Name == "" || !time.Now().Before(identity.ExpiresAt) {
		return "", &SigningAccessError{http.StatusUnauthorized, "Unauthorized"}
	}
	var obj ebsv1.Job
	err := a.readSigningResource(ctx, "/projects/"+url.PathEscape(project)+"/jobs/"+url.PathEscape(job), token,
		"metadata.name,metadata.namespace,metadata.uid,metadata.deletionTimestamp,status.runner,status.phase,status.stage", "Job", &obj)
	if err != nil {
		return "", err
	}
	if obj.Kind != "Job" || obj.APIVersion != ebsv1.SchemeGroupVersion.String() || obj.Name != job || obj.Namespace != project || obj.UID == "" {
		return "", &SigningAccessError{http.StatusServiceUnavailable, "SigningDependencyUnavailable"}
	}
	if obj.Status.Runner != identity.Name {
		return "", signingDenied("job runner does not match authenticated runner")
	}
	if obj.DeletionTimestamp != nil || obj.Status.Phase != ebsv1.JobRunning || obj.Status.Stage != ebsv1.JobStageRunning || (uid != "" && string(obj.UID) != uid) {
		return "", &SigningAccessError{http.StatusConflict, "JobNotSignable"}
	}
	var owner ebsv1.Project
	// Project reads are public; the Gateway deliberately does not admit Runner tokens on this route.
	err = a.readSigningResource(ctx, "/projects/"+url.PathEscape(project), "",
		"metadata.name,metadata.deletionTimestamp,metadata.labels", "Project", &owner)
	if err != nil {
		return "", err
	}
	if owner.Kind != "Project" || owner.APIVersion != ebsv1.SchemeGroupVersion.String() || owner.Name != project {
		return "", &SigningAccessError{http.StatusServiceUnavailable, "SigningDependencyUnavailable"}
	}
	if owner.DeletionTimestamp != nil {
		return "", signingDenied("project is being deleted")
	}
	projectType := owner.Labels[ebsv1.ProjectTypeLabel]
	if projectType == "" {
		return "", signingDenied("project type label is missing")
	}
	if projectType != ebsv1.ProjectTypeCommunity {
		return "", signingDenied("file signing requires a community project")
	}
	if !time.Now().Before(identity.ExpiresAt) {
		return "", &SigningAccessError{http.StatusUnauthorized, "Unauthorized"}
	}
	return string(obj.UID), nil
}

func (a *GatewayAuthorizer) readSigningResource(ctx context.Context, path, token, fields, kind string, out any) error {
	endpoint := strings.TrimSuffix(a.url, "/auth/check") + "/apis/ebs/v1" + path
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"?"+url.Values{"includeFields": {fields}}.Encode(), nil)
	if err != nil {
		return &SigningAccessError{http.StatusServiceUnavailable, "SigningDependencyUnavailable"}
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := a.client.Do(req)
	if err != nil {
		return &SigningAccessError{http.StatusServiceUnavailable, "SigningDependencyUnavailable"}
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusOK:
		data, err := io.ReadAll(io.LimitReader(res.Body, (1<<20)+1))
		if err == nil && len(data) <= 1<<20 && json.Unmarshal(data, out) == nil {
			return nil
		}
	case http.StatusNotFound:
		return &SigningAccessError{http.StatusNotFound, kind + "NotFound"}
	case http.StatusUnauthorized:
		return &SigningAccessError{http.StatusUnauthorized, "Unauthorized"}
	case http.StatusForbidden:
		return signingDenied("gateway denied access to " + strings.ToLower(kind))
	}
	return &SigningAccessError{http.StatusServiceUnavailable, "SigningDependencyUnavailable"}
}
