package config

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/anuragxxd/conquest/internal/controller"
	"github.com/anuragxxd/conquest/internal/storage"
)

// WESService holds the public deployment metadata for WES service discovery.
type WESService struct {
	ID                  string
	Name                string
	Version             string
	OrganizationName    string
	OrganizationURL     string
	AuthInstructionsURL string
}

type Config struct {
	WESService                    WESService
	HTTPAddr                      string
	PostgresDSN                   string
	S3Bucket                      string
	S3Endpoint                    string
	S3Region                      string
	K8sNamespace                  string
	LayoutVersion                 string
	PageSizeMax                   int
	ServiceAccount                string
	ConquestImage                 string
	RunnerImage                   string
	InternalBaseURL               string
	NextflowRunnerImages          map[string]string
	WDLRunnerImage                string
	WDLRunnerImages               map[string]string
	SnakemakeRunnerImage          string
	SnakemakeTaskImage            string
	SnakemakeRunnerImages         map[string]string // version -> runner image overrides
	SnakemakeTaskImages           map[string]string // version -> task image overrides
	WDLAllowExternalImports       bool
	SnakemakeDefaultJobs          int
	SnakemakeDefaultDiskMB        int
	RunnerEphemeralStorageRequest string
	RunnerEphemeralStorageLimit   string
	StorageSecretName             string
	ImagePullSecrets              []string
	ReconcilerInterval            time.Duration
	// AsyncDispatch stores new TES tasks QUEUED and submits them from a
	// background dispatcher (default true); false submits them before the
	// create request is answered.
	AsyncDispatch       bool
	DispatchWorkers     int
	DispatchMaxAttempts int
	// RunOutputsMaxFiles caps the files that GET /runs/{id} lists as
	// outputs of Nextflow and Snakemake runs (default 1000); 0 disables
	// the listing.
	RunOutputsMaxFiles   int
	OutputPresignEnabled bool
	OutputPresignExpiry  time.Duration

	// Task-level resource policy (applies to both Nextflow and Snakemake).
	TaskDefaultCPUCores      int
	TaskDefaultRAMGb         float64
	TaskDefaultDiskGb        float64
	TaskMaxCPUCores          int
	TaskMaxRAMGb             float64
	TaskMaxDiskGb            float64
	TaskRejectOnMaxViolation bool
	TaskMinCPUCores          int
	TaskMinRAMGb             float64
	TaskMinDiskGb            float64

	// Workspace configuration — controls how runner and task pods share a
	// filesystem. Default is "emptydir" (current behavior). Set to "pvc" to
	// create a per-run PersistentVolumeClaim for shared workspace. Set to
	// "objectfs" to mount an S3-backed filesystem via the Yandex S3 CSI driver.
	WorkspaceMode         string // "emptydir", "pvc", or "objectfs"
	WorkspaceAccessMode   string // "RWX" or "RWO" (only used when mode is "pvc")
	WorkspaceStorageClass string // optional; empty uses cluster default
	WorkspaceSize         string // e.g. "10Gi" (used when mode is "pvc" or "objectfs")

	// ObjectFS CSI secret — the Yandex S3 CSI driver expects keys
	// accessKeyID, secretAccessKey, endpoint. This secret is referenced
	// by the static PVs that Conquest creates per run.
	ObjectFSCSISecretName      string // default: "csi-s3-secret"
	ObjectFSCSISecretNamespace string // default: same as K8sNamespace

	// Pod security for runner and task pods. "restricted" (default) satisfies
	// the restricted Pod Security Standard and runs every container as
	// PodRunAsUser/PodRunAsGroup. "baseline" lets executor images run as the
	// user they declare, which is often root.
	PodSecurity   string // "restricted" or "baseline"
	PodRunAsUser  int64  // default: 1000
	PodRunAsGroup int64  // default: 1000; also the pod fsGroup

	// FederationConfigFile is the YAML file of remote TES endpoints and
	// routing rules (see internal/backend/routing). Empty: every task runs
	// on the local Kubernetes backend.
	FederationConfigFile string

	// StorageGatewayURL is the storage gateway's public base URL, as remote
	// TES endpoints reach this server. Empty: the gateway is off.
	StorageGatewayURL string
	// StorageGatewaySecret signs gateway URLs (at least 32 bytes).
	StorageGatewaySecret string
	// S3PublicEndpoint is the endpoint clients reach for presigned URLs.
	// Defaults to S3Endpoint.
	S3PublicEndpoint string
}

