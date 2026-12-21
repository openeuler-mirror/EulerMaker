package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"

	"github.com/gin-gonic/gin"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"

	ebsv1 "ebs-api/ebs/v1"
)

// The result is immutable and Build names are never reused. Check its owner
// independently of caller projections, then let the proxy stream the requested fields.
func (a *Handler) readBuildResult(c *gin.Context) {
	project, name := c.Param("project"), c.Param("name")
	base := "/apis/ebs/v1/projects/" + url.PathEscape(project)
	buildPath := base + "/builds/" + url.PathEscape(name)
	uid := a.publishedBuildUID(c, buildPath)
	if uid == "" {
		return
	}

	var result ebsv1.BuildResult
	path := base + "/buildresults/" + url.PathEscape(name) + "?includeFields=metadata"
	if !a.readReleaseMetadata(c, path, &result) {
		return
	}
	owner := metav1.GetControllerOf(&result)
	if result.Kind != "BuildResult" || result.APIVersion != ebsv1.SchemeGroupVersion.String() ||
		result.Namespace != project || result.Name != name || owner == nil ||
		owner.APIVersion != ebsv1.SchemeGroupVersion.String() || owner.Kind != "Build" || owner.Name != name || owner.UID != uid {
		klog.ErrorS(nil, "BuildResult identity or owner mismatch", "project", project, "build", name, "buildUID", uid)
		c.AbortWithStatusJSON(http.StatusBadGateway, gin.H{"error": "invalid BuildResult ownership"})
		return
	}
	if result.DeletionTimestamp != nil {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	// Deletion can race with the result request itself. Check again before
	// exposing any part of the response, including its headers.
	a.upstream.ForwardChecked(c, func() {
		if latest := a.publishedBuildUID(c, buildPath); latest != "" && latest != uid {
			c.AbortWithStatus(http.StatusNotFound)
		}
	})
}

func (a *Handler) publishedBuildUID(c *gin.Context, path string) types.UID {
	var build ebsv1.Build
	const fields = "?includeFields=metadata,status.phase,status.stage"
	if !a.readReleaseMetadata(c, path+fields, &build) {
		return ""
	}
	if build.Kind != "Build" || build.APIVersion != ebsv1.SchemeGroupVersion.String() ||
		build.Namespace != c.Param("project") || build.Name != c.Param("name") || build.UID == "" || !build.Status.Phase.IsValid() {
		c.AbortWithStatusJSON(http.StatusBadGateway, gin.H{"error": "invalid Build response"})
		return ""
	}
	if build.DeletionTimestamp != nil || build.Status.Phase != ebsv1.BuildSuccess || build.Status.Stage != ebsv1.BuildStagePublish {
		c.AbortWithStatus(http.StatusNotFound)
		return ""
	}
	return build.UID
}

func (a *Handler) readReleaseMetadata(c *gin.Context, path string, target any) bool {
	response, err := a.upstream.Do(c.Request.Context(), http.MethodGet, path, nil, nil)
	if err != nil {
		c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"error": "release lookup unavailable"})
		return false
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		status := response.StatusCode
		if status < 400 || status > 599 {
			status = http.StatusBadGateway
		}
		if retry := response.Header.Get("Retry-After"); retry != "" {
			c.Header("Retry-After", retry)
		}
		c.AbortWithStatus(status)
		return false
	}
	// Only the internal metadata projections are buffered. Large results bypass this bound.
	const limit = 1 << 20
	raw, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil || len(raw) > limit || json.Unmarshal(raw, target) != nil {
		c.AbortWithStatusJSON(http.StatusBadGateway, gin.H{"error": "invalid release metadata"})
		return false
	}
	return true
}
