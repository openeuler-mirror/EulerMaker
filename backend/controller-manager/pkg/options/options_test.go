package options

import (
	"flag"
	"testing"
	"time"

	"k8s.io/klog/v2"
)

func TestLeaderElectionOption(t *testing.T) {
	args := []string{"--apiserver=https://api:8443", "--insecure-skip-verify=true"}
	if opts, err := Parse(args); err != nil || opts.Manager.LeaderElect {
		t.Fatalf("expected standalone by default: enabled=%t err=%v", opts.Manager.LeaderElect, err)
	}
	if opts, err := Parse(append(args, "--leader-elect")); err != nil || !opts.Manager.LeaderElect {
		t.Fatalf("expected election enabled: enabled=%t err=%v", opts.Manager.LeaderElect, err)
	}
}

func TestJobHistoryAction(t *testing.T) {
	base := []string{"--apiserver=https://api:8443", "--insecure-skip-verify=true"}
	for _, action := range []string{"delete", "archive"} {
		o, err := Parse(append(base, "--job-history-action="+action))
		if err != nil || o.Job.HistoryAction != action {
			t.Fatalf("action=%s options=%+v error=%v", action, o.Job, err)
		}
	}
	if _, err := Parse(append(base, "--job-history-action=unknown", "--job-history-gc-enabled=false")); err == nil {
		t.Fatal("invalid action must be rejected even when GC is disabled")
	}
}

func TestClientCertificateOptions(t *testing.T) {
	if _, err := Parse([]string{"--apiserver=https://api:8443", "--insecure-skip-verify=true", "--apiserver-client-cert=client.crt"}); err == nil {
		t.Fatal("unpaired client certificate was accepted")
	}
	o, err := Parse([]string{
		"--apiserver=https://api:8443", "--insecure-skip-verify=true",
		"--apiserver-client-cert=client.crt", "--apiserver-client-key=client.key",
	})
	if err != nil {
		t.Fatal(err)
	}
	if o.API.ClientCert != "client.crt" || o.API.ClientKey != "client.key" {
		t.Fatalf("unexpected client certificate options: %+v", o.API)
	}
}

func TestParseDebugVerbosity(t *testing.T) {
	flags := flag.NewFlagSet("test", flag.ContinueOnError)
	klog.InitFlags(flags)
	previous := flags.Lookup("v").Value.String()
	t.Cleanup(func() { _ = flags.Set("v", previous) })
	if _, err := Parse([]string{"--apiserver=https://api:8443", "--insecure-skip-verify=true", "--v=4"}); err != nil {
		t.Fatal(err)
	}
	if !klog.V(4).Enabled() {
		t.Fatal("debug verbosity was not enabled")
	}
}

func TestParseDevelopmentOptions(t *testing.T) {
	o, err := Parse([]string{"--apiserver=https://api:8443", "--insecure-skip-verify=true"})
	if err != nil {
		t.Fatal(err)
	}
	if o.Manager.Workers != 6 || o.Source.PollPeriod != 10*time.Second || o.Source.PollPageSize != 500 || o.Manager.ControllerMaxRetries != 15 {
		t.Fatalf("unexpected defaults: %+v", o)
	}
	if o.API.ClientQPS != 50 || o.API.ClientBurst != 100 {
		t.Fatalf("unexpected API rate limits: %+v", o.API)
	}
	if o.Snapshot.ResolveWorkers != 10 {
		t.Fatalf("unexpected Snapshot resolve workers: %d", o.Snapshot.ResolveWorkers)
	}
	if o.Snapshot.FailureRetryLimit != 5 {
		t.Fatalf("unexpected Snapshot failure retry limit: %d", o.Snapshot.FailureRetryLimit)
	}
	if o.Manager.SlowRetryInitialDelay != 30*time.Second || o.Manager.SlowRetryMaxDelay != 15*time.Minute || o.Manager.SlowRetryJitter != 0.2 {
		t.Fatalf("unexpected slow retry defaults: %+v", o.Manager)
	}
	if o.Job.RunnerLostGracePeriod != 5*time.Minute || !o.Job.HistoryGCEnabled || o.Job.HistoryRetention != 168*time.Hour || o.Job.HistoryAction != "delete" {
		t.Fatalf("unexpected Job controller defaults: %+v", o)
	}
	if o.Runner.HeartbeatTimeout != 2*time.Minute || o.Runner.StartupGracePeriod != 5*time.Minute {
		t.Fatalf("unexpected Runner controller defaults: %+v", o.Runner)
	}
	if o.RpmRepo.MaxJobsPerBatch != 100 || o.RpmRepo.MaterializeRetryLimit != 3 || o.ArtifactManager.Timeout != 30*time.Second {
		t.Fatalf("unexpected RpmRepo controller defaults: %+v", o.RpmRepo)
	}
}

