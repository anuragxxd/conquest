package wes

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/anuragxxd/conquest/internal/adapter"
	"github.com/anuragxxd/conquest/internal/config"
	"github.com/anuragxxd/conquest/internal/controller"
	"github.com/anuragxxd/conquest/internal/domain"
	"github.com/anuragxxd/conquest/internal/repository"
	"github.com/anuragxxd/conquest/internal/storage"
)

func getServiceInfo(t *testing.T, registry *adapter.Registry) []byte {
	t.Helper()
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	ctrl := controller.NewRunController(
		&wesRunStoreStub{},
		&wesTaskStoreStub{},
		&wesEventStoreStub{},
		storage.Layout{Bucket: "conquest", Version: "v1"},
		registry,
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)
	req := httptest.NewRequest(http.MethodGet, "/ga4gh/wes/v1/service-info", nil)
	resp := httptest.NewRecorder()
	NewHandler(ctrl, cfg.WESService).GetServiceInfo(resp, req)
	if resp.Code != http.StatusOK {
		t.Fatalf("status = %d", resp.Code)
	}
	return resp.Body.Bytes()
}

func TestGetServiceInfo(t *testing.T) {
	t.Setenv("CONQUEST_WES_SERVICE_ID", "org.example.wes")
	t.Setenv("CONQUEST_WES_SERVICE_NAME", "Example WES")
	t.Setenv("CONQUEST_WES_SERVICE_VERSION", "sha-1234567")
	t.Setenv("CONQUEST_WES_ORGANIZATION_NAME", "Example")
	t.Setenv("CONQUEST_WES_ORGANIZATION_URL", "https://example.org")
	t.Setenv("CONQUEST_WES_AUTH_INSTRUCTIONS_URL", "https://example.org/access")

	body := getServiceInfo(t, adapter.NewRegistry(
		adapter.NewNextflowRunAdapter(adapter.NextflowRunAdapterConfig{
			DefaultRunnerImage:    "nf:default",
			RunnerImagesByVersion: map[string]string{"25.10.2": "nf:new", "25.04.3": " "},
		}),
		adapter.NewSnakemakeRunAdapter(adapter.SnakemakeRunAdapterConfig{
			DefaultRunnerImage:    "smk:default",
			RunnerImagesByVersion: map[string]string{"7.32.4": "smk:legacy"},
			DefaultJobs:           17,
		}),
		adapter.NewWDLRunAdapter(adapter.WDLRunAdapterConfig{DefaultRunnerImage: "wdl:default"}),
	))

	// Check the wire format independently of the response struct's JSON tags.
	const expected = `{
		"id": "org.example.wes", "name": "Example WES", "version": "sha-1234567",
		"type": {"group": "org.ga4gh", "artifact": "wes", "version": "1.1.0"},
		"organization": {"name": "Example", "url": "https://example.org"},
		"auth_instructions_url": "https://example.org/access",
		"supported_wes_versions": ["1.1.0"],
		"supported_filesystem_protocols": ["s3", "https"],
		"workflow_type_versions": {
			"NFL": {"workflow_type_version": ["DSL2"]},
			"SMK": {"workflow_type_version": ["7.32.4", "9.17.3"]},
			"WDL": {"workflow_type_version": ["1.0", "1.1"]}
		},
		"workflow_engine_versions": {
			"nextflow": {"workflow_engine_version": ["24.10.4", "25.10.2"]},
			"snakemake": {"workflow_engine_version": ["7.32.4", "9.17.3"]},
			"wdl": {"workflow_engine_version": ["1.12.1"]}
		},
		"default_workflow_engine_parameters": [{"name": "jobs", "type": "integer", "default_value": "17"}],
		"system_state_counts": {},
		"tags": {
			"nextflow_supported_versions": "24.10.4,25.10.2",
			"snakemake_supported_versions": "7.32.4,9.17.3",
			"wdl_supported_versions": "1.12.1"
		}
	}`
	var got, want map[string]any
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(expected), &want); err != nil {
		t.Fatal(err)
	}
	for key, value := range want {
		if !reflect.DeepEqual(got[key], value) {
			t.Errorf("%s = %v, want %v", key, got[key], value)
		}
	}
}