// defaultTaskMinRAMGb floors task memory at 128 MiB. Workflows compute memory
// from input sizes (nf-core/sarek gives BWAMEM1_INDEX 244 KB for its test
// genome), and the task's memory becomes its container's limit: below a few
// MiB the container can't even start (exit 128). Set
// CONQUEST_TASK_MIN_RAM_GB=0 to disable.
const defaultTaskMinRAMGb = 0.125

func Load() (*Config, error) {
	nextflowRunnerImages := map[string]string{}
	if raw := strings.TrimSpace(os.Getenv("CONQUEST_NEXTFLOW_RUNNER_IMAGES")); raw != "" {
		if err := json.Unmarshal([]byte(raw), &nextflowRunnerImages); err != nil {
			return nil, fmt.Errorf("parse CONQUEST_NEXTFLOW_RUNNER_IMAGES: %w", err)
		}
	}

	wdlRunnerImages := map[string]string{}
	if raw := strings.TrimSpace(os.Getenv("CONQUEST_WDL_RUNNER_IMAGES")); raw != "" {
		if err := json.Unmarshal([]byte(raw), &wdlRunnerImages); err != nil {
			return nil, fmt.Errorf("parse CONQUEST_WDL_RUNNER_IMAGES: %w", err)
		}
	}

	snakemakeRunnerImages := map[string]string{}
	if raw := strings.TrimSpace(os.Getenv("CONQUEST_SNAKEMAKE_RUNNER_IMAGES")); raw != "" {
		if err := json.Unmarshal([]byte(raw), &snakemakeRunnerImages); err != nil {
			return nil, fmt.Errorf("parse CONQUEST_SNAKEMAKE_RUNNER_IMAGES: %w", err)
		}
	}
	snakemakeTaskImages := map[string]string{}
	if raw := strings.TrimSpace(os.Getenv("CONQUEST_SNAKEMAKE_TASK_IMAGES")); raw != "" {
		if err := json.Unmarshal([]byte(raw), &snakemakeTaskImages); err != nil {
			return nil, fmt.Errorf("parse CONQUEST_SNAKEMAKE_TASK_IMAGES: %w", err)
		}
	}

	c := &Config{
		WESService: WESService{
			ID:                  envOr("CONQUEST_WES_SERVICE_ID", "com.github.anuragxxd.conquest"),
			Name:                envOr("CONQUEST_WES_SERVICE_NAME", "Conquest"),
			Version:             envOr("CONQUEST_WES_SERVICE_VERSION", "dev"),
			OrganizationName:    envOr("CONQUEST_WES_ORGANIZATION_NAME", "Conquest"),
			OrganizationURL:     envOr("CONQUEST_WES_ORGANIZATION_URL", "https://github.com/anuragxxd/conquest"),
			AuthInstructionsURL: envOr("CONQUEST_WES_AUTH_INSTRUCTIONS_URL", "https://github.com/anuragxxd/conquest#ga4gh-apis"),
		},
		HTTPAddr:                      envOr("CONQUEST_HTTP_ADDR", ":8080"),
		PostgresDSN:                   envOr("CONQUEST_POSTGRES_DSN", "postgres://conquest:conquest@localhost:5432/conquest?sslmode=disable"),
		S3Bucket:                      envOr("CONQUEST_S3_BUCKET", "conquest-workflows"),
		S3Endpoint:                    envOr("CONQUEST_S3_ENDPOINT", ""),
		S3Region:                      envOr("CONQUEST_S3_REGION", "us-east-1"),
		FederationConfigFile:          strings.TrimSpace(os.Getenv("CONQUEST_FEDERATION_CONFIG")),
		StorageGatewayURL:             strings.TrimSpace(os.Getenv("CONQUEST_STORAGE_GATEWAY_URL")),
		StorageGatewaySecret:          os.Getenv("CONQUEST_STORAGE_GATEWAY_SECRET"),
		S3PublicEndpoint:              strings.TrimSpace(os.Getenv("CONQUEST_S3_PUBLIC_ENDPOINT")),
		K8sNamespace:                  envOr("CONQUEST_K8S_NAMESPACE", "conquest"),
		LayoutVersion:                 envOr("CONQUEST_LAYOUT_VERSION", storage.LayoutVersion),
		PageSizeMax:                   envIntOr("CONQUEST_PAGE_SIZE_MAX", 256),
		ServiceAccount:                envOr("CONQUEST_SERVICE_ACCOUNT", "conquest"),
		ConquestImage:                 envOr("CONQUEST_IMAGE", "docker.io/anurag1201/conquest:latest"),
		RunnerImage:                   envOr("CONQUEST_RUNNER_IMAGE", "docker.io/anurag1201/conquest-nf-24.10.4-runner:latest"),
		InternalBaseURL:               envOr("CONQUEST_INTERNAL_BASE_URL", "http://conquest.services.svc"),
		NextflowRunnerImages:          nextflowRunnerImages,
		WDLRunnerImage:                envOr("CONQUEST_WDL_RUNNER_IMAGE", "docker.io/anurag1201/conquest-wdl-runner:latest"),
		WDLRunnerImages:               wdlRunnerImages,
		SnakemakeRunnerImage:          strings.TrimSpace(os.Getenv("CONQUEST_SNAKEMAKE_RUNNER_IMAGE")),
		SnakemakeTaskImage:            strings.TrimSpace(os.Getenv("CONQUEST_SNAKEMAKE_TASK_IMAGE")),
		SnakemakeRunnerImages:         snakemakeRunnerImages,
		SnakemakeTaskImages:           snakemakeTaskImages,
		WDLAllowExternalImports:       envBoolOr("CONQUEST_WDL_ALLOW_EXTERNAL_IMPORTS", false),
		SnakemakeDefaultJobs:          envIntOr("CONQUEST_SNAKEMAKE_DEFAULT_JOBS", 32),
		SnakemakeDefaultDiskMB:        envIntOr("CONQUEST_SNAKEMAKE_DEFAULT_DISK_MB", 8192),
		RunnerEphemeralStorageRequest: envOr("CONQUEST_RUNNER_EPHEMERAL_STORAGE_REQUEST", "20Gi"),
		RunnerEphemeralStorageLimit:   envOr("CONQUEST_RUNNER_EPHEMERAL_STORAGE_LIMIT", "40Gi"),
		StorageSecretName:             envOr("CONQUEST_STORAGE_SECRET_NAME", "storage-secrets"),
		ImagePullSecrets:              envCSV("CONQUEST_IMAGE_PULL_SECRETS"),
		ReconcilerInterval:            envDurationOr("CONQUEST_RECONCILER_INTERVAL", 5*time.Second),
		AsyncDispatch:                 envBoolOr("CONQUEST_ASYNC_DISPATCH", true),
		DispatchWorkers:               envIntOr("CONQUEST_DISPATCH_WORKERS", 8),
		DispatchMaxAttempts:           envIntOr("CONQUEST_DISPATCH_MAX_ATTEMPTS", 20),
		OutputPresignEnabled:          envBoolOr("CONQUEST_OUTPUT_PRESIGN_ENABLED", false),
		OutputPresignExpiry:           15 * time.Minute,
		RunOutputsMaxFiles:            envIntOr("CONQUEST_RUN_OUTPUTS_MAX_FILES", controller.DefaultRunOutputsMaxFiles),

		TaskDefaultCPUCores:      envIntOr("CONQUEST_TASK_DEFAULT_CPU_CORES", 1),
		TaskDefaultRAMGb:         envFloat64Or("CONQUEST_TASK_DEFAULT_RAM_GB", 2),
		TaskDefaultDiskGb:        envFloat64Or("CONQUEST_TASK_DEFAULT_DISK_GB", 8),
		TaskMaxCPUCores:          envIntOr("CONQUEST_TASK_MAX_CPU_CORES", 0),
		TaskMaxRAMGb:             envFloat64Or("CONQUEST_TASK_MAX_RAM_GB", 0),
		TaskMaxDiskGb:            envFloat64Or("CONQUEST_TASK_MAX_DISK_GB", 0),
		TaskRejectOnMaxViolation: envBoolOr("CONQUEST_TASK_REJECT_ON_MAX_VIOLATION", false),
		TaskMinCPUCores:          envIntOr("CONQUEST_TASK_MIN_CPU_CORES", 0),
		TaskMinRAMGb:             envFloat64Or("CONQUEST_TASK_MIN_RAM_GB", defaultTaskMinRAMGb),
		TaskMinDiskGb:            envFloat64Or("CONQUEST_TASK_MIN_DISK_GB", 0),

		WorkspaceMode:         envOr("CONQUEST_WORKSPACE_MODE", "emptydir"),
		WorkspaceAccessMode:   envOr("CONQUEST_WORKSPACE_ACCESS_MODE", "RWX"),
		WorkspaceStorageClass: strings.TrimSpace(os.Getenv("CONQUEST_WORKSPACE_STORAGE_CLASS")),
		WorkspaceSize:         envOr("CONQUEST_WORKSPACE_SIZE", "10Gi"),

		ObjectFSCSISecretName:      envOr("CONQUEST_OBJECTFS_CSI_SECRET_NAME", "csi-s3-secret"),
		ObjectFSCSISecretNamespace: strings.TrimSpace(os.Getenv("CONQUEST_OBJECTFS_CSI_SECRET_NAMESPACE")), // defaults to K8sNamespace below

		PodSecurity:   envOr("CONQUEST_POD_SECURITY", "restricted"),
		PodRunAsUser:  int64(envIntOr("CONQUEST_POD_RUN_AS_USER", 1000)),
		PodRunAsGroup: int64(envIntOr("CONQUEST_POD_RUN_AS_GROUP", 1000)),
	}

	// Default CSI secret namespace to the K8s namespace if not explicitly set.
	if c.ObjectFSCSISecretNamespace == "" {
		c.ObjectFSCSISecretNamespace = c.K8sNamespace
	}

	if c.PostgresDSN == "" {
		return nil, fmt.Errorf("CONQUEST_POSTGRES_DSN is required")
	}
	if c.S3Bucket == "" {
		return nil, fmt.Errorf("CONQUEST_S3_BUCKET is required")
	}
	if c.LayoutVersion == "" {
		return nil, fmt.Errorf("CONQUEST_LAYOUT_VERSION is required")
	}
	if c.SnakemakeRunnerImage == "" && c.SnakemakeTaskImage != "" {
		return nil, fmt.Errorf("CONQUEST_SNAKEMAKE_RUNNER_IMAGE is required when CONQUEST_SNAKEMAKE_TASK_IMAGE is set")
	}
	if c.SnakemakeRunnerImage != "" && c.SnakemakeTaskImage == "" {
		c.SnakemakeTaskImage = c.SnakemakeRunnerImage
	}
	if c.SnakemakeDefaultJobs <= 0 {
		return nil, fmt.Errorf("CONQUEST_SNAKEMAKE_DEFAULT_JOBS must be greater than zero")
	}
	if c.SnakemakeDefaultDiskMB <= 0 {
		return nil, fmt.Errorf("CONQUEST_SNAKEMAKE_DEFAULT_DISK_MB must be greater than zero")
	}
	if c.RunOutputsMaxFiles < 0 {
		return nil, fmt.Errorf("CONQUEST_RUN_OUTPUTS_MAX_FILES must not be negative")
	}
	if raw := strings.TrimSpace(os.Getenv("CONQUEST_OUTPUT_PRESIGN_EXPIRY")); raw != "" {
		expiry, err := time.ParseDuration(raw)
		if err != nil || expiry < time.Second || expiry > 7*24*time.Hour || expiry%time.Second != 0 {
			return nil, fmt.Errorf("CONQUEST_OUTPUT_PRESIGN_EXPIRY must be a whole number of seconds from 1s to 168h")
		}
		c.OutputPresignExpiry = expiry
	}
	if c.RunnerEphemeralStorageRequest == "" {
		return nil, fmt.Errorf("CONQUEST_RUNNER_EPHEMERAL_STORAGE_REQUEST is required")
	}
	if c.RunnerEphemeralStorageLimit == "" {
		return nil, fmt.Errorf("CONQUEST_RUNNER_EPHEMERAL_STORAGE_LIMIT is required")
	}

	// Pod security validation.
	switch c.PodSecurity {
	case "restricted":
		if c.PodRunAsUser <= 0 {
			return nil, fmt.Errorf("CONQUEST_POD_RUN_AS_USER must be a non-root UID when CONQUEST_POD_SECURITY is 'restricted', got %d", c.PodRunAsUser)
		}
		if c.PodRunAsGroup < 0 {
			return nil, fmt.Errorf("CONQUEST_POD_RUN_AS_GROUP must not be negative, got %d", c.PodRunAsGroup)
		}
	case "baseline":
		// valid
	default:
		return nil, fmt.Errorf("CONQUEST_POD_SECURITY must be 'restricted' or 'baseline', got %q", c.PodSecurity)
	}

	// Workspace validation.
	switch c.WorkspaceMode {
	case "emptydir", "pvc", "objectfs":
		// valid
	default:
		return nil, fmt.Errorf("CONQUEST_WORKSPACE_MODE must be 'emptydir', 'pvc', or 'objectfs', got %q", c.WorkspaceMode)
	}
	if c.WorkspaceMode == "pvc" {
		switch c.WorkspaceAccessMode {
		case "RWX", "RWO":
			// valid
		default:
			return nil, fmt.Errorf("CONQUEST_WORKSPACE_ACCESS_MODE must be 'RWX' or 'RWO', got %q", c.WorkspaceAccessMode)
		}
		if c.WorkspaceSize == "" {
			return nil, fmt.Errorf("CONQUEST_WORKSPACE_SIZE is required when workspace mode is 'pvc'")
		}
	}
	if c.WorkspaceMode == "objectfs" {
		if c.S3Bucket == "" {
			return nil, fmt.Errorf("CONQUEST_S3_BUCKET is required when workspace mode is 'objectfs'")
		}
		if c.WorkspaceSize == "" {
			return nil, fmt.Errorf("CONQUEST_WORKSPACE_SIZE is required when workspace mode is 'objectfs'")
		}
		if c.StorageSecretName == "" {
			return nil, fmt.Errorf("CONQUEST_STORAGE_SECRET_NAME is required when workspace mode is 'objectfs'")
		}
	}

	return c, nil
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func envIntOr(key string, fallback int) int {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return fallback
	}
	return n
}

func envFloat64Or(key string, fallback float64) float64 {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return fallback
	}
	return f
}

func envDurationOr(key string, fallback time.Duration) time.Duration {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return fallback
	}
	return d
}

func envCSV(key string) []string {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		out = append(out, part)
	}
	return out
}

func envBoolOr(key string, fallback bool) bool {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return fallback
	}
	return b
}
