package options

import (
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"ebs-runner/pkg/artifact"
	"ebs-runner/pkg/gateway"
)

func TestBuildUIDRange(t *testing.T) {
	for _, tc := range []struct {
		value      string
		start, end uint32
	}{
		{"", 0, 0},
		{"20000-29999", 20000, 29999},
		{"2147483647-2147483647", 2147483647, 2147483647},
	} {
		cfg, err := LoadConfig([]string{"--machine-credential-file=creds", "--build-uid-range=" + tc.value})
		if err != nil || cfg.BuildUIDStart != tc.start || cfg.BuildUIDEnd != tc.end {
			t.Errorf("range %q: %d-%d, %v", tc.value, cfg.BuildUIDStart, cfg.BuildUIDEnd, err)
		}
	}
	for _, value := range []string{"1", "0-1", "-1-2", "3-2", "1-65534", "65533-65535", "1-x", "2147483647-2147483648"} {
		if _, err := LoadConfig([]string{"--machine-credential-file=creds", "--build-uid-range=" + value}); err == nil {
			t.Errorf("accepted %q", value)
		}
	}
}

func TestRegistrationTaints(t *testing.T) {
	for _, tc := range []struct {
		name    string
		flags   []string
		want    []gateway.RunnerTaint
		invalid bool
	}{
		{name: "default"},
		{name: "empty", flags: []string{"--taints="}},
		{name: "multiple and repeated", flags: []string{
			"--taints=ebs.io/dedicated=gating:NoSchedule,pool:PreferNoSchedule", "--taints=pool=:NoExecute",
		}, want: []gateway.RunnerTaint{
			{Key: "ebs.io/dedicated", Value: "gating", Effect: "NoSchedule"},
			{Key: "pool", Effect: "PreferNoSchedule"}, {Key: "pool", Effect: "NoExecute"},
		}},
		{name: "duplicate key and effect", flags: []string{"--taints=pool=a:NoSchedule", "--taints=pool=b:NoSchedule"}, invalid: true},
		{name: "missing effect", flags: []string{"--taints=pool=gating"}, invalid: true},
		{name: "unknown effect", flags: []string{"--taints=pool:Other"}, invalid: true},
		{name: "empty key", flags: []string{"--taints=:NoSchedule"}, invalid: true},
		{name: "invalid prefix", flags: []string{"--taints=Bad_Domain/pool:NoSchedule"}, invalid: true},
		{name: "invalid value", flags: []string{"--taints=pool=two words:NoSchedule"}, invalid: true},
		{name: "long key", flags: []string{"--taints=" + strings.Repeat("a", 64) + ":NoSchedule"}, invalid: true},
		{name: "long value", flags: []string{"--taints=pool=" + strings.Repeat("a", 64) + ":NoSchedule"}, invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := LoadConfig(append([]string{"--machine-credential-file=/credential", "--name=runner-a"}, tc.flags...))
			if (err != nil) != tc.invalid {
				t.Fatalf("LoadConfig() error = %v", err)
			}
			if err == nil && !reflect.DeepEqual(cfg.Taints, tc.want) {
				t.Fatalf("taints = %v, want %v", cfg.Taints, tc.want)
			}
		})
	}
}

func TestCapabilityLabels(t *testing.T) {
	for _, tc := range []struct {
		name    string
		flags   []string
		want    map[string]string
		invalid bool
	}{
		{name: "default"},
		{name: "empty", flags: []string{"--labels="}, want: map[string]string{}},
		{name: "multiple and repeated", flags: []string{
			"--labels=ebs.io/runner-capability.kvm=true,ebs.io/runner-capability.network=internal",
			"--labels=ebs.io/runner-capability.empty=",
		}, want: map[string]string{"ebs.io/runner-capability.kvm": "true", "ebs.io/runner-capability.network": "internal", "ebs.io/runner-capability.empty": ""}},
		{name: "type reserved", flags: []string{"--labels=ebs.io/runner-type=vm"}, invalid: true},
		{name: "arch reserved", flags: []string{"--labels=ebs.io/runner-arch=aarch64"}, invalid: true},
		{name: "ops owned", flags: []string{"--labels=ebs.io/pool=community"}, invalid: true},
		{name: "duplicate", flags: []string{"--labels=ebs.io/runner-capability.kvm=true", "--labels=ebs.io/runner-capability.kvm=false"}, invalid: true},
		{name: "missing value separator", flags: []string{"--labels=ebs.io/runner-capability.kvm"}, invalid: true},
		{name: "empty capability", flags: []string{"--labels=ebs.io/runner-capability.=true"}, invalid: true},
		{name: "invalid value", flags: []string{"--labels=ebs.io/runner-capability.kvm=two words"}, invalid: true},
		{name: "long name", flags: []string{"--labels=ebs.io/runner-capability." + strings.Repeat("a", 46) + "=true"}, invalid: true},
		{name: "long value", flags: []string{"--labels=ebs.io/runner-capability.kvm=" + strings.Repeat("a", 64)}, invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := LoadConfig(append([]string{"--machine-credential-file=/credential", "--name=runner-a"}, tc.flags...))
			if (err != nil) != tc.invalid {
				t.Fatalf("LoadConfig() error = %v", err)
			}
			if err == nil && !reflect.DeepEqual(cfg.Labels, tc.want) {
				t.Fatalf("labels = %v, want %v", cfg.Labels, tc.want)
			}
		})
	}
}

