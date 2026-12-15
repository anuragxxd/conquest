// Package controller implements the business logic orchestration layer.
package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/anuragxxd/conquest/internal/adapter"
	"github.com/anuragxxd/conquest/internal/backend"
	"github.com/anuragxxd/conquest/internal/domain"
	"github.com/anuragxxd/conquest/internal/objstore"
	"github.com/anuragxxd/conquest/internal/repository"
	"github.com/anuragxxd/conquest/internal/storage"
)

// ---------------------------------------------------------------------------
// Controller-level types (no dependency on api/wes or api/tes)
// ---------------------------------------------------------------------------

// RunRequest is the controller's view of a parsed WES submission.
type RunRequest struct {
	WorkflowType             string            `json:"workflow_type"`
	WorkflowTypeVersion      string            `json:"workflow_type_version"`
	WorkflowURL              string            `json:"workflow_url"`
	WorkflowParams           json.RawMessage   `json:"workflow_params,omitempty"`
	WorkflowEngine           string            `json:"workflow_engine,omitempty"`
	WorkflowEngineVersion    string            `json:"workflow_engine_version,omitempty"`
	WorkflowEngineParameters json.RawMessage   `json:"workflow_engine_parameters,omitempty"`
	Tags                     map[string]string `json:"tags,omitempty"`
}

// RunLog is the controller's assembled run response.
type RunLog struct {
	Run         *domain.Run
	TaskLogsURL string
	Outputs     json.RawMessage
}

// RunListResult holds a page of runs.
type RunListResult struct {
	Runs      []*domain.Run
	NextToken string
}

// TaskListResult holds a page of tasks.
type TaskListResult struct {
	Tasks     []*domain.Task
	NextToken string
}

// StateCounts maps states to counts.
type StateCounts map[domain.State]int

// ---------------------------------------------------------------------------
// RunController
// ---------------------------------------------------------------------------

// RunController handles WES run lifecycle operations.
type RunController struct {
	runs        repository.RunStore
	tasks       repository.TaskStore
	events      repository.EventStore
	layout      storage.Layout
	adapters    *adapter.Registry
	runBackend  backend.RunBackend  // nil if no runner backend configured
	taskBackend backend.TaskBackend // nil if no task backend configured
	artifacts   objstore.Client
	// maxOutputFiles caps the files listed as outputs of Nextflow and
	// Snakemake runs; 0 disables the listing.
	maxOutputFiles int
	outputSigner   objstore.Presigner
	outputExpiry   time.Duration
	log            *slog.Logger
}

// DefaultRunOutputsMaxFiles is the default cap on the files listed as
// outputs of a Nextflow or Snakemake run.
const DefaultRunOutputsMaxFiles = 1000

// OutputListing is the outputs object of Nextflow and Snakemake runs: the
// files under the run's output prefix.
type OutputListing struct {
	// Files are sorted by path (byte order). For a truncated listing,
	// they are the first files in that order.
	Files []OutputFile `json:"files"`
	// Truncated is true if the run has more files than the cap.
	Truncated bool `json:"truncated"`
}

// OutputFile is one file of an OutputListing.
type OutputFile struct {
	// Path is relative to the run's output prefix, with "/" separators.
	Path string `json:"path"`
	// URL is the S3 URI with the object key percent-encoded.
	URL string `json:"url"`
	// DownloadURL is a temporary GET URL, when enabled and available.
	DownloadURL string `json:"download_url,omitempty"`
	// Size is in bytes.
	Size int64 `json:"size"`
}

// NewRunController creates a RunController.
func NewRunController(
	runs repository.RunStore,
	tasks repository.TaskStore,
	events repository.EventStore,
	layout storage.Layout,
	adapters *adapter.Registry,
	log *slog.Logger,
) *RunController {
	return &RunController{
		runs:           runs,
		tasks:          tasks,
		events:         events,
		layout:         layout,
		adapters:       adapters,
		maxOutputFiles: DefaultRunOutputsMaxFiles,
		log:            log,
	}
}

// SetRunOutputsMaxFiles sets the cap on the files listed as outputs of
// Nextflow and Snakemake runs; 0 disables the listing.
func (c *RunController) SetRunOutputsMaxFiles(n int) {
	c.maxOutputFiles = n
}