func TestParseRpmRepoFlags(t *testing.T) {
	o, err := Parse([]string{
		"--apiserver=https://api:8443",
		"--insecure-skip-verify=true",
		"--rpmrepo-max-jobs-per-batch=5",
		"--rpmrepo-materialize-retry-limit=4",
		"--artifact-manager-timeout=10s",
	})
	if err != nil {
		t.Fatal(err)
	}
	if o.RpmRepo.MaxJobsPerBatch != 5 || o.RpmRepo.MaterializeRetryLimit != 4 {
		t.Fatalf("flat RpmRepo limits were not stored: %+v", o.RpmRepo)
	}
	if o.ArtifactManager.Timeout != 10*time.Second {
		t.Fatalf("artifact manager flags were not stored: %+v", o.ArtifactManager)
	}
}

func TestParseClientRateLimits(t *testing.T) {
	o, err := Parse([]string{
		"--apiserver=https://api:8443", "--insecure-skip-verify=true",
		"--client-qps=75", "--client-burst=150",
	})
	if err != nil {
		t.Fatal(err)
	}
	config, err := o.RESTConfig()
	if err != nil {
		t.Fatal(err)
	}
	if config.QPS != 75 || config.Burst != 150 {
		t.Fatalf("REST client rate limits = %v/%d, want 75/150", config.QPS, config.Burst)
	}
}

func TestParseRejectsInvalidRpmRepoOptions(t *testing.T) {
	for _, args := range [][]string{
		{"--apiserver=https://api:8443", "--insecure-skip-verify=true", "--rpmrepo-materialize-retry-limit=0"},
		{"--apiserver=https://api:8443", "--insecure-skip-verify=true", "--rpmrepo-max-jobs-per-batch=0"},
		{"--apiserver=https://api:8443", "--insecure-skip-verify=true", "--artifact-manager-timeout=0"},
	} {
		if _, err := Parse(args); err == nil {
			t.Fatalf("invalid RpmRepo options were accepted: %v", args)
		}
	}
}

func TestParseFlatFlagsIntoNestedOptions(t *testing.T) {
	o, err := Parse([]string{
		"--apiserver=https://api:8443",
		"--insecure-skip-verify=true",
		"--workers=3",
		"--poll-page-size=100",
		"--job-runner-lost-grace-period=1m",
		"--job-history-gc-enabled=false",
		"--job-history-retention=72h",
		"--runner-heartbeat-timeout=3m",
		"--runner-startup-grace-period=6m",
	})
	if err != nil {
		t.Fatal(err)
	}
	if o.Manager.Workers != 3 || o.Source.PollPageSize != 100 {
		t.Fatalf("flat common flags were not stored in nested options: %+v", o)
	}
	if o.Job.RunnerLostGracePeriod != time.Minute || o.Job.HistoryGCEnabled || o.Job.HistoryRetention != 72*time.Hour {
		t.Fatalf("flat Job flags were not stored in nested options: %+v", o.Job)
	}
	if o.Runner.HeartbeatTimeout != 3*time.Minute || o.Runner.StartupGracePeriod != 6*time.Minute {
		t.Fatalf("flat Runner flags were not stored in nested options: %+v", o.Runner)
	}
}

func TestParseRejectsInvalidJobControllerDurations(t *testing.T) {
	if _, err := Parse([]string{"--apiserver=https://api:8443", "--insecure-skip-verify=true", "--job-runner-lost-grace-period=0"}); err == nil {
		t.Fatal("zero runner lost grace period was accepted")
	}
	if _, err := Parse([]string{"--apiserver=https://api:8443", "--insecure-skip-verify=true", "--controller-max-retries=-1"}); err == nil {
		t.Fatal("negative controller max retries was accepted")
	}
	if _, err := Parse([]string{"--apiserver=https://api:8443", "--insecure-skip-verify=true", "--controller-slow-retry-initial-delay=2m", "--controller-slow-retry-max-delay=1m"}); err == nil {
		t.Fatal("slow retry maximum below initial delay was accepted")
	}
	if _, err := Parse([]string{"--apiserver=https://api:8443", "--insecure-skip-verify=true", "--controller-slow-retry-jitter=1"}); err == nil {
		t.Fatal("slow retry jitter outside [0, 1) was accepted")
	}
	if _, err := Parse([]string{"--apiserver=https://api:8443", "--insecure-skip-verify=true", "--job-history-retention=0"}); err == nil {
		t.Fatal("zero enabled history retention was accepted")
	}
	if _, err := Parse([]string{"--apiserver=https://api:8443", "--insecure-skip-verify=true", "--job-history-gc-enabled=false", "--job-history-retention=0"}); err != nil {
		t.Fatalf("disabled GC rejected unused retention: %v", err)
	}
	if _, err := Parse([]string{"--apiserver=https://api:8443", "--insecure-skip-verify=true", "--runner-heartbeat-timeout=0"}); err == nil {
		t.Fatal("zero Runner heartbeat timeout was accepted")
	}
}
func TestParseRequiresTLSConfiguration(t *testing.T) {
	if _, err := Parse([]string{"--apiserver=https://api:8443"}); err == nil {
		t.Fatal("expected TLS validation error")
	}
}
