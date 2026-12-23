package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"

	"golang.org/x/sync/errgroup"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"controller-manager/pkg/clients/apiserver"
	"controller-manager/pkg/clients/gitserver"
	buildcontroller "controller-manager/pkg/controllers/build"
	buildinfocontroller "controller-manager/pkg/controllers/buildinfo"
	jobcontroller "controller-manager/pkg/controllers/job"
	rpmrepocontroller "controller-manager/pkg/controllers/rpmrepo"
	runnercontroller "controller-manager/pkg/controllers/runner"
	snapshotcontroller "controller-manager/pkg/controllers/snapshot"
	"controller-manager/pkg/health"
	"controller-manager/pkg/manager"
	"controller-manager/pkg/options"
	"controller-manager/pkg/serviceconfig"
	"controller-manager/pkg/source"
)

func main() {
	o, err := options.Parse(os.Args[1:])
	if err != nil {
		log.Fatal(err)
	}
	if o.API.InsecureSkipVerify {
		log.Print("WARNING: TLS server certificate verification is disabled")
	}
	config, err := o.RESTConfig()
	if err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	apiClient, err := apiserver.New(config, o.API.RequestTimeout)
	if err != nil {
		log.Fatal(err)
	}
	healthServer := health.New(o.Health.Address)
	group, ctx := errgroup.WithContext(ctx)
	group.Go(func() error { return healthServer.Run(ctx) })
	group.Go(func() error {
		run := func(active context.Context) error {
			return runControllers(active, o, apiClient, healthServer)
		}
		if !o.Manager.LeaderElect {
			healthServer.SetLeader(true)
			defer healthServer.SetLeader(false)
			return run(ctx)
		}
		cfg, err := leaderElectionConfig()
		if err != nil {
			return err
		}
		return runWithLeaderElection(ctx, cfg, healthServer, run)
	})
	if err := group.Wait(); err != nil {
		log.Fatal(err)
	}
}

func runControllers(ctx context.Context, o options.Options, apiClient *apiserver.Client, healthServer *health.Server) error {
	watchFactory := source.NewWatchSourceFactory(func(gvr schema.GroupVersionResource) (source.WatchResource, error) {
		return apiClient.ResolveWatch(ctx, gvr)
	}, o.Source.ResyncPeriod, o.Source.SourceStaleThreshold)
	pollingFactory := source.NewPollingSourceFactory(apiClient.ListPage, int64(o.Source.PollPageSize), o.Source.SourceStaleThreshold)
	services := serviceconfig.New(apiClient, gitserver.Config{Timeout: o.GitServer.Timeout, Retries: o.GitServer.Retries, CacheTTL: o.GitServer.CacheTTL})
	initializers := map[string]manager.InitFunc{
		buildcontroller.Name: buildcontroller.Initializer(buildcontroller.Config{PollPeriod: o.Source.PollPeriod, MaxRetries: o.Manager.ControllerMaxRetries}),
		jobcontroller.Name: jobcontroller.Initializer(jobcontroller.Config{
			RunnerLostGracePeriod:    o.Job.RunnerLostGracePeriod,
			RunnerHeartbeatTimeout:   o.Runner.HeartbeatTimeout,
			RunnerStartupGracePeriod: o.Runner.StartupGracePeriod,
			HistoryGCEnabled:         o.Job.HistoryGCEnabled,
			HistoryRetention:         o.Job.HistoryRetention,
			HistoryAction:            o.Job.HistoryAction,
			MaxRetries:               o.Manager.ControllerMaxRetries,
			ArtifactManagerTimeout:   o.ArtifactManager.Timeout,
		}, services),
		runnercontroller.Name: runnercontroller.Initializer(runnercontroller.Config{HeartbeatTimeout: o.Runner.HeartbeatTimeout, StartupGracePeriod: o.Runner.StartupGracePeriod, MaxRetries: o.Manager.ControllerMaxRetries}),
		rpmrepocontroller.Name: rpmrepocontroller.Initializer(rpmrepocontroller.Config{
			ArtifactManagerTimeout: o.ArtifactManager.Timeout,
			MaxJobsPerBatch:        o.RpmRepo.MaxJobsPerBatch,
			MaterializeRetryLimit:  o.RpmRepo.MaterializeRetryLimit,
			PollPeriod:             o.Source.PollPeriod,
			MaxRetries:             o.Manager.ControllerMaxRetries,
			Backoff: rpmrepocontroller.Backoff{
				Initial: o.Manager.SlowRetryInitialDelay,
				Max:     o.Manager.SlowRetryMaxDelay,
				Jitter:  o.Manager.SlowRetryJitter,
			},
		}, services),
		snapshotcontroller.Name: snapshotcontroller.Initializer(snapshotcontroller.Config{PollPeriod: o.Source.PollPeriod, ResolveWorkers: o.Snapshot.ResolveWorkers, ResolveBudget: o.Snapshot.ResolveBudget, SyncRequeueDelay: o.Snapshot.SyncRequeueDelay, FailureLimit: o.Snapshot.FailureRetryLimit, MaxRetries: o.Manager.ControllerMaxRetries}, services),
		buildinfocontroller.Name: buildinfocontroller.Initializer(buildinfocontroller.Config{PollPeriod: o.Source.PollPeriod, MaxRetries: o.Manager.ControllerMaxRetries,
			ArtifactManagerTimeout: o.ArtifactManager.Timeout,
			DcgPruneGrace:          o.BuildInfo.DcgPruneGrace, RpmRepoReadyRetryLimit: o.BuildInfo.RpmRepoReadyRetryLimit,
			SnapshotReadyRetryLimit: o.BuildInfo.SnapshotReadyRetryLimit, SpecFileCacheSize: o.BuildInfo.SpecFileCacheSize,
		}, services),
	}
	m, err := manager.New(initializers, manager.Dependencies{Client: apiClient, WatchFactory: watchFactory, PollingFactory: pollingFactory}, manager.Config{Workers: o.Manager.Workers, Controllers: o.Manager.Controllers, CacheSyncTimeout: o.Manager.CacheSyncTimeout, ShutdownTimeout: o.Manager.ShutdownTimeout, SlowRetryInitial: o.Manager.SlowRetryInitialDelay, SlowRetryMax: o.Manager.SlowRetryMaxDelay, SlowRetryJitter: o.Manager.SlowRetryJitter}, healthServer)
	if err != nil {
		return err
	}
	return m.Run(ctx)
}
