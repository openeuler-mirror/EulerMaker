package container

import (
	"context"
	"io"
	"time"

	"github.com/containerd/errdefs"
)

type Spec struct {
	CPUShares      int64
	CPUQuota       int64
	CPUPeriod      uint64
	MemoryLimit    int64
	Name           string
	Image          string
	Privileged     bool
	NetworkMode    string
	WorkingDir     string
	Env            map[string]string
	Mounts         map[string]string
	ReadOnlyMounts map[string]bool
	Labels         map[string]string
	Entrypoint     string
	Command        []string
	Args           []string
}

type Runtime interface {
	ImageExists(ctx context.Context, image string) (bool, error)
	Pull(ctx context.Context, image string) error
	Remove(ctx context.Context, name string) error
	Create(ctx context.Context, spec Spec) (string, error)
	Start(ctx context.Context, id string) error
	Logs(ctx context.Context, id string, output io.Writer) error
	Wait(ctx context.Context, id string) (int, error)
	Stop(ctx context.Context, id string, gracePeriod time.Duration) error
	Kill(ctx context.Context, id string) error
}

// ManagedRuntime also discovers durable containers during Runner recovery.
type ManagedRuntime interface {
	Runtime
	List(ctx context.Context, labels map[string]string) ([]string, error)
	Labels(ctx context.Context, id string) (map[string]string, error)
	Close() error
}

// Only cleanup operations can treat a missing container as the desired state.
func ignoreContainerNotFound(err error) error {
	if errdefs.IsNotFound(err) {
		return nil
	}
	return err
}