// SetOutputPresigner enables temporary downloads of managed workflow outputs.
func (c *RunController) SetOutputPresigner(signer objstore.Presigner, expiry time.Duration) {
	c.outputSigner = signer
	c.outputExpiry = expiry
}

// SetRunBackend configures the run-level execution backend.
func (c *RunController) SetRunBackend(be backend.RunBackend) {
	c.runBackend = be
}

// SetTaskBackend configures the task-level execution backend.
func (c *RunController) SetTaskBackend(be backend.TaskBackend) {
	c.taskBackend = be
}

// SetArtifactStore configures the optional artifact store used to read
// persisted run-level artifacts such as workflow outputs.
func (c *RunController) SetArtifactStore(store objstore.Client) {
	c.artifacts = store
}

// Layout returns the storage layout used by this controller.
func (c *RunController) Layout() storage.Layout {
	return c.layout
}

// SupportedEngines returns the capabilities of the configured run adapters.
func (c *RunController) SupportedEngines() []adapter.EngineInfo {
	return c.adapters.Engines()
}

// SubmitRun validates and persists a new workflow run.
func (c *RunController) SubmitRun(ctx context.Context, req *RunRequest) (*domain.Run, error) {
	if req.WorkflowType == "" {
		return nil, &adapter.ValidationError{Field: "workflow_type", Msg: "required"}
	}
	if req.WorkflowTypeVersion == "" {
		return nil, &adapter.ValidationError{Field: "workflow_type_version", Msg: "required"}
	}
	if req.WorkflowURL == "" {
		return nil, &adapter.ValidationError{Field: "workflow_url", Msg: "required"}
	}
	if c.adapters == nil {
		return nil, fmt.Errorf("no engine adapters configured")
	}

	engine := adapter.InferEngine(req.WorkflowType, req.WorkflowEngine)
	runAdapter, ok := c.adapters.Get(engine)
	if !ok {
		return nil, &adapter.ValidationError{Field: "workflow_engine", Msg: fmt.Sprintf("unsupported engine %q", engine)}
	}

	runID := domain.NewID()
	prepared, err := runAdapter.PrepareRun(runID, adapter.SubmissionRequest{
		WorkflowType:             req.WorkflowType,
		WorkflowTypeVersion:      req.WorkflowTypeVersion,
		WorkflowURL:              req.WorkflowURL,
		WorkflowParams:           req.WorkflowParams,
		WorkflowEngine:           engine,
		WorkflowEngineVersion:    req.WorkflowEngineVersion,
		WorkflowEngineParameters: req.WorkflowEngineParameters,
		Tags:                     req.Tags,
	}, c.layout)
	if err != nil {
		return nil, err
	}

	run := domain.NewRunWithID(
		runID,
		req.WorkflowType,
		req.WorkflowTypeVersion,
		prepared.WorkflowEngine,
		prepared.WorkflowEngineVersion,
		prepared.RequestPayload,
		"", // set below
		c.layout.CurrentVersion(),
		"", // set below
	)
	run.OutputPrefix = c.layout.OutputsDirURI(run.RunID)
	run.RunRootURI = c.layout.RunRootURI(run.RunID)
	run.ResolvedWorkflowRef = prepared.ResolvedWorkflowRef

	if err := c.runs.Create(ctx, run); err != nil {
		return nil, fmt.Errorf("create run: %w", err)
	}

	event := domain.NewEvent(run.RunID, "", domain.EventRunCreated, prepared.RequestPayload)
	if err := c.events.Append(ctx, event); err != nil {
		c.log.Error("failed to append run.created event", "run_id", run.RunID, "err", err)
	}

	// Launch the runner Job if a run backend is configured.
	if c.runBackend != nil {
		submission, err := c.runBackend.SubmitRun(ctx, run, &prepared.RunnerSpec)
		if err != nil {
			// Run was persisted but submission failed. Mark as SYSTEM_ERROR.
			if setErr := c.runs.SetError(ctx, run.RunID, domain.StateSystemError, "runner submission failed: "+err.Error()); setErr != nil {
				c.log.Error("failed to persist run submission error", "run_id", run.RunID, "err", setErr)
			}
			run.ErrorSummary = "runner submission failed: " + err.Error()
			run.State = domain.StateSystemError
			c.log.Error("runner submission failed", "run_id", run.RunID, "err", err)
			return run, nil // return the run even on submission failure
		}
		if submission == nil || submission.BackendRef == "" {
			if setErr := c.runs.SetError(ctx, run.RunID, domain.StateSystemError, "runner submission returned no backend reference"); setErr != nil {
				c.log.Error("failed to persist missing backend ref error", "run_id", run.RunID, "err", setErr)
			}
			run.ErrorSummary = "runner submission returned no backend reference"
			run.State = domain.StateSystemError
			return run, nil
		}
		// Persist workspace binding if the backend provisioned one.
		if submission.Workspace != nil {
			if err := c.runs.SetWorkspaceBinding(ctx, run.RunID, submission.Workspace); err != nil {
				c.log.Error("failed to persist workspace binding", "run_id", run.RunID, "err", err)
				// Non-fatal: the run can still proceed, but cleanup may be impaired.
			}
			run.Workspace = submission.Workspace
		}
		if err := c.persistSubmittedRun(ctx, run, submission.BackendRef); err != nil {
			c.log.Error("failed to persist submitted run state", "run_id", run.RunID, "backend_ref", submission.BackendRef, "err", err)
			if cancelErr := c.runBackend.CancelRun(context.Background(), &domain.Run{RunID: run.RunID, BackendRef: submission.BackendRef}); cancelErr != nil {
				c.log.Error("failed to clean up runner after persistence error", "run_id", run.RunID, "backend_ref", submission.BackendRef, "err", cancelErr)
			}
			if setErr := c.runs.SetError(ctx, run.RunID, domain.StateSystemError, "failed to persist runner submission: "+err.Error()); setErr != nil {
				c.log.Error("failed to persist runner submission persistence error", "run_id", run.RunID, "err", setErr)
			}
			run.BackendRef = submission.BackendRef
			run.ErrorSummary = "failed to persist runner submission: " + err.Error()
			run.State = domain.StateSystemError
			return run, nil
		}
	}

	c.log.Info("run submitted",
		"run_id", run.RunID,
		"engine", prepared.WorkflowEngine,
		"workflow_url", req.WorkflowURL,
		"resolved_ref", prepared.ResolvedWorkflowRef,
		"backend_ref", run.BackendRef,
	)
	return run, nil
}

