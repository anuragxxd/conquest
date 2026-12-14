package adapter

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/anuragxxd/conquest/internal/backend"
	"github.com/anuragxxd/conquest/internal/storage"
)

type ValidationError struct {
	Field string
	Msg   string
}

func (e *ValidationError) Error() string {
	return fmt.Sprintf("validation error: %s: %s", e.Field, e.Msg)
}

type SubmissionRequest struct {
	WorkflowType             string
	WorkflowTypeVersion      string
	WorkflowURL              string
	WorkflowParams           json.RawMessage
	WorkflowEngine           string
	WorkflowEngineVersion    string
	WorkflowEngineParameters json.RawMessage
	Tags                     map[string]string
}

type PreparedRun struct {
	WorkflowEngine        string
	WorkflowEngineVersion string
	RequestPayload        json.RawMessage
	ResolvedWorkflowRef   string
	RunnerSpec            backend.RunnerSpec
}

// EngineInfo describes the runtimes and submission defaults available here.
type EngineInfo struct {
	Name                 string
	Versions             []string
	WorkflowType         string
	WorkflowTypeVersions []string
	DefaultParameters    []DefaultParameter
}

func (info EngineInfo) validateWorkflowTypeVersion(version string) error {
	version = strings.TrimSpace(version)
	if slices.Contains(info.WorkflowTypeVersions, version) {
		return nil
	}
	return &ValidationError{
		Field: "workflow_type_version",
		Msg: fmt.Sprintf("unsupported %s version %q; supported versions: %s",
			info.WorkflowType, version, strings.Join(info.WorkflowTypeVersions, ", ")),
	}
}

// DefaultParameter describes a workflow_engine_parameters field with a default.
type DefaultParameter struct {
	Name         string `json:"name"`
	Type         string `json:"type"`
	DefaultValue string `json:"default_value"`
}

// Use the same image resolution as PrepareRun. An engine may support more
// versions than the operator has installed.
func configuredVersions(versions []string, resolveImage func(string) string) []string {
	return slices.DeleteFunc(versions, func(version string) bool {
		return resolveImage(version) == ""
	})
}

type RunAdapter interface {
	Name() string
	EngineInfo() EngineInfo
	PrepareRun(runID string, req SubmissionRequest, layout storage.Layout) (*PreparedRun, error)
}

type Registry struct {
	adapters map[string]RunAdapter
}

func NewRegistry(adapters ...RunAdapter) *Registry {
	r := &Registry{adapters: make(map[string]RunAdapter, len(adapters))}
	for _, adapter := range adapters {
		if adapter == nil {
			continue
		}
		r.adapters[adapter.Name()] = adapter
	}
	return r
}

func (r *Registry) Get(name string) (RunAdapter, bool) {
	if r == nil {
		return nil, false
	}
	adapter, ok := r.adapters[strings.TrimSpace(name)]
	return adapter, ok
}

// Engines lists the configured engines in name order.
func (r *Registry) Engines() []EngineInfo {
	if r == nil {
		return nil
	}
	engines := make([]EngineInfo, 0, len(r.adapters))
	for _, a := range r.adapters {
		info := a.EngineInfo()
		if len(info.Versions) > 0 {
			engines = append(engines, info)
		}
	}
	slices.SortFunc(engines, func(a, b EngineInfo) int { return strings.Compare(a.Name, b.Name) })
	return engines
}

func InferEngine(workflowType, workflowEngine string) string {
	if engine := strings.TrimSpace(workflowEngine); engine != "" {
		return engine
	}

	switch strings.TrimSpace(workflowType) {
	case "NFL", "nextflow":
		return "nextflow"
	case "SMK", "snakemake":
		return "snakemake"
	case "WDL", "wdl":
		return "wdl"
	default:
		return strings.TrimSpace(workflowType)
	}
}
