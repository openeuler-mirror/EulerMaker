package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"math"
	"math/rand"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"ebs-runner/pkg/artifact"
	containerruntime "ebs-runner/pkg/container"
	execution "ebs-runner/pkg/executor"
	"ebs-runner/pkg/gateway"
	"ebs-runner/pkg/options"
	"ebs-runner/pkg/service"
	"ebs-runner/pkg/signing"
)

// agentVersion is the Git commit injected at build time with -ldflags -X.
var agentVersion = "unknown"

type RunnerAPI interface {
	GetRunner(context.Context, string) (*gateway.RunnerResource, error)
	CreateRunner(context.Context, gateway.RunnerResource) error
	UpdateRunner(context.Context, gateway.RunnerResource) error
	PatchRunnerStatus(context.Context, string, gateway.RunnerStatus) error
	GetJob(context.Context, string, string) (*gateway.JobResource, error)
	UpdateJobStatus(context.Context, gateway.JobResource, gateway.JobStatus) (*gateway.JobResource, error)
	ListAssignedJobs(context.Context, string) (*gateway.JobList, error)
	WatchAssignedJobs(context.Context, string, string) (<-chan gateway.WatchEvent, <-chan error)
}

type Agent struct {
	cfg            options.Config
	client         RunnerAPI
	endpointClient *gateway.Client
	serviceRoutes  *service.Routes
	tokens         *gateway.TokenProvider
	executor       execution.Executor
	containers     containerruntime.ManagedRuntime
	logFactory     *artifact.LogFactory
	artifacts      *artifact.Processor
	cleanup        *artifact.CleanupManager
	instanceID     string
	buildUIDs      *buildUIDPool

	mu         sync.Mutex
	executions map[string]*jobExecution
	cleaning   map[localJobKey]bool
	lastRV     string
}

func NewAgent(cfg options.Config) (*Agent, error) {
	httpClient, err := cfg.Gateway.HTTPClient()
	if err != nil {
		return nil, err
	}
	credential, err := gateway.LoadMachineCredential(cfg.Gateway.MachineCredentialFile)
	if err != nil {
		return nil, err
	}
	tokens, err := gateway.NewTokenProvider(cfg.Gateway.URL, cfg.Name, credential, httpClient)
	if err != nil {
		return nil, err
	}
	client, err := gateway.NewClient(cfg.Gateway.URL, tokens, httpClient)
	if err != nil {
		return nil, err
	}
	artifactHTTPClient, err := cfg.Artifact.HTTPClient()
	if err != nil {
		return nil, err
	}
	serviceRoutes := service.NewRoutes(cfg.ServiceAccessMode, tokens, artifactHTTPClient)
	signer := signing.New(tokens, artifactHTTPClient)
	logFactory := &artifact.LogFactory{
		Remote:          serviceRoutes,
		RootDir:         cfg.RootDir,
		ChunkSize:       cfg.Artifact.Log.ChunkSize,
		FlushInterval:   cfg.Artifact.Log.FlushInterval,
		SpoolLimit:      cfg.Artifact.Log.SpoolLimit,
		RetryMaxBackoff: cfg.Artifact.Log.RetryMaxBackoff,
	}
	artifactProcessor := &artifact.Processor{
		Remote: serviceRoutes, RootDir: cfg.RootDir,
		MaxFileSize: cfg.Artifact.Upload.MaxFileSize, MaxJobSize: cfg.Artifact.Upload.MaxJobSize,
		MaxFiles: cfg.Artifact.Upload.MaxFiles, Concurrency: cfg.Artifact.Upload.Concurrency,
		RetryMaxBackoff: cfg.Artifact.Upload.RetryMaxBackoff,
	}
	cleanupManager := &artifact.CleanupManager{RootDir: cfg.RootDir, FailedRetention: cfg.Artifact.Upload.FailedRetention}
	var containers containerruntime.ManagedRuntime
	if cfg.Type == "ct" {
		if cfg.Container.Runtime == "containerd" {
			containers, err = containerruntime.NewContainerd(cfg.Container.Containerd.Address, cfg.Container.Containerd.Namespace,
				cfg.Container.Containerd.Snapshotter, cfg.RootDir)
		} else {
			containers, err = containerruntime.NewDocker()
		}
		if err != nil {
			return nil, err
		}
		containers = containerruntime.WithMemory(containers, cfg.RootDir)
	}
	agent := &Agent{
		cfg:            cfg,
		client:         client,
		endpointClient: client,
		serviceRoutes:  serviceRoutes,
		tokens:         tokens,
		containers:     containers,
		logFactory:     logFactory,
		artifacts:      artifactProcessor,
		cleanup:        cleanupManager,
	}
	agent.executor = &execution.Manager{
		RunnerType: cfg.Type,
		Executors: map[string]execution.Executor{
			"ct": &execution.CTExecutor{
				Runtime:         containers,
				WorkDir:         workDir(cfg.RootDir),
				ResultRoot:      resultRoot(cfg.RootDir),
				RunnerName:      cfg.Name,
				Scripts:         execution.NewScriptCache(client),
				LogFactory:      logFactory,
				ResolvePayload:  serviceRoutes.ResolvePayload,
				ReserveBuildUID: agent.reserveBuildUID,
				LogDrainTimeout: cfg.Artifact.Log.DrainTimeout,
				RecordCompletion: func(job gateway.JobResource, executionErr error) error {
					return recordExecution(cfg.RootDir, job, executionErr, true)
				},
				StartSigning: func(ctx context.Context, job gateway.JobResource) (*signing.Session, error) {
					target, err := serviceRoutes.SigningURL(job)
					if err != nil {
						return nil, err
					}
					return signer.Start(ctx, cfg.RootDir, target)
				},
			},
		},
	}
	return agent, nil
}