func TestGetServiceInfoDefaults(t *testing.T) {
	for _, key := range []string{"SERVICE_ID", "SERVICE_NAME", "SERVICE_VERSION", "ORGANIZATION_NAME", "ORGANIZATION_URL", "AUTH_INSTRUCTIONS_URL"} {
		t.Setenv("CONQUEST_WES_"+key, "")
	}
	for _, tc := range []struct {
		name     string
		registry *adapter.Registry
		engines  int
	}{
		{"no engines", adapter.NewRegistry(), 0},
		{"no usable runner", adapter.NewRegistry(adapter.NewSnakemakeRunAdapter(adapter.SnakemakeRunAdapterConfig{})), 0},
		{"WDL only", adapter.NewRegistry(adapter.NewWDLRunAdapter(adapter.WDLRunAdapterConfig{DefaultRunnerImage: "wdl:default"})), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var info ServiceInfo
			if err := json.Unmarshal(getServiceInfo(t, tc.registry), &info); err != nil {
				t.Fatal(err)
			}
			if info.ID == "" || info.Name == "" || info.Version == "" || info.Organization.Name == "" || info.Organization.URL == "" || info.AuthInstructionsURL == "" {
				t.Errorf("incomplete service metadata: %+v", info)
			}
			if info.DefaultWorkflowEngineParameters == nil || len(info.DefaultWorkflowEngineParameters) != 0 {
				t.Errorf("expected empty parameter array, got %#v", info.DefaultWorkflowEngineParameters)
			}
			if info.Tags == nil || len(info.Tags) != tc.engines || len(info.WorkflowEngineVersions) != tc.engines {
				t.Errorf("unexpected engines or tags: %+v", info)
			}
		})
	}
}

func TestSubmitRunWorkflowTypeVersion(t *testing.T) {
	registry := adapter.NewRegistry(
		adapter.NewNextflowRunAdapter(adapter.NextflowRunAdapterConfig{DefaultRunnerImage: "nf:default"}),
		adapter.NewSnakemakeRunAdapter(adapter.SnakemakeRunAdapterConfig{
			DefaultRunnerImage: "smk:default",
			DefaultJobs:        32,
		}),
		adapter.NewWDLRunAdapter(adapter.WDLRunAdapterConfig{DefaultRunnerImage: "wdl:default"}),
	)
	for _, tc := range []struct {
		workflowType string
		version      string
		wantStatus   int
	}{
		{"NFL", "DSL2", http.StatusOK},
		{"NFL", "999.999", http.StatusBadRequest},
		{"NFL", "24.10.4", http.StatusBadRequest}, // Engine version supplied as a DSL version.
		{"SMK", "9.17.3", http.StatusOK},
		{"SMK", "999.999", http.StatusBadRequest},
		{"SMK", "7.32.4", http.StatusBadRequest}, // No runner configured for this version.
		{"WDL", "1.1", http.StatusOK},
		{"WDL", "999.999", http.StatusBadRequest},
	} {
		t.Run(tc.workflowType+"/"+tc.version, func(t *testing.T) {
			runs := &wesRunStoreStub{}
			ctrl := controller.NewRunController(runs, &wesTaskStoreStub{}, &wesEventStoreStub{},
				storage.Layout{Bucket: "conquest", Version: "v1"}, registry, slog.Default())
			var body bytes.Buffer
			form := multipart.NewWriter(&body)
			for key, value := range map[string]string{
				"workflow_type":              tc.workflowType,
				"workflow_type_version":      tc.version,
				"workflow_url":               "https://github.com/org/repo",
				"workflow_engine_parameters": `{"revision":"3c2cdc9823c2b4636e5e3e73e223878099ff5dc9","main_workflow_path":"main.wdl"}`,
			} {
				if err := form.WriteField(key, value); err != nil {
					t.Fatal(err)
				}
			}
			if err := form.Close(); err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPost, "/ga4gh/wes/v1/runs", &body)
			req.Header.Set("Content-Type", form.FormDataContentType())
			resp := httptest.NewRecorder()
			NewHandler(ctrl, config.WESService{}).SubmitRun(resp, req)

			if resp.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d: %s", resp.Code, tc.wantStatus, resp.Body)
			}
			if tc.wantStatus == http.StatusOK {
				if runs.created == nil || runs.created.WorkflowTypeVersion != tc.version {
					t.Fatalf("expected persisted workflow version %q", tc.version)
				}
				return
			}
			if runs.created != nil {
				t.Fatal("persisted a rejected run")
			}
			var response ErrorResponse
			if err := json.Unmarshal(resp.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			if response.StatusCode != http.StatusBadRequest || !strings.Contains(response.Msg, "workflow_type_version") {
				t.Fatalf("unexpected validation error: %+v", response)
			}
		})
	}
}

