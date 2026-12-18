package policy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strings"

	ebsv1 "ebs-api/ebs/v1"
	"ebs-gateway/internal/iamclient"
	"ebs-gateway/internal/identity"
	"ebs-gateway/internal/mutation"
)

func (a *Authorizer) AuthorizeProjectOwner(ctx context.Context, who identity.Principal, project string) error {
	if !who.IsUser() || who.Subject == "" || project == "" {
		return deny("only the Project owner can perform this operation")
	}
	role, _, err := a.projectAccess(ctx, project, who.Subject, false)
	if err != nil {
		return err
	}
	if role != ebsv1.ProjectMemberOwner {
		return deny("only the Project owner can perform this operation")
	}
	return nil
}

// AuthorizeProjectMember requires a user to be the Project owner or a member, including privileged users.
func (a *Authorizer) AuthorizeProjectMember(ctx context.Context, who identity.Principal, project string) error {
	if who.Type == identity.RunnerType {
		return deny("Runner project access denied")
	}
	if !who.IsUser() || who.Subject == "" {
		return deny("project access denied")
	}
	if project == "" {
		return deny("project name required")
	}
	role, _, err := a.projectAccess(ctx, project, who.Subject, false)
	if err != nil {
		return err
	}
	if !ebsv1.IsProjectMemberRole(role) {
		return deny("project access denied")
	}
	return nil
}

func (a *Authorizer) authorizeProjectUpdate(ctx context.Context, who identity.Principal, project string) ([]byte, error) {
	if !who.IsUser() || who.Subject == "" || project == "" {
		return nil, deny("Project update denied")
	}
	role, raw, err := a.projectAccess(ctx, project, who.Subject, true)
	if err != nil {
		return nil, err
	}
	if role != ebsv1.ProjectMemberOwner {
		return nil, deny("only a Project owner can update the Project")
	}
	return raw, nil
}