func (a *Agent) Close() error {
	if a.containers != nil {
		return a.containers.Close()
	}
	return nil
}

func (a *Agent) Run(ctx context.Context) error {
	if err := os.MkdirAll(workDir(a.cfg.RootDir), 0o755); err != nil {
		return fmt.Errorf("create work dir: %w", err)
	}
	if err := os.MkdirAll(resultRoot(a.cfg.RootDir), 0o755); err != nil {
		return fmt.Errorf("create result root: %w", err)
	}
	instanceID, err := loadOrCreateRunnerInstanceID(a.cfg.RootDir)
	if err != nil {
		return fmt.Errorf("initialize runner instance ID: %w", err)
	}
	a.instanceID = instanceID
	a.buildUIDs, err = loadBuildUIDPool(a.cfg, instanceID)
	if err != nil {
		return fmt.Errorf("initialize build UID pool: %w", err)
	}
	if a.buildUIDs != nil {
		a.cleanup.OnCleaned = a.releaseCleanedBuildUID
	}
	if err := a.waitForInitialToken(ctx); err != nil {
		return err
	}
	if err := a.waitForInitialEndpoints(ctx); err != nil {
		return err
	}

	if err := a.register(ctx); err != nil {
		return err
	}
	if err := a.recoverContainers(ctx); err != nil {
		return fmt.Errorf("recover managed Job containers: %w", err)
	}
	if err := signing.Cleanup(a.cfg.RootDir); err != nil {
		return fmt.Errorf("clean recovered signing sockets: %w", err)
	}

	go a.watchLoop(ctx)
	go a.refreshEndpointsLoop(ctx)
	go a.cleanup.Run(ctx)
	go a.sweepJobDataLoop(ctx)
	go a.recoverAssignedJobsLoop(ctx)
	if err := a.patchRunnerPhase(ctx, "Online"); err != nil {
		log.Printf("update online status failed: %v", err)
	}
	go a.heartbeatLoop(ctx)

	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := a.patchRunnerPhase(shutdownCtx, "Offline"); err != nil {
		log.Printf("update offline status failed: %v", err)
	}
	return nil
}

func (a *Agent) refreshEndpoints(ctx context.Context) error {
	readCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	endpoints, err := a.endpointClient.GetServiceEndpoints(readCtx)
	if err != nil {
		return err
	}
	return a.serviceRoutes.Update(endpoints)
}