type wesRunStoreStub struct {
	created *domain.Run
}

func (s *wesRunStoreStub) Create(_ context.Context, run *domain.Run) error {
	s.created = run
	return nil
}
func (s *wesRunStoreStub) Get(context.Context, string) (*domain.Run, error) {
	return nil, nil
}
func (s *wesRunStoreStub) GetStatus(context.Context, string) (domain.State, error) {
	return domain.StateQueued, nil
}
func (s *wesRunStoreStub) List(context.Context, repository.Page) (*repository.PageResult[*domain.Run], error) {
	return &repository.PageResult[*domain.Run]{}, nil
}
func (s *wesRunStoreStub) UpdateState(context.Context, string, domain.State, domain.State) error {
	return nil
}
func (s *wesRunStoreStub) SetError(context.Context, string, domain.State, string) error { return nil }
func (s *wesRunStoreStub) CountByState(context.Context) (map[domain.State]int, error) {
	return map[domain.State]int{}, nil
}
func (s *wesRunStoreStub) ListActiveRuns(context.Context, int) ([]*domain.Run, error) {
	return nil, nil
}
func (s *wesRunStoreStub) SetBackendRef(context.Context, string, string) error { return nil }
func (s *wesRunStoreStub) SetBackendState(context.Context, string, json.RawMessage) error {
	return nil
}
func (s *wesRunStoreStub) SetWorkspaceBinding(context.Context, string, *domain.WorkspaceBinding) error {
	return nil
}

type wesTaskStoreStub struct{}

func (s *wesTaskStoreStub) Create(context.Context, *domain.Task) error { return nil }
func (s *wesTaskStoreStub) Get(context.Context, string) (*domain.Task, error) {
	return nil, nil
}
func (s *wesTaskStoreStub) GetByTESID(context.Context, string) (*domain.Task, error) {
	return nil, nil
}
func (s *wesTaskStoreStub) List(context.Context, repository.Page) (*repository.PageResult[*domain.Task], error) {
	return &repository.PageResult[*domain.Task]{}, nil
}
func (s *wesTaskStoreStub) ListByRunID(context.Context, string, repository.Page) (*repository.PageResult[*domain.Task], error) {
	return &repository.PageResult[*domain.Task]{}, nil
}
func (s *wesTaskStoreStub) ListActiveTasks(context.Context, int) ([]*domain.Task, error) {
	return nil, nil
}
func (s *wesTaskStoreStub) UpdateState(context.Context, string, domain.State, domain.State) error {
	return nil
}
func (s *wesTaskStoreStub) SetExitCode(context.Context, string, int32) error    { return nil }
func (s *wesTaskStoreStub) SetBackendRef(context.Context, string, string) error { return nil }
func (s *wesTaskStoreStub) SetBackendAssignment(context.Context, string, string, string, json.RawMessage) error {
	return nil
}
func (s *wesTaskStoreStub) SetBackendState(context.Context, string, json.RawMessage) error {
	return nil
}
func (s *wesTaskStoreStub) SetOutputLogs(context.Context, string, json.RawMessage) error { return nil }

type wesEventStoreStub struct{}

func (s *wesEventStoreStub) Append(context.Context, *domain.Event) error { return nil }
func (s *wesEventStoreStub) ListByRunID(context.Context, string) ([]*domain.Event, error) {
	return nil, nil
}