func TestBusinessConfigFlagBindings(t *testing.T) {
	cfg, err := LoadConfig([]string{
		"--name=runner-test", "--machine-credential-file=/etc/ebs/credential.json",
		"--gateway=https://gateway.example", "--gateway-ca=/etc/ebs/gateway.crt", "--insecure-skip-verify",
		"--service-access-mode=external", "--artifact-manager-ca=/etc/ebs/artifact.crt",
		"--artifact-manager-insecure-skip-verify",
		"--log-chunk-size=1024", "--log-flush-interval=2s", "--log-spool-limit=4096",
		"--log-drain-timeout=12s", "--log-retry-max-backoff=8s",
		"--artifact-max-file-size=2048", "--artifact-max-job-size=8192", "--artifact-max-files=12",
		"--artifact-upload-concurrency=3", "--artifact-upload-timeout=3m",
		"--artifact-retry-max-backoff=15s", "--artifact-failed-retention=2h",
	})
	if err != nil {
		t.Fatal(err)
	}
	wantGateway := gateway.Config{
		URL:                   "https://gateway.example",
		CA:                    "/etc/ebs/gateway.crt",
		InsecureSkipVerify:    true,
		MachineCredentialFile: "/etc/ebs/credential.json",
	}
	if !reflect.DeepEqual(cfg.Gateway, wantGateway) {
		t.Fatalf("gateway config = %+v, want %+v", cfg.Gateway, wantGateway)
	}
	if cfg.ServiceAccessMode != "external" {
		t.Fatalf("service access mode = %q, want external", cfg.ServiceAccessMode)
	}
	wantArtifact := artifact.Config{
		CA:                 "/etc/ebs/artifact.crt",
		InsecureSkipVerify: true,
		Log: artifact.LogConfig{
			ChunkSize:       1024,
			FlushInterval:   2 * time.Second,
			SpoolLimit:      4096,
			DrainTimeout:    12 * time.Second,
			RetryMaxBackoff: 8 * time.Second,
		},
		Upload: artifact.UploadConfig{
			MaxFileSize:     2048,
			MaxJobSize:      8192,
			MaxFiles:        12,
			Concurrency:     3,
			Timeout:         3 * time.Minute,
			RetryMaxBackoff: 15 * time.Second,
			FailedRetention: 2 * time.Hour,
		},
	}
	if !reflect.DeepEqual(cfg.Artifact, wantArtifact) {
		t.Fatalf("artifact config = %+v, want %+v", cfg.Artifact, wantArtifact)
	}
}

func TestServiceAccessModeDefault(t *testing.T) {
	cfg, err := LoadConfig([]string{"--machine-credential-file=/credential", "--name=runner-a"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ServiceAccessMode != "internal" {
		t.Fatalf("service access mode = %q, want internal", cfg.ServiceAccessMode)
	}
}

func TestRuntimeArchMapsGoArch(t *testing.T) {
	got := runtimeArch()
	switch runtime.GOARCH {
	case "amd64":
		if got != "x86_64" {
			t.Fatalf("expected x86_64, got %s", got)
		}
	case "arm64":
		if got != "aarch64" {
			t.Fatalf("expected aarch64, got %s", got)
		}
	default:
		if got != runtime.GOARCH {
			t.Fatalf("expected %s, got %s", runtime.GOARCH, got)
		}
	}
}

func TestContainerRuntimeConfig(t *testing.T) {
	args := []string{"--machine-credential-file=/credential", "--name=runner-a"}
	cfg, err := LoadConfig(args)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Container.Runtime != "docker" || cfg.Container.Containerd.Namespace != "eulermaker" || cfg.Container.Containerd.Snapshotter != "overlayfs" {
		t.Fatalf("runtime defaults = %+v", cfg)
	}
	cfg, err = LoadConfig(append(args, "--container-runtime=containerd", "--containerd-address=/run/test.sock",
		"--containerd-namespace=builds", "--containerd-snapshotter=native"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Container.Runtime != "containerd" || cfg.Container.Containerd.Address != "/run/test.sock" ||
		cfg.Container.Containerd.Namespace != "builds" || cfg.Container.Containerd.Snapshotter != "native" {
		t.Fatalf("runtime config = %+v", cfg)
	}
}

func TestArtifactConfigDefaultsAndValidation(t *testing.T) {
	cfg, err := LoadConfig([]string{"--machine-credential-file=/credential", "--name=runner-a"})
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if cfg.Artifact.Upload.MaxFileSize != 25<<30 || cfg.Artifact.Upload.MaxJobSize != 100<<30 || cfg.Artifact.Upload.MaxFiles != 10000 || cfg.Artifact.Upload.Concurrency != 4 {
		t.Fatalf("unexpected artifact defaults: %#v", cfg)
	}
	if cfg.Artifact.Upload.FailedRetention != 24*time.Hour {
		t.Fatalf("failed retention = %s, want 24h", cfg.Artifact.Upload.FailedRetention)
	}
	if _, err := LoadConfig([]string{"--machine-credential-file=/credential", "--name=runner-a", "--artifact-upload-concurrency=0"}); err == nil {
		t.Fatal("expected invalid artifact concurrency")
	}
}

func TestLoadConfigRequiresMachineCredentialFile(t *testing.T) {
	_, err := LoadConfig([]string{"--machine-credential-file=", "--name=runner-a"})
	if err == nil {
		t.Fatalf("expected machine credential file error")
	}
}