// GetRun returns the full run and a task-logs URL.
func (c *RunController) GetRun(ctx context.Context, runID string) (*RunLog, error) {
	run, err := c.runs.Get(ctx, runID)
	if err != nil {
		return nil, err
	}

	var outputs json.RawMessage
	if c.artifacts != nil {
		switch run.WorkflowEngine {
		case "wdl":
			outputs, err = c.loadWorkflowOutputs(ctx, run.RunID)
			if err != nil {
				c.log.Warn("failed to load workflow outputs artifact", "run_id", run.RunID, "err", err)
			}
		case "nextflow", "snakemake":
			// Listed only once the run has ended: GET /runs/{id} is polled
			// while runs are active, and their outputs are still incomplete.
			if run.State.IsTerminal() && c.maxOutputFiles > 0 {
				outputs, err = c.listOutputFiles(ctx, run)
				if err != nil {
					c.log.Warn("failed to list run output files", "run_id", run.RunID, "err", err)
				}
			}
		}
	}

	return &RunLog{
		Run:         run,
		TaskLogsURL: fmt.Sprintf("/ga4gh/wes/v1/runs/%s/tasks", run.RunID),
		Outputs:     outputs,
	}, nil
}

// GetRunStatus returns the state of a run.
func (c *RunController) GetRunStatus(ctx context.Context, runID string) (domain.State, error) {
	return c.runs.GetStatus(ctx, runID)
}

// ListRuns returns a paginated list of runs.
func (c *RunController) ListRuns(ctx context.Context, pageSize int, pageToken string) (*RunListResult, error) {
	result, err := c.runs.List(ctx, repository.Page{Size: pageSize, Token: pageToken})
	if err != nil {
		return nil, err
	}
	return &RunListResult{Runs: result.Items, NextToken: result.NextToken}, nil
}

