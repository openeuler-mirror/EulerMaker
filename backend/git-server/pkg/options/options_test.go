package options

import (
	"testing"

	"k8s.io/klog/v2"
)

func TestLoggingOptions(t *testing.T) {
	state := klog.CaptureState()
	t.Cleanup(state.Restore)
	if _, err := Parse([]string{"--v=2", "--logtostderr=true"}); err != nil {
		t.Fatal(err)
	}
	if !klog.V(2).Enabled() || klog.V(3).Enabled() {
		t.Fatal("klog verbosity was not configured")
	}
	if _, err := Parse([]string{"--v=invalid"}); err == nil {
		t.Fatal("invalid klog verbosity accepted")
	}
}

func TestDataDirOptions(t *testing.T) {
	for _, dataDir := range []string{"", "/tmp/git-repositories"} {
		var args []string
		want := "/var/lib/ebs-git"
		if dataDir != "" {
			args = []string{"--data-dir=" + dataDir}
			want = dataDir
		}
		got, err := Parse(args)
		if err != nil || got.DataDir != want {
			t.Fatalf("Parse(%v) dataDir = %q, error = %v; want %q", args, got.DataDir, err, want)
		}
	}
}

func TestSmartHTTPOptions(t *testing.T) {
	defaults, err := Parse(nil)
	if err != nil || defaults.CloneWorkers != 100 {
		t.Fatalf("defaults = %#v, %v", defaults, err)
	}
	configured, err := Parse([]string{"--clone-workers=8"})
	if err != nil || configured.CloneWorkers != 8 {
		t.Fatalf("configured = %#v, %v", configured, err)
	}
	for _, args := range [][]string{
		{"--clone-workers=0"},
	} {
		if _, err := Parse(args); err == nil {
			t.Fatalf("invalid configuration accepted: %v", args)
		}
	}
}
