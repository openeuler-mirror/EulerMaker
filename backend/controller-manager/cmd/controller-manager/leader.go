package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
	coordination "k8s.io/client-go/kubernetes/typed/coordination/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"

	"controller-manager/pkg/health"
)

const leaseName = "controller-manager"

func leaderElectionConfig() (leaderelection.LeaderElectionConfig, error) {
	var cfg leaderelection.LeaderElectionConfig
	config, err := rest.InClusterConfig()
	if err != nil {
		return cfg, fmt.Errorf("load Kubernetes credentials for leader election: %w", err)
	}
	namespace, err := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/namespace")
	if err != nil {
		return cfg, fmt.Errorf("read Pod namespace: %w", err)
	}
	ns := strings.TrimSpace(string(namespace))
	if ns == "" {
		return cfg, fmt.Errorf("empty Pod namespace for leader election")
	}
	host, err := os.Hostname()
	if err != nil {
		return cfg, fmt.Errorf("get Pod hostname: %w", err)
	}
	config.Timeout = 5 * time.Second
	client, err := coordination.NewForConfig(config)
	if err != nil {
		return cfg, fmt.Errorf("create Kubernetes Lease client: %w", err)
	}
	return leaseConfig(client, ns, host), nil
}

func leaseConfig(client coordination.CoordinationV1Interface, namespace, host string) leaderelection.LeaderElectionConfig {
	return leaderelection.LeaderElectionConfig{
		Name: leaseName,
		Lock: &resourcelock.LeaseLock{
			LeaseMeta:  metav1.ObjectMeta{Name: leaseName, Namespace: namespace},
			Client:     client,
			LockConfig: resourcelock.ResourceLockConfig{Identity: host + "_" + string(uuid.NewUUID())},
		},
		LeaseDuration: 15 * time.Second,
		RenewDeadline: 10 * time.Second,
		RetryPeriod:   2 * time.Second,
		// Cancellation starts worker shutdown; it does not guarantee that writes have stopped.
		ReleaseOnCancel: false,
	}
}

func runWithLeaderElection(ctx context.Context, cfg leaderelection.LeaderElectionConfig, probes *health.Server, run func(context.Context) error) error {
	electionCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer probes.SetReady(false)
	standby := make(chan struct{}, 1)
	acquired := make(chan context.Context, 1)
	stopped := make(chan struct{})
	cfg.Callbacks = leaderelection.LeaderCallbacks{
		OnNewLeader: func(id string) {
			if id != "" && id != cfg.Lock.Identity() {
				select {
				case standby <- struct{}{}:
				default:
				}
			}
		},
		OnStartedLeading: func(active context.Context) { acquired <- active },
		OnStoppedLeading: func() { close(stopped) },
	}
	elector, err := leaderelection.NewLeaderElector(cfg)
	if err != nil {
		return fmt.Errorf("configure leader election: %w", err)
	}
	go elector.Run(electionCtx)
	// Run controllers synchronously: client-go does not wait for OnStartedLeading to exit.
	for {
		select {
		case <-standby:
			probes.SetReady(true)
			continue
		case active := <-acquired:
			if active.Err() == nil {
				probes.SetReady(false)
				probes.SetLeader(true)
				stop := context.AfterFunc(active, func() {
					probes.SetReady(false)
					probes.SetLeader(false)
				})
				err = run(active)
				stop()
				probes.SetLeader(false)
			}
			cancel()
			<-stopped
			if err != nil {
				return err
			}
		case <-stopped:
		}
		if ctx.Err() != nil {
			return nil
		}
		return fmt.Errorf("lost leadership of Lease %s", cfg.Lock.Describe())
	}
}