func (a *Agent) waitForInitialEndpoints(ctx context.Context) error {
	backoff := 5 * time.Second
	for {
		if err := a.refreshEndpoints(ctx); err == nil {
			return nil
		} else {
			log.Printf("load service endpoints failed; retrying in %s: %v", backoff, err)
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		if backoff < 5*time.Minute {
			backoff *= 2
			if backoff > 5*time.Minute {
				backoff = 5 * time.Minute
			}
		}
	}
}

func (a *Agent) refreshEndpointsLoop(ctx context.Context) {
	interval := func() time.Duration { return time.Duration(570+rand.Intn(61)) * time.Second }
	delay := interval()
	backoff := 5 * time.Second
	for {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		if err := a.refreshEndpoints(ctx); err != nil {
			log.Printf("refresh service endpoints failed: %v", err)
			delay = backoff
			if backoff < 5*time.Minute {
				backoff *= 2
			}
		} else {
			backoff = 5 * time.Second
			delay = interval()
		}
	}
}

func (a *Agent) waitForInitialToken(ctx context.Context) error {
	backoff := time.Second
	for {
		if _, err := a.tokens.Token(ctx); err == nil {
			return nil
		} else {
			wait := backoff
			var statusErr gateway.StatusError
			if errors.As(err, &statusErr) {
				switch statusErr.Code {
				case 400, 401:
					wait = 30 * time.Second
				case 429:
					if statusErr.RetryAfter > wait {
						wait = statusErr.RetryAfter
					}
				}
			}
			log.Printf("obtain runner token failed; retrying in %s: %v", wait, err)
			timer := time.NewTimer(wait)
			select {
			case <-timer.C:
			case <-ctx.Done():
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				return ctx.Err()
			}
			if backoff < 30*time.Second {
				backoff *= 2
				if backoff > 30*time.Second {
					backoff = 30 * time.Second
				}
			}
		}
	}
}

func (a *Agent) register(ctx context.Context) error {
	desired := a.runnerObject("")
	existing, err := a.client.GetRunner(ctx, a.cfg.Name)
	if err == nil {
		return a.updateExistingRunner(ctx, existing)
	}
	var statusErr gateway.StatusError
	if !errors.As(err, &statusErr) || statusErr.Code != 404 {
		return fmt.Errorf("get runner: %w", err)
	}
	if err := a.client.CreateRunner(ctx, desired); err == nil {
		return nil
	} else if !errors.As(err, &statusErr) || statusErr.Code != 409 {
		return fmt.Errorf("create runner: %w", err)
	}

	existing, err = a.client.GetRunner(ctx, a.cfg.Name)
	if err != nil {
		return fmt.Errorf("get runner after create conflict: %w", err)
	}
	return a.updateExistingRunner(ctx, existing)
}

func (a *Agent) updateExistingRunner(ctx context.Context, existing *gateway.RunnerResource) error {
	if existing.Spec.InstanceID != a.instanceID {
		return fmt.Errorf("runner %q is registered by a different instance", a.cfg.Name)
	}
	desired := *existing
	desired.TypeMeta = gateway.TypeMeta{APIVersion: "ebs/v1", Kind: "Runner"}
	desired.Spec.InstanceID = a.instanceID
	desired.Spec.Type = a.cfg.Type
	desired.Spec.Arch = a.cfg.Arch
	if err := a.client.UpdateRunner(ctx, desired); err != nil {
		return fmt.Errorf("update runner: %w", err)
	}
	return nil
}

func (a *Agent) runnerObject(resourceVersion string) gateway.RunnerResource {
	labels := map[string]string{
		"ebs.io/runner-type": a.cfg.Type,
		"ebs.io/runner-arch": a.cfg.Arch,
	}
	maps.Copy(labels, a.cfg.Labels)
	return gateway.RunnerResource{
		TypeMeta: gateway.TypeMeta{APIVersion: "ebs/v1", Kind: "Runner"},
		Metadata: gateway.ObjectMeta{
			Name:            a.cfg.Name,
			ResourceVersion: resourceVersion,
			Labels:          labels,
		},
		Spec: gateway.RunnerSpec{
			InstanceID: a.instanceID,
			Type:       a.cfg.Type,
			Arch:       a.cfg.Arch,
			Taints:     append([]gateway.RunnerTaint(nil), a.cfg.Taints...),
		},
	}
}

func (a *Agent) heartbeatLoop(ctx context.Context) {
	ticker := time.NewTicker(a.cfg.HeartbeatInterval)
	defer ticker.Stop()

	a.sendHeartbeat(ctx)
	for {
		select {
		case <-ticker.C:
			a.sendHeartbeat(ctx)
		case <-ctx.Done():
			return
		}
	}
}

func (a *Agent) sendHeartbeat(ctx context.Context) {
	if err := a.client.PatchRunnerStatus(ctx, a.cfg.Name, a.currentStatus()); err != nil {
		log.Printf("heartbeat failed: %v", err)
	}
}

func (a *Agent) patchRunnerPhase(ctx context.Context, phase string) error {
	status := a.currentStatus()
	status.Phase = phase
	return a.client.PatchRunnerStatus(ctx, a.cfg.Name, status)
}

func (a *Agent) currentStatus() gateway.RunnerStatus {
	a.mu.Lock()
	activeJobs := int32(len(a.executions))
	a.mu.Unlock()
	now := time.Now().UTC()
	capacity, allocatable := nodeResources(workDir(a.cfg.RootDir))
	return gateway.RunnerStatus{
		ActiveJobs:  activeJobs,
		Phase:       "Online",
		Capacity:    capacity,
		Allocatable: allocatable,
		Addresses:   runnerAddresses(a.cfg.Name),
		Info: gateway.RunnerInfo{
			OS:            runtime.GOOS,
			Arch:          a.cfg.Arch,
			AgentVersion:  agentVersion,
			KernelVersion: kernelVersion(),
		},
		Heartbeat: &now,
	}
}

func (a *Agent) watchLoop(ctx context.Context) {
	backoff := time.Second
	for {
		if ctx.Err() != nil {
			return
		}
		startedAt := time.Now()
		err := a.watchOnce(ctx)
		if errors.Is(err, context.Canceled) {
			return
		}
		watchDuration := time.Since(startedAt)
		if watchDuration >= 30*time.Second {
			backoff = time.Second
		}
		wait := time.Duration(0)
		if err != nil {
			wait = backoff
			log.Printf("watch jobs failed: %v", err)
			var statusErr gateway.StatusError
			if errors.As(err, &statusErr) {
				if statusErr.Code == 410 {
					a.resetLastResourceVersion()
					backoff = time.Second
					continue
				}
				if statusErr.Code == 429 && statusErr.RetryAfter > wait {
					wait = statusErr.RetryAfter
				}
			}
		} else {
			backoff = time.Second
			if watchDuration < time.Second {
				wait = backoff
			}
		}

		if wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-timer.C:
			case <-ctx.Done():
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				return
			}
		}
		if err != nil && watchDuration < 30*time.Second && backoff < 30*time.Second {
			backoff *= 2
			if backoff > 30*time.Second {
				backoff = 30 * time.Second
			}
		}
	}
}

