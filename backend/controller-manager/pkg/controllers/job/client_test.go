package job

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"

	clientpkg "controller-manager/pkg/clients/apiserver"
	ebsv1 "ebs-api/ebs/v1"
)

func TestHistoryProjections(t *testing.T) {
	const root = "/apis/ebs/v1/projects/project/"
	const jobFields = "metadata,status.phase,status.endTime"
	parent := metav1.ObjectMeta{Namespace: "project", Name: "build", UID: "uid", ResourceVersion: "1"}
	old := runningJob()
	old.TypeMeta = metav1.TypeMeta{APIVersion: "ebs/v1", Kind: "Job"}
	old.Status.Phase = ebsv1.JobFailed
	old.Status.EndTime = metav1.NewTime(time.Unix(1000, 0))
	old.Labels[ebsv1.JobRetentionPeriodLabel] = "12h"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		fields := jobFields
		var body any
		switch r.URL.Path {
		case "/apis/ebs/v1/oldjobs":
			if q.Get("labelSelector") != ebsv1.JobRetentionPeriodLabel || q.Get("limit") != "500" || q.Get("continue") != "cursor" {
				t.Errorf("unexpected OldJob query: %v", q)
			}
			body = &ebsv1.JobList{TypeMeta: metav1.TypeMeta{APIVersion: "ebs/v1", Kind: "JobList"}, Items: []ebsv1.Job{*old}}
		case root + "oldjobs/job":
			body = old
		case root + "builds/build":
			fields = "metadata,spec.buildType,status.phase"
			body = &ebsv1.Build{
				TypeMeta: metav1.TypeMeta{APIVersion: "ebs/v1", Kind: "Build"}, ObjectMeta: parent,
				Spec: ebsv1.BuildSpec{BuildType: ebsv1.BuildTypeFull}, Status: ebsv1.BuildStatus{Phase: ebsv1.BuildSuccess},
			}
		case root + "buildinfos/build":
			fields = "metadata,status.phase"
			body = &ebsv1.BuildInfo{
				TypeMeta: metav1.TypeMeta{APIVersion: "ebs/v1", Kind: "BuildInfo"}, ObjectMeta: parent,
				Status: ebsv1.BuildInfoStatus{Phase: ebsv1.BuildInfoCompleted},
			}
		case root + "rpmrepos/build":
			fields = "metadata,status.repository.transition,status.release.phase,status.release.transition"
			body = &ebsv1.RpmRepo{
				TypeMeta: metav1.TypeMeta{APIVersion: "ebs/v1", Kind: "RpmRepo"}, ObjectMeta: parent,
				Status: ebsv1.RpmRepoStatus{Release: &ebsv1.RpmRepoReleaseStatus{Phase: ebsv1.RpmRepoReleaseReady}},
			}
		default:
			t.Errorf("unexpected request %s", r.URL)
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet || q.Get("includeFields") != fields {
			t.Errorf("unexpected projection %s %s", r.Method, r.URL)
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(body); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	shared, err := clientpkg.New(&rest.Config{Host: server.URL}, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	client := newAPIClient(shared, nil, time.Second)
	ctx := context.Background()
	page, err := client.ListOldJobHistoryPage(ctx, "cursor", historyPageSize)
	if err != nil || len(page.Items) != 1 || page.Items[0].(*ebsv1.Job).Labels[ebsv1.JobRetentionPeriodLabel] != "12h" {
		t.Fatalf("page=%v err=%v", page, err)
	}
	latest, err := client.GetHistoryJob(ctx, old.Namespace, old.Name, true)
	if err != nil || !latest.Status.EndTime.Equal(&old.Status.EndTime) {
		t.Fatalf("old job=%v err=%v", latest, err)
	}
	c := &Controller{client: client}
	if err := c.checkHistoryParents(ctx, latest); err != nil {
		t.Fatal(err)
	}
}