// CancelRun transitions the run to CANCELING and stops the runner/tasks.
func (c *RunController) CancelRun(ctx context.Context, runID string) error {
	run, err := c.runs.Get(ctx, runID)
	if err != nil {
		return err
	}

	if err := domain.ValidateRunTransition(run.State, domain.StateCanceling); err != nil {
		return err
	}

	if err := c.runs.UpdateState(ctx, runID, run.State, domain.StateCanceling); err != nil {
		return err
	}

	payload, _ := json.Marshal(domain.StateChangePayload{
		FromState: run.State,
		ToState:   domain.StateCanceling,
		Reason:    "user requested cancellation",
	})
	event := domain.NewEvent(runID, "", domain.EventRunCancelRequested, payload)
	if err := c.events.Append(ctx, event); err != nil {
		c.log.Error("failed to append cancel event", "run_id", runID, "err", err)
	}

	// Cancel the runner Job asynchronously.
	if c.runBackend != nil {
		go func() {
			if err := c.runBackend.CancelRun(context.Background(), run); err != nil {
				c.log.Error("failed to cancel runner", "run_id", runID, "err", err)
			}
		}()
	}

	// Cancel active tasks for this run asynchronously.
	if c.taskBackend != nil {
		go func() {
			tasks, err := c.tasks.ListByRunID(context.Background(), runID, repository.Page{Size: 1000})
			if err != nil {
				c.log.Error("failed to list tasks for cancellation", "run_id", runID, "err", err)
				return
			}
			for _, task := range tasks.Items {
				if task.State.IsTerminal() {
					continue
				}
				if err := c.taskBackend.Cancel(context.Background(), task); err != nil {
					c.log.Error("failed to cancel task backend", "run_id", runID, "task_id", task.TaskID, "err", err)
					continue
				}
				if err := c.tasks.UpdateState(context.Background(), task.TaskID, task.State, domain.StateCanceled); err != nil {
					c.log.Error("failed to mark task canceled", "run_id", runID, "task_id", task.TaskID, "err", err)
				}
			}
		}()
	}

	c.log.Info("run cancel requested", "run_id", runID, "from_state", run.State)
	return nil
}

// ListRunTasks returns paginated tasks for a run.
func (c *RunController) ListRunTasks(ctx context.Context, runID string, pageSize int, pageToken string) (*TaskListResult, error) {
	if _, err := c.runs.GetStatus(ctx, runID); err != nil {
		return nil, err
	}
	result, err := c.tasks.ListByRunID(ctx, runID, repository.Page{Size: pageSize, Token: pageToken})
	if err != nil {
		return nil, err
	}
	return &TaskListResult{Tasks: result.Items, NextToken: result.NextToken}, nil
}

// GetRunTask returns a single task for a run.
func (c *RunController) GetRunTask(ctx context.Context, runID, taskID string) (*domain.Task, error) {
	task, err := c.tasks.Get(ctx, taskID)
	if err != nil {
		return nil, err
	}
	if task.RunID != runID {
		return nil, fmt.Errorf("task %s does not belong to run %s", taskID, runID)
	}
	return task, nil
}