func (a *Agent) watchOnce(ctx context.Context) error {
	watchCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer a.resetLastResourceVersion()
	if a.lastResourceVersion() == "" {
		list, err := a.client.ListAssignedJobs(ctx, a.cfg.Name)
		if err != nil {
			return err
		}
		for _, job := range list.Items {
			a.handleEvent(ctx, gateway.WatchEvent{Type: "ADDED", Object: job})
		}
		a.reconcileExecutions(ctx)
		a.setLastResourceVersion(list.Metadata.ResourceVersion)
	}
	events, errs := a.client.WatchAssignedJobs(watchCtx, a.cfg.Name, a.lastResourceVersion())
	for {
		select {
		case event, ok := <-events:
			if !ok {
				if errs == nil {
					return nil
				}
				if err := <-errs; err != nil {
					return err
				}
				return nil
			}
			a.setLastResourceVersion(event.Object.Metadata.ResourceVersion)
			if event.Type != "BOOKMARK" {
				a.handleEvent(ctx, event)
			}
		case err, ok := <-errs:
			if ok && err != nil {
				return err
			}
			if !ok {
				errs = nil
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

const assignedJobScanInterval = 30 * time.Second

// A failed start or status write may not produce another Watch event. This
// scan shares execution registration with Watch but never advances its cursor.
func (a *Agent) recoverAssignedJobsLoop(ctx context.Context) {
	ticker := time.NewTicker(assignedJobScanInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			listCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			list, err := a.client.ListAssignedJobs(listCtx, a.cfg.Name)
			cancel()
			if err != nil {
				log.Printf("list assigned Jobs for recovery: %v", err)
				continue
			}
			if list == nil {
				continue
			}
			for _, job := range list.Items {
				if ctx.Err() != nil {
					return
				}
				a.handleAssignedJob(ctx, job)
			}
		}
	}
}

func (a *Agent) handleEvent(ctx context.Context, event gateway.WatchEvent) {
	job := event.Object
	if event.Type == "DELETED" || terminalJob(job.Status.Phase) {
		a.cancelExecution(job.Metadata.UID)
		return
	}
	a.handleAssignedJob(ctx, job)
}

func (a *Agent) handleAssignedJob(ctx context.Context, job gateway.JobResource) {
	if job.Status.Runner != a.cfg.Name || job.Status.Phase != "Running" || job.Metadata.DeletionTimestamp != nil {
		return
	}
	execCtx, key, ok := a.registerExecution(ctx, job)
	if !ok {
		return
	}
	go func() {
		current, err := a.client.GetJob(execCtx, job.Metadata.Namespace, job.Metadata.Name)
		if err != nil || current == nil || current.Metadata.UID != job.Metadata.UID || current.Metadata.DeletionTimestamp != nil || current.Status.Phase != "Running" || current.Status.Runner != a.cfg.Name || execCtx.Err() != nil {
			if err != nil {
				log.Printf("verify assigned job %s: %v", key, err)
			}
			a.finishJob(key)
			return
		}
		if lease, ok := a.buildUIDs.lookup(localJobKey{current.Metadata.Namespace, current.Metadata.Name}); ok {
			if lease.JobUID != current.Metadata.UID {
				log.Printf("cannot reuse Job directory %s/%s: previous build UID %d still reserved", lease.Project, lease.JobName, lease.UID)
				a.finishJob(key)
				return
			}
			if err := a.removeBuildContainers(execCtx, lease); err != nil {
				log.Printf("cannot resume Job %s with build UID %d: %v", key, lease.UID, err)
				a.finishJob(key)
				return
			}
		}
		if a.serviceRoutes != nil {
			if err := a.serviceRoutes.Pin(execCtx, *current); err != nil {
				a.finishJob(key)
				return
			}
		}
		record, err := loadCompletion(a.cfg.RootDir, *current)
		if err != nil {
			log.Printf("load Job completion %s: %v", key, err)
			a.finishJob(key)
			return
		}
		if record != nil {
			a.resumeCompletion(execCtx, key, *current, record)
		} else if current.Status.Stage == "PostRun" {
			a.resumePostRun(execCtx, key, *current)
		} else {
			a.runJob(execCtx, key, *current)
		}
	}()
}

func jobTimeoutDuration(seconds int64) time.Duration {
	// Avoid wrapping a long timeout into an immediate deadline when converting to nanoseconds.
	if seconds > math.MaxInt64/int64(time.Second) {
		return time.Duration(math.MaxInt64)
	}
	return time.Duration(seconds) * time.Second
}

func (a *Agent) runJob(parent context.Context, key string, job gateway.JobResource) {
	defer a.finishJob(key)

	now := time.Now().UTC()
	status := job.Status
	status.Stage = "Running"
	status.StartTime = &now
	if err := a.writeJobStatus(parent, &job, status); err != nil {
		log.Printf("update job running status failed: %v", err)
		return
	}

	execCtx := parent
	var cancel context.CancelFunc
	if job.Spec.TimeoutSeconds > 0 {
		execCtx, cancel = context.WithTimeout(parent, jobTimeoutDuration(job.Spec.TimeoutSeconds))
		defer cancel()
	}
	resultRoot, executionErr := a.executor.Execute(execCtx, job)
	if parent.Err() != nil {
		// Execute does not return on cancellation until the container is stopped.
		a.cleanupJobWork(job)
		return
	}
	// Keep the execution registered until recovery can distinguish a finished
	// script from an assignment that never started.
	for {
		err := recordExecution(a.cfg.RootDir, job, executionErr, a.logFactory != nil)
		if err == nil {
			break
		}
		log.Printf("persist Job completion failed: %v", err)
		select {
		case <-parent.Done():
			return
		case <-time.After(assignedJobScanInterval):
		}
	}
	record, err := loadCompletion(a.cfg.RootDir, job)
	if err != nil {
		log.Printf("read Job completion failed: %v", err)
		return
	}
	status = record.Status
	executionErr = nil
	if status.Message != "" {
		executionErr = errors.New(status.Message)
	}
	if err := a.writeCompletionStatus(parent, &job, status); err != nil {
		log.Printf("update job post-run status failed: %v", err)
		return
	}
	a.cleanupJobWork(job)
	a.finalizeArtifacts(parent, job, status, resultRoot, executionErr)
	a.sendHeartbeat(parent)
}

// readJobResult leaves an absent result unknown; an exit code does not prove an install-check verdict.
func readJobResult(path string) (*gateway.JobResult, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read job-result.json: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() > 1<<20 {
		return nil, errors.New("job result is not a regular file of at most 1 MiB")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read job-result.json: %w", err)
	}
	var result gateway.JobResult
	if err := json.Unmarshal(data, &result); err != nil {
		return nil, fmt.Errorf("decode job-result.json: %w", err)
	}
	switch result.Status {
	case "Succeeded", "BuildFailed", "InstallFailed":
	default:
		return nil, fmt.Errorf("invalid job result status %q", result.Status)
	}
	if result.Status != "InstallFailed" && len(result.MissingDeps) > 0 {
		return nil, errors.New("job result missingDeps requires InstallFailed")
	}
	return &result, nil
}

func (a *Agent) resumePostRun(parent context.Context, key string, job gateway.JobResource) {
	defer a.finishJob(key)
	a.cleanupJobWork(job)
	resultDir := filepath.Join(resultRoot(a.cfg.RootDir), job.Metadata.Namespace, job.Metadata.Name)
	var executionErr error
	if job.Status.Message != "" {
		executionErr = errors.New(job.Status.Message)
	}
	a.finalizeArtifacts(parent, job, job.Status, resultDir, executionErr)
	a.sendHeartbeat(parent)
}

func (a *Agent) cleanupJobWork(job gateway.JobResource) {
	if err := artifact.ValidateJobIdentity(job); err != nil {
		log.Printf("skip Job work cleanup: %v", err)
		return
	}
	path := filepath.Join(workDir(a.cfg.RootDir), job.Metadata.Namespace, job.Metadata.Name)
	if err := os.RemoveAll(path); err != nil {
		log.Printf("clean Job work directory %s: %v", path, err)
	}
}

func (a *Agent) finalizeArtifacts(parent context.Context, job gateway.JobResource, status gateway.JobStatus, resultDir string, executionErr error) {
	artifactCtx, cancelArtifacts := context.WithTimeout(parent, a.cfg.Artifact.Upload.Timeout)
	var artifactErr error
	if a.logFactory != nil {
		artifactErr = a.completeLog(artifactCtx, job)
	}
	if artifactErr == nil {
		_, artifactErr = a.artifacts.Finalize(artifactCtx, job, resultDir, executionErr == nil)
	}
	cancelArtifacts()
	if parent.Err() != nil {
		return
	}
	end := time.Now().UTC()
	status.EndTime = &end
	if artifactErr != nil {
		status.Phase = "Failed"
		if executionErr != nil {
			status.Message = executionErr.Error() + "; artifact upload: " + artifactErr.Error()
		} else {
			status.Message = "artifact upload: " + artifactErr.Error()
		}
	} else {
		if executionErr != nil {
			status.Phase = "Failed"
			status.Message = executionErr.Error()
		} else {
			status.Phase = "Succeeded"
			status.Stage = "PostRun"
			status.Message = ""
		}
	}
	record := completionRecord{Version: 1, UID: job.Metadata.UID, Runner: job.Status.Runner, Status: status, FinishedAt: end, UploadFailed: artifactErr != nil}
	if previous, err := loadCompletion(a.cfg.RootDir, job); err != nil {
		log.Printf("read Job completion before final status: %v", err)
		return
	} else if previous != nil {
		record.FinishedAt = previous.FinishedAt
	}
	if err := saveCompletion(a.cfg.RootDir, job, record); err != nil {
		log.Printf("persist final Job status failed: %v", err)
		return
	}
	if updateErr := a.writeCompletionStatus(parent, &job, status); updateErr != nil {
		log.Printf("update job final status failed: %v", updateErr)
	} else {
		a.cleanCompletion(job, artifactErr != nil)
	}
}

func (a *Agent) finishJob(key string) {
	a.mu.Lock()
	execution := a.executions[key]
	delete(a.executions, key)
	a.mu.Unlock()
	if execution != nil {
		cancelled := execution.ctx.Err() != nil
		if a.serviceRoutes != nil {
			a.serviceRoutes.Release(execution.job)
		}
		execution.cancel()
		if cancelled {
			// Execute/Finalize and their upload workers have returned before this deferred cleanup.
			a.cleanupInactiveJob(context.Background(), execution.job.Metadata.Namespace, execution.job.Metadata.Name)
		}
	}
}

func (a *Agent) lastResourceVersion() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.lastRV
}

func (a *Agent) setLastResourceVersion(rv string) {
	if rv == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.lastRV = rv
}

func (a *Agent) resetLastResourceVersion() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.lastRV = ""
}

func jobKey(job gateway.JobResource) string {
	if job.Metadata.Namespace == "" {
		return job.Metadata.Name
	}
	return job.Metadata.Namespace + "/" + job.Metadata.Name
}

func workDir(rootDir string) string {
	return filepath.Join(rootDir, "work")
}

func resultRoot(rootDir string) string {
	return filepath.Join(rootDir, "results")
}

func runnerAddresses(hostname string) []gateway.RunnerAddress {
	addresses := []gateway.RunnerAddress{{Type: "Hostname", Address: hostname}}
	if ip := firstNonLoopbackIP(); ip != "" {
		addresses = append(addresses, gateway.RunnerAddress{Type: "InternalIP", Address: ip})
	}
	return addresses
}

func nodeResources(path string) (map[string]string, map[string]string) {
	capacity := map[string]string{
		"cpu": strconv.Itoa(runtime.NumCPU()),
	}
	allocatable := map[string]string{
		"cpu": strconv.Itoa(runtime.NumCPU()),
	}
	if memory := totalMemory(); memory != "" {
		capacity["memory"] = memory
		allocatable["memory"] = memory
	}
	if storageCapacity, storageAllocatable := ephemeralStorage(path); storageCapacity != "" {
		capacity["ephemeral-storage"] = storageCapacity
		allocatable["ephemeral-storage"] = storageAllocatable
	}
	return capacity, allocatable
}

func totalMemory() string {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return ""
	}
	return memoryQuantityFromMeminfo(string(data))
}

func memoryQuantityFromMeminfo(data string) string {
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "MemTotal:" {
			kib, err := strconv.ParseUint(fields[1], 10, 64)
			if err != nil {
				return ""
			}
			return fmt.Sprintf("%dMi", kib/1024)
		}
	}
	return ""
}

func ephemeralStorage(path string) (string, string) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return "", ""
	}
	capacity := bytesToGiQuantity(stat.Blocks * uint64(stat.Bsize))
	allocatable := bytesToGiQuantity(stat.Bavail * uint64(stat.Bsize))
	return capacity, allocatable
}

func bytesToGiQuantity(bytes uint64) string {
	return fmt.Sprintf("%dGi", bytes/(1024*1024*1024))
}

func firstNonLoopbackIP() string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			var ip net.IP
			switch v := addr.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			if ip == nil || ip.IsLoopback() {
				continue
			}
			ip = ip.To4()
			if ip == nil {
				continue
			}
			return ip.String()
		}
	}
	return ""
}

func kernelVersion() string {
	data, err := os.ReadFile("/proc/sys/kernel/osrelease")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}
