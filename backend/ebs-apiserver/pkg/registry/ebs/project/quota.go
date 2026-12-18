package project

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	internalversion "k8s.io/apimachinery/pkg/apis/meta/internalversion"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/apiserver/pkg/registry/rest"

	ebsv1 "ebs-api/ebs/v1"
	iamv1 "ebs-api/iam/v1"
	"ebs-apiserver/pkg/storage/es"
)

// ValidateQuota checks newly assigned owners only. Concurrent writes can exceed this soft limit.
func ValidateQuota(client *es.Client, countProjects func(context.Context, *internalversion.ListOptions) (int64, error)) rest.ValidateObjectUpdateFunc {
	return func(ctx context.Context, obj, old runtime.Object) error {
		project := obj.(*ebsv1.Project)
		var previous map[string]string
		if old != nil {
			previous = old.(*ebsv1.Project).Labels
		}
		added := false
		for key, role := range project.Labels {
			owner, member := strings.CutPrefix(key, ebsv1.ProjectMemberUserLabelPrefix)
			if !member || role != ebsv1.ProjectMemberOwner || previous[key] == role {
				continue
			}
			added = true
			user, err := readOwner(ctx, client, owner, true)
			if err != nil {
				return err
			}
			if user == nil {
				path := field.NewPath("metadata", "labels").Key(key)
				return apierrors.NewInvalid(ebsv1.Kind("Project"), project.Name, field.ErrorList{
					field.Invalid(path, owner, "owner User must exist and be enabled"),
				})
			}
			if user.Spec.Quota == nil || user.Spec.Quota.Projects == nil {
				continue
			}
			used, err := countProjects(ctx, ownedProjects(owner))
			if err != nil {
				return apierrors.NewServiceUnavailable("project quota count is unavailable")
			}
			if used >= int64(*user.Spec.Quota.Projects) {
				message := fmt.Sprintf("owner=%s limit=%d used=%d", owner, *user.Spec.Quota.Projects, used)
				return ownershipForbidden(ebsv1.Resource("projects"), project.Name, "ProjectQuotaExceeded", message)
			}
		}
		// A newly admitted owner is already known to be active.
		if added {
			return nil
		}
		for key, role := range previous {
			if !strings.HasPrefix(key, ebsv1.ProjectMemberUserLabelPrefix) || role != ebsv1.ProjectMemberOwner || project.Labels[key] == role {
				continue
			}
			active, err := hasActiveOwner(ctx, client, project.Labels, "", nil)
			if err != nil {
				return err
			}
			if !active {
				return ownershipForbidden(ebsv1.Resource("projects"), project.Name, "LastProjectOwner", "Project requires at least one active owner")
			}
			break
		}
		return nil
	}
}

func ownershipForbidden(resource schema.GroupResource, name, cause, message string) error {
	err := apierrors.NewForbidden(resource, name, fmt.Errorf("%s: %s", cause, message))
	err.ErrStatus.Details.Causes = []metav1.StatusCause{{Type: metav1.CauseType(cause), Message: message}}
	return err
}

func ownedProjects(username string) *internalversion.ListOptions {
	return &internalversion.ListOptions{LabelSelector: labels.SelectorFromSet(labels.Set{
		ebsv1.ProjectMemberUserLabelPrefix + username: ebsv1.ProjectMemberOwner,
	})}
}

func readOwner(ctx context.Context, client *es.Client, name string, quota bool) (*iamv1.User, error) {
	fields := []string{"data.metadata.name", "data.metadata.uid", "data.metadata.deletionTimestamp", "data.spec.enabled"}
	if quota {
		fields = append(fields, "data.spec.quota")
	}
	hit, err := client.GetWithSourceFilter(ctx, "user", name, es.SourceFilter{Includes: fields})
	if es.IsDocumentNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, apierrors.NewServiceUnavailable("Project owner lookup unavailable")
	}
	var doc es.Document
	var user iamv1.User
	if err := hit.Decode(&doc); err != nil {
		return nil, apierrors.NewInternalError(err)
	}
	if err := json.Unmarshal(doc.Data, &user); err != nil {
		return nil, apierrors.NewInternalError(err)
	}
	if user.UID == "" || user.Name != name {
		return nil, apierrors.NewServiceUnavailable("invalid Project owner response")
	}
	if user.DeletionTimestamp != nil || user.Spec.Enabled == nil || !*user.Spec.Enabled {
		return nil, nil
	}
	return &user, nil
}

func hasActiveOwner(ctx context.Context, client *es.Client, members map[string]string, exclude string, cache map[string]bool) (bool, error) {
	for key, role := range members {
		name, member := strings.CutPrefix(key, ebsv1.ProjectMemberUserLabelPrefix)
		if !member || name == exclude || role != ebsv1.ProjectMemberOwner {
			continue
		}
		active, known := cache[name]
		if !known {
			user, err := readOwner(ctx, client, name, false)
			if err != nil {
				return false, err
			}
			active = user != nil
			if cache != nil {
				cache[name] = active
			}
		}
		if active {
			return true, nil
		}
	}
	return false, nil
}

// ValidateUserRemoval prevents disabling or deleting the last active owner of any Project.
func ValidateUserRemoval(ctx context.Context, client *es.Client, projects rest.Lister, user *iamv1.User) error {
	if user.Spec.Enabled == nil || !*user.Spec.Enabled || user.DeletionTimestamp != nil {
		return nil
	}
	obj, err := projects.List(ctx, ownedProjects(user.Name))
	if err != nil {
		return apierrors.NewServiceUnavailable("owned Project lookup unavailable")
	}
	list, ok := obj.(*ebsv1.ProjectList)
	if !ok || list == nil || list.Continue != "" {
		return apierrors.NewServiceUnavailable("invalid owned Project list")
	}
	cache := make(map[string]bool)
	for _, project := range list.Items {
		active, err := hasActiveOwner(ctx, client, project.Labels, user.Name, cache)
		if err != nil {
			return err
		}
		if !active {
			message := fmt.Sprintf("add another active owner to Project %q first", project.Name)
			return ownershipForbidden(iamv1.Resource("users"), user.Name, "LastProjectOwner", message)
		}
	}
	return nil
}