// ServiceStateCounts returns aggregate run counts by state.
func (c *RunController) ServiceStateCounts(ctx context.Context) (StateCounts, error) {
	return c.runs.CountByState(ctx)
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// TimeStr formats a *time.Time to RFC3339 or returns empty string.
func TimeStr(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.Format(time.RFC3339)
}

func (c *RunController) persistSubmittedRun(ctx context.Context, run *domain.Run, backendRef string) error {
	if err := c.runs.SetBackendRef(ctx, run.RunID, backendRef); err != nil {
		return fmt.Errorf("set backend ref: %w", err)
	}
	if err := c.runs.UpdateState(ctx, run.RunID, domain.StateQueued, domain.StateInitializing); err != nil {
		return fmt.Errorf("set initializing state: %w", err)
	}
	run.BackendRef = backendRef
	run.State = domain.StateInitializing
	return nil
}

// listOutputFiles lists the files under the run's output prefix, up to
// maxOutputFiles, as a JSON OutputListing. Directory markers (keys ending
// in "/") are not files and are skipped.
func (c *RunController) listOutputFiles(ctx context.Context, run *domain.Run) (json.RawMessage, error) {
	// The prefix the run was submitted with, which stays valid when the
	// server's bucket or layout version changes later.
	prefixURI := run.OutputPrefix
	if prefixURI == "" {
		prefixURI = c.layout.OutputsDirURI(run.RunID)
	}
	bucket, prefix, err := splitS3Prefix(prefixURI)
	if err != nil {
		return nil, err
	}
	// Keep this optional lookup within the server's 30s write timeout.
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	listing := OutputListing{Files: []OutputFile{}}
	err = c.artifacts.ListObjects(ctx, bucket, prefix, func(obj objstore.ObjectInfo) bool {
		path, ok := strings.CutPrefix(obj.Key, prefix)
		if !ok || path == "" || strings.HasSuffix(path, "/") {
			return true
		}
		if len(listing.Files) == c.maxOutputFiles {
			listing.Truncated = true
			return false
		}
		uri := url.URL{Scheme: "s3", Host: bucket, Path: "/" + obj.Key}
		listing.Files = append(listing.Files, OutputFile{Path: path, URL: uri.String(), Size: obj.Size})
		return true
	})
	if err != nil {
		return nil, err
	}
	if c.outputSigner != nil && len(listing.Files) > 0 {
		c.signOutputFiles(ctx, run, bucket, prefix, listing.Files)
	}
	// ListObjects yields keys in byte order, so the files are sorted by
	// path and a truncated listing holds the first ones.
	data, err := json.Marshal(listing)
	if err != nil {
		return nil, fmt.Errorf("marshal output listing: %w", err)
	}
	return data, nil
}

// signOutputFiles only signs keys from a completed listing in this run's
// managed directory. A stored prefix may still be readable after a migration.
func (c *RunController) signOutputFiles(ctx context.Context, run *domain.Run, bucket, prefix string, files []OutputFile) {
	layout := c.layout
	if run.LayoutVersion != "" {
		layout.Version = run.LayoutVersion
	}
	if bucket != layout.Bucket || prefix != layout.OutputsDir(run.RunID) ||
		!fs.ValidPath(layout.CurrentVersion()) || strings.ContainsAny(run.RunID, `/\`) || strings.Contains(run.RunID, "..") {
		return
	}
	failed := 0
	for i := range files {
		if ctx.Err() != nil {
			break
		}
		key := prefix + files[i].Path
		if !fs.ValidPath(key) || strings.Contains(key, `\`) {
			continue
		}
		target, err := c.outputSigner.Presign(ctx, http.MethodGet, bucket, key, c.outputExpiry)
		if err != nil {
			// Keep the file metadata. SDK errors may contain signed URLs.
			failed++
			continue
		}
		files[i].DownloadURL = target.String()
	}
	if failed > 0 {
		c.log.Warn("could not sign output downloads", "run_id", run.RunID, "count", failed)
	}
}

// splitS3Prefix splits s3://bucket/key/prefix/ into bucket and key prefix.
func splitS3Prefix(uri string) (bucket, prefix string, err error) {
	rest, ok := strings.CutPrefix(uri, "s3://")
	if ok {
		bucket, prefix, ok = strings.Cut(rest, "/")
	}
	if !ok || bucket == "" || prefix == "" || !strings.HasSuffix(prefix, "/") {
		return "", "", fmt.Errorf("output prefix %q is not of the form s3://<bucket>/<key prefix>/", uri)
	}
	return bucket, prefix, nil
}

func (c *RunController) loadWorkflowOutputs(ctx context.Context, runID string) (json.RawMessage, error) {
	reader, err := c.artifacts.Get(ctx, c.layout.Bucket, c.layout.WorkflowOutputs(runID))
	if err != nil {
		return nil, err
	}
	defer reader.Close()

	data, err := io.ReadAll(reader)
	if err != nil {
		return nil, fmt.Errorf("read workflow outputs: %w", err)
	}
	if len(data) == 0 {
		return nil, nil
	}

	var payload json.RawMessage
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, fmt.Errorf("parse workflow outputs JSON: %w", err)
	}
	return payload, nil
}
