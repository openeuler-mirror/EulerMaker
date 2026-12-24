package job

import (
	"context"
	"testing"
	"time"

	"controller-manager/pkg/controller"
)

func TestRunningKeySeparatesActionFromProject(t *testing.T) {
	for _, project := range []string{"jobs", "oldjobs", "running", "archive", "cleanup"} {
		t.Run(project, func(t *testing.T) {
			job := runningJob()
			job.Namespace = project
			c, _, _, _ := newTestController(t, time.Unix(1000, 0), job, nil, &fakeClient{}, false)
			defer c.Queue().ShutDown()
			identity := project + "/" + job.Name
			result, err := c.sync(context.Background(), "running/"+identity)
			if err != nil || result.RequeueAfter != c.config.RunnerLostGracePeriod {
				t.Fatalf("expected Runner-loss observation, got result=%+v err=%v", result, err)
			}
			if c.observations[identity].JobUID != job.UID {
				t.Fatalf("missing observation for %s", identity)
			}
		})
	}
}

func TestSyncRejectsInvalidQueueKeys(t *testing.T) {
	c, _, _, _ := newTestController(t, time.Unix(1000, 0), runningJob(), nil, &fakeClient{}, false)
	defer c.Queue().ShutDown()
	for _, key := range []string{
		"project/job", "jobs/project/job", "oldjobs/project/job", "unknown/project/job",
		"/project/job", "running//job", "archive/project/", "cleanup/project/job/extra",
	} {
		if _, err := c.sync(context.Background(), key); !controller.IsPermanent(err) {
			t.Errorf("key %q: expected permanent error, got %v", key, err)
		}
	}
}
