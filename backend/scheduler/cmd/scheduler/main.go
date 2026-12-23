package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"

	"golang.org/x/sync/errgroup"

	"scheduler/pkg/client"
	"scheduler/pkg/options"
	"scheduler/pkg/scheduler"
)

func main() {
	o, err := options.Parse(os.Args[1:])
	if err != nil {
		log.Fatal(err)
	}
	if o.InsecureSkipVerify {
		log.Print("WARNING: TLS server certificate verification is disabled")
	}
	config, err := o.RESTConfig()
	if err != nil {
		log.Fatal(err)
	}
	apiClient, err := client.New(config, o.RequestTimeout)
	if err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	s, err := scheduler.New(o, apiClient)
	if err != nil {
		log.Fatal(err)
	}
	group, ctx := errgroup.WithContext(ctx)
	group.Go(func() error { return s.RunHealth(ctx) })
	group.Go(func() error {
		if !o.LeaderElect {
			s.SetLeader(true)
			defer s.SetLeader(false)
			return s.Run(ctx)
		}
		cfg, err := leaderElectionConfig()
		if err != nil {
			return err
		}
		return runWithLeaderElection(ctx, cfg, s)
	})
	if err := group.Wait(); err != nil {
		log.Fatal(err)
	}
}