func (a *Authorizer) projectAccess(ctx context.Context, project, subject string, forUpdate bool) (string, []byte, error) {
	path := "/apis/ebs/v1/projects/" + url.PathEscape(project)
	limit := int64(1 << 20)
	if forUpdate {
		limit = a.bodyLimit
	} else {
		path += "?includeFields=metadata.name,metadata.labels"
	}
	response, err := a.upstream.Do(ctx, http.MethodGet, path, nil, nil)
	if err != nil {
		return "", nil, &Error{Status: http.StatusServiceUnavailable, Message: "Project lookup unavailable"}
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		if response.StatusCode == http.StatusNotFound {
			return "", nil, &Error{Status: http.StatusNotFound, Message: "Project not found"}
		}
		return "", nil, &Error{Status: http.StatusServiceUnavailable, Message: "Project lookup unavailable"}
	}
	var object struct {
		Metadata struct {
			Name   string            `json:"name"`
			Labels map[string]string `json:"labels"`
		} `json:"metadata"`
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil || int64(len(raw)) > limit || json.Unmarshal(raw, &object) != nil {
		return "", nil, &Error{Status: http.StatusBadGateway, Message: "invalid Project response"}
	}
	if object.Metadata.Name != project {
		return "", nil, &Error{Status: http.StatusBadGateway, Message: "Project identity mismatch"}
	}
	return object.Metadata.Labels[ebsv1.ProjectMemberUserLabelPrefix+subject], raw, nil
}

func (a *Authorizer) prepareProjectCreate(ctx context.Context, who identity.Principal, object mutation.Object) error {
	if who.Type == identity.RunnerType {
		return deny("Runner cannot create Project")
	}
	meta := objectMap(object["metadata"])
	if meta == nil {
		return &Error{Status: http.StatusBadRequest, Message: "Project metadata is required"}
	}
	if _, exists := objectMap(meta["annotations"])[ebsv1.ProjectArtifactsAnnotation]; exists && !who.IsPrivileged() {
		return deny("Project artifact instance requires Ops or Admin")
	}
	labels := objectMap(meta["labels"])
	if labels == nil {
		labels = make(map[string]any)
	}
	if _, exists := labels[ebsv1.BuildPurposeLabel]; exists && !who.IsPrivileged() {
		return deny("Project build purpose requires Ops or Admin")
	}
	creator := ebsv1.ProjectMemberUserLabelPrefix + who.Subject
	labels[creator] = ebsv1.ProjectMemberOwner
	if who.Scope == identity.UserScope {
		if value, exists := labels[ebsv1.ProjectTypeLabel]; exists && value != "personal" {
			return deny("ordinary users can only create personal Projects")
		}
	}
	for key, value := range labels {
		if key == creator || !strings.HasPrefix(key, ebsv1.ProjectMemberUserLabelPrefix) {
			continue
		}
		if err := a.validateMember(ctx, strings.TrimPrefix(key, ebsv1.ProjectMemberUserLabelPrefix), value); err != nil {
			return err
		}
	}
	meta["labels"] = labels
	return nil
}

func (a *Authorizer) validateProjectUpdate(ctx context.Context, who identity.Principal, old, candidate mutation.Object) error {
	oldMeta := objectMap(old["metadata"])
	newMeta := objectMap(candidate["metadata"])
	oldLabels := objectMap(oldMeta["labels"])
	if who.IsUser() && oldLabels[ebsv1.ProjectMemberUserLabelPrefix+who.Subject] != ebsv1.ProjectMemberOwner {
		return deny("only a Project owner can update the Project")
	}
	oldValue, oldSet := objectMap(oldMeta["annotations"])[ebsv1.ProjectArtifactsAnnotation]
	newValue, newSet := objectMap(newMeta["annotations"])[ebsv1.ProjectArtifactsAnnotation]
	if (oldSet != newSet || !reflect.DeepEqual(oldValue, newValue)) &&
		!who.IsPrivileged() {
		return deny("Project artifact instance requires an Ops or Admin owner")
	}
	return a.validateProjectLabels(ctx, who, oldMeta, newMeta)
}

func (a *Authorizer) validateProjectLabels(ctx context.Context, who identity.Principal, oldMeta, newMeta map[string]any) error {
	oldLabels := objectMap(oldMeta["labels"])
	newLabels := objectMap(newMeta["labels"])
	oldPurpose, oldSet := oldLabels[ebsv1.BuildPurposeLabel]
	newPurpose, newSet := newLabels[ebsv1.BuildPurposeLabel]
	if (oldSet != newSet || !reflect.DeepEqual(oldPurpose, newPurpose)) &&
		!who.IsPrivileged() {
		return deny("Project build purpose requires an Ops or Admin owner")
	}
	if who.Scope == identity.UserScope && !reflect.DeepEqual(oldLabels[ebsv1.ProjectTypeLabel], newLabels[ebsv1.ProjectTypeLabel]) {
		if oldLabels[ebsv1.ProjectTypeLabel] != nil || newLabels[ebsv1.ProjectTypeLabel] != "personal" {
			return deny("ordinary users cannot change Project type")
		}
	}
	if !who.IsUser() {
		for key, role := range oldLabels {
			if strings.HasPrefix(key, ebsv1.ProjectMemberUserLabelPrefix) && !reflect.DeepEqual(newLabels[key], role) {
				return deny("only Project owners can manage members")
			}
		}
	}
	hasOwner := false
	for key, value := range newLabels {
		name, member := strings.CutPrefix(key, ebsv1.ProjectMemberUserLabelPrefix)
		if !member {
			continue
		}
		hasOwner = hasOwner || value == ebsv1.ProjectMemberOwner
		if oldRole, exists := oldLabels[key]; exists && reflect.DeepEqual(oldRole, value) {
			continue
		}
		if !who.IsUser() {
			return deny("only Project owners can manage members")
		}
		if name == who.Subject && value == ebsv1.ProjectMemberBuilder {
			continue
		}
		if err := a.validateMember(ctx, name, value); err != nil {
			return err
		}
	}
	if !hasOwner {
		return deny("Project requires at least one owner")
	}
	return nil
}

func (a *Authorizer) validateMember(ctx context.Context, name string, value any) error {
	role, _ := value.(string)
	if name == "" || !ebsv1.IsProjectMemberRole(role) {
		return deny("Project member requires a username and a builder or owner role")
	}
	client := iamclient.New(a.upstream)
	user, status, err := client.GetUser(ctx, name)
	if err != nil || status != http.StatusOK || user.Name != name || user.DeletionTimestamp != nil || user.Spec.Enabled == nil || !*user.Spec.Enabled || len(user.Spec.Scopes) != 1 ||
		(identity.Scope(user.Spec.Scopes[0]) != identity.UserScope && identity.Scope(user.Spec.Scopes[0]) != identity.OpsScope) {
		return deny("Project user must exist, be enabled and have User or Ops scope")
	}
	return nil
}
