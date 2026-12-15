package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	// The filer runs inside the user's executor image, which may ship no CA
	// bundle at all (quay.io/nextflow/bash doesn't). Embedded roots are used
	// only when the system has none, so S3 over TLS works from any image.
	_ "golang.org/x/crypto/x509roots/fallback"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/anuragxxd/conquest/internal/adapter"
	"github.com/anuragxxd/conquest/internal/api"
	"github.com/anuragxxd/conquest/internal/api/tes"
	"github.com/anuragxxd/conquest/internal/api/wes"
	"github.com/anuragxxd/conquest/internal/backend"
	k8sbackend "github.com/anuragxxd/conquest/internal/backend/k8s"
	"github.com/anuragxxd/conquest/internal/backend/remote"
	"github.com/anuragxxd/conquest/internal/backend/routing"
	"github.com/anuragxxd/conquest/internal/config"
	"github.com/anuragxxd/conquest/internal/controller"
	"github.com/anuragxxd/conquest/internal/dispatcher"
	"github.com/anuragxxd/conquest/internal/filer"
	"github.com/anuragxxd/conquest/internal/objstore"
	"github.com/anuragxxd/conquest/internal/reconciler"
	"github.com/anuragxxd/conquest/internal/repository/pg"
	"github.com/anuragxxd/conquest/internal/storage"
	"github.com/anuragxxd/conquest/internal/storagegw"
	"github.com/anuragxxd/conquest/internal/taskpolicy"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	// Subcommand dispatch.
	if len(os.Args) >= 3 && os.Args[1] == "filer" && os.Args[2] == "stage-in" {
		if err := runFilerStageIn(log); err != nil {
			log.Error("stage-in failed", "err", err)
			os.Exit(1)
		}
		os.Exit(0)
	}

	if len(os.Args) >= 3 && os.Args[1] == "filer" && os.Args[2] == "exec" {
		filer.RunExecWrapper(log)
		// RunExecWrapper calls syscall.Exit, so we never reach here.
		os.Exit(0)
	}

	if len(os.Args) >= 3 && os.Args[1] == "runner" && os.Args[2] == "nextflow" {
		if err := runRunnerNextflow(log); err != nil {
			log.Error("runner nextflow failed", "err", err)
			os.Exit(1)
		}
		os.Exit(0)
	}

	if len(os.Args) >= 3 && os.Args[1] == "runner" && os.Args[2] == "snakemake" {
		if err := runRunnerSnakemake(log); err != nil {
			log.Error("runner snakemake failed", "err", err)
			os.Exit(1)
		}
		os.Exit(0)
	}

	if len(os.Args) >= 3 && os.Args[1] == "runner" && os.Args[2] == "wdl" {
		if err := runRunnerWDL(log); err != nil {
			log.Error("runner wdl failed", "err", err)
			os.Exit(1)
		}
		os.Exit(0)
	}

	if err := run(log); err != nil {
		log.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	// Load config.
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	log.Info("starting conquest",
		"addr", cfg.HTTPAddr,
		"bucket", cfg.S3Bucket,
		"namespace", cfg.K8sNamespace,
	)

	// Connect to Postgres.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	pool, err := pgxpool.New(ctx, cfg.PostgresDSN)
	if err != nil {
		return fmt.Errorf("connect postgres: %w", err)
	}
	defer pool.Close()

	if err := pool.Ping(ctx); err != nil {
		return fmt.Errorf("ping postgres: %w", err)
	}
	log.Info("connected to postgres")

	// Repositories.
	runStore := pg.NewRunStore(pool)
	taskStore := pg.NewTaskStore(pool)
	eventStore := pg.NewEventStore(pool)

	// Storage layout.
	layout := storage.Layout{Bucket: cfg.S3Bucket, Version: cfg.LayoutVersion}

	adapters := []adapter.RunAdapter{
		adapter.NewNextflowRunAdapter(adapter.NextflowRunAdapterConfig{
			DefaultRunnerImage:    cfg.RunnerImage,
			RunnerImagesByVersion: cfg.NextflowRunnerImages,
			InternalBaseURL:       cfg.InternalBaseURL,
			S3Endpoint:            cfg.S3Endpoint,
			S3Bucket:              cfg.S3Bucket,
			S3Region:              cfg.S3Region,
		}),
	}
	if cfg.WDLRunnerImage != "" || len(cfg.WDLRunnerImages) > 0 {
		adapters = append(adapters, adapter.NewWDLRunAdapter(adapter.WDLRunAdapterConfig{
			DefaultRunnerImage:    cfg.WDLRunnerImage,
			RunnerImagesByVersion: cfg.WDLRunnerImages,
			InternalBaseURL:       cfg.InternalBaseURL,
			S3Endpoint:            cfg.S3Endpoint,
			S3Bucket:              cfg.S3Bucket,
			S3Region:              cfg.S3Region,
			WorkspaceMode:         cfg.WorkspaceMode,
			AllowExternalImports:  cfg.WDLAllowExternalImports,
		}))
	}
	if cfg.SnakemakeRunnerImage != "" || len(cfg.SnakemakeRunnerImages) > 0 {
		adapters = append(adapters, adapter.NewSnakemakeRunAdapter(adapter.SnakemakeRunAdapterConfig{
			DefaultRunnerImage:    cfg.SnakemakeRunnerImage,
			DefaultTaskImage:      cfg.SnakemakeTaskImage,
			RunnerImagesByVersion: cfg.SnakemakeRunnerImages,
			TaskImagesByVersion:   cfg.SnakemakeTaskImages,
			DefaultJobs:           cfg.SnakemakeDefaultJobs,
			DefaultDiskMB:         cfg.SnakemakeDefaultDiskMB,
			InternalBaseURL:       cfg.InternalBaseURL,
			S3Endpoint:            cfg.S3Endpoint,
			S3Bucket:              cfg.S3Bucket,
			S3Region:              cfg.S3Region,
		}))
	}
	adapterRegistry := adapter.NewRegistry(adapters...)

	// Controller.
	runCtrl := controller.NewRunController(runStore, taskStore, eventStore, layout, adapterRegistry, log)
	runCtrl.SetRunOutputsMaxFiles(cfg.RunOutputsMaxFiles)
	if artifactStore, err := newServerArtifactStore(cfg); err != nil {
		log.Warn("workflow outputs artifact loading disabled", "err", err)
	} else if artifactStore != nil {
		runCtrl.SetArtifactStore(artifactStore)
	}

	// Workspace config is shared between task and run backends.
	wsCfg := k8sbackend.WorkspaceConfig{
		Mode:                       cfg.WorkspaceMode,
		AccessMode:                 cfg.WorkspaceAccessMode,
		StorageClass:               cfg.WorkspaceStorageClass,
		Size:                       cfg.WorkspaceSize,
		S3Bucket:                   cfg.S3Bucket,
		S3Endpoint:                 cfg.S3Endpoint,
		LayoutVersion:              cfg.LayoutVersion,
		StorageSecretName:          cfg.StorageSecretName,
		ObjectFSCSISecretName:      cfg.ObjectFSCSISecretName,
		ObjectFSCSISecretNamespace: cfg.ObjectFSCSISecretNamespace,
	}

	// Pod security is shared between task and run backends.
	podSecurity := k8sbackend.PodSecurityConfig{
		Restricted: cfg.PodSecurity == "restricted",
		RunAsUser:  cfg.PodRunAsUser,
		RunAsGroup: cfg.PodRunAsGroup,
	}

	// Try to create K8s backend (only works inside a K8s cluster).
	var taskBackend *k8sbackend.Backend
	var clientset kubernetes.Interface
	k8sCfg, err := rest.InClusterConfig()
	if err != nil {
		log.Warn("not running in k8s cluster, TES backend disabled", "err", err)
	} else {
		clientset, err = kubernetes.NewForConfig(k8sCfg)
		if err != nil {
			return fmt.Errorf("create k8s client: %w", err)
		}

		backendCfg := k8sbackend.Config{
			Namespace:         cfg.K8sNamespace,
			ConquestImage:     cfg.ConquestImage,
			S3Endpoint:        cfg.S3Endpoint,
			S3Bucket:          cfg.S3Bucket,
			S3Region:          cfg.S3Region,
			ServiceAccount:    cfg.ServiceAccount,
			StorageSecretName: cfg.StorageSecretName,
			ImagePullSecrets:  cfg.ImagePullSecrets,
			Workspace:         wsCfg,
			PodSecurity:       podSecurity,
		}
		taskBackend = k8sbackend.NewBackend(clientset, backendCfg, log)
		log.Info("k8s backend enabled",
			"namespace", cfg.K8sNamespace,
			"conquest_image", cfg.ConquestImage,
			"pod_security", cfg.PodSecurity,
		)
	}

	// Run-level backend (Nextflow runner Jobs).
	var runBackend *k8sbackend.RunBackend
	if clientset != nil {
		runBackendCfg := k8sbackend.RunConfig{
			Namespace:               cfg.K8sNamespace,
			ServiceAccount:          cfg.ServiceAccount,
			StorageSecretName:       cfg.StorageSecretName,
			ImagePullSecrets:        cfg.ImagePullSecrets,
			EphemeralStorageRequest: cfg.RunnerEphemeralStorageRequest,
			EphemeralStorageLimit:   cfg.RunnerEphemeralStorageLimit,
			Workspace:               wsCfg,
			PodSecurity:             podSecurity,
		}
		runBackend = k8sbackend.NewRunBackend(clientset, runBackendCfg, log)
		log.Info("run backend enabled",
			"namespace", cfg.K8sNamespace,
			"internal_base_url", cfg.InternalBaseURL,
		)
	}

	// Task backend: the local Kubernetes backend, wrapped in the routing
	// backend when remote TES endpoints are configured.
	var tasks backend.TaskBackend
	var gateway *storagegw.Gateway
	gatewayID := ""
	if taskBackend != nil {
		tasks = taskBackend
		if cfg.FederationConfigFile != "" {
			fedCfg, err := routing.LoadConfig(cfg.FederationConfigFile)
			if err != nil {
				return err
			}
			gw, storage, err := newStorageGateway(cfg, taskStore, log)
			if err != nil {
				return err
			}
			gateway = gw
			tasks, err = routing.New(fedCfg, taskBackend, runStore, cfg.S3Bucket, storage, log)
			if err != nil {
				return err
			}
			gatewayID = fedCfg.GatewayID
			names := make([]string, len(fedCfg.Endpoints))
			for i, ep := range fedCfg.Endpoints {
				names[i] = ep.Name
			}
			log.Info("task routing enabled",
				"endpoints", names,
				"rules", len(fedCfg.Routing.Rules),
				"client_hints", fedCfg.Routing.ClientHints,
				"gateway_id", gatewayID,
			)
		}
	} else if cfg.FederationConfigFile != "" {
		log.Warn("federation config ignored: no local task backend")
	}

	// Wire backends into the controller.
	if runBackend != nil {
		runCtrl.SetRunBackend(runBackend)
	}
	if tasks != nil {
		runCtrl.SetTaskBackend(tasks)
	}

	// HTTP handlers.
	wesHandler := wes.NewHandler(runCtrl, cfg.WESService)
	tesHandler := tes.NewHandler(runStore, taskStore, eventStore, tasks)
	if gatewayID != "" {
		tesHandler.SetGatewayID(gatewayID)
	}
	tesHandler.SetPolicy(&taskpolicy.Policy{
		Resources: taskpolicy.ResourceLimits{
			DefaultCPUCores: int32(cfg.TaskDefaultCPUCores),
			DefaultRAMGb:    cfg.TaskDefaultRAMGb,
			DefaultDiskGb:   cfg.TaskDefaultDiskGb,
			MaxCPUCores:     int32(cfg.TaskMaxCPUCores),
			MaxRAMGb:        cfg.TaskMaxRAMGb,
			MaxDiskGb:       cfg.TaskMaxDiskGb,
			MinCPUCores:     int32(cfg.TaskMinCPUCores),
			MinRAMGb:        cfg.TaskMinRAMGb,
			MinDiskGb:       cfg.TaskMinDiskGb,
		},
		RejectOnMaxViolation: cfg.TaskRejectOnMaxViolation,
	})

	// Router.
	var extraRoutes []func(chi.Router)
	if gateway != nil {
		extraRoutes = append(extraRoutes, gateway.Routes)
	}
	router := api.NewRouter(wesHandler, tesHandler, extraRoutes...)

	// Start reconcilers if backends are available.
	appCtx, appCancel := context.WithCancel(context.Background())
	defer appCancel()

	recCfg := reconciler.DefaultConfig()
	recCfg.PollInterval = cfg.ReconcilerInterval

	if tasks != nil {
		rec := reconciler.New(taskStore, eventStore, tasks, recCfg, log)
		go rec.Run(appCtx)

		if cfg.AsyncDispatch {
			dispCfg := dispatcher.DefaultConfig()
			dispCfg.Workers = cfg.DispatchWorkers
			dispCfg.MaxAttempts = cfg.DispatchMaxAttempts
			disp := dispatcher.New(taskStore, taskStore, eventStore, tasks, dispCfg, log)
			tesHandler.SetDispatcher(disp)
			go disp.Run(appCtx)
		}
	}

	if runBackend != nil {
		runRec := reconciler.NewRunReconciler(runStore, eventStore, runBackend, recCfg, log)
		runRec.SetWorkspaceCleaner(runBackend.WorkspaceStrategy())
		go runRec.Run(appCtx)
	}

	// HTTP server with graceful shutdown.
	srv := &http.Server{
		Addr:         cfg.HTTPAddr,
		Handler:      router,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 30 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	// Start server in a goroutine.
	errCh := make(chan error, 1)
	go func() {
		log.Info("listening", "addr", cfg.HTTPAddr)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
	}()

	// Wait for interrupt or error.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	select {
	case sig := <-sigCh:
		log.Info("received signal, shutting down", "signal", sig)
	case err := <-errCh:
		return fmt.Errorf("server error: %w", err)
	}

	// Stop reconciler.
	appCancel()

	// Graceful shutdown.
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer shutdownCancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}

	log.Info("server stopped")
	return nil
}

func newServerArtifactStore(cfg *config.Config) (objstore.Client, error) {
	if cfg == nil || strings.TrimSpace(cfg.S3Endpoint) == "" {
		return nil, nil
	}
	accessKey := strings.TrimSpace(os.Getenv("AWS_ACCESS_KEY_ID"))
	secretKey := strings.TrimSpace(os.Getenv("AWS_SECRET_ACCESS_KEY"))
	if accessKey == "" || secretKey == "" {
		return nil, fmt.Errorf("AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY are required")
	}

	useSSL := strings.HasPrefix(cfg.S3Endpoint, "https://")
	cleanEndpoint := strings.TrimPrefix(strings.TrimPrefix(cfg.S3Endpoint, "https://"), "http://")
	return objstore.NewS3Client(objstore.S3Config{
		Endpoint:  cleanEndpoint,
		AccessKey: accessKey,
		SecretKey: secretKey,
		Region:    cfg.S3Region,
		UseSSL:    useSSL,
	})
}

// gatewayStorage gives remote backends gateway URLs and S3 listings.
type gatewayStorage struct {
	*storagegw.Gateway
	lister *objstore.S3Client
}

func (g gatewayStorage) ListPrefix(ctx context.Context, bucket, prefix string) ([]string, error) {
	return g.lister.ListPrefix(ctx, bucket, prefix)
}

// newStorageGateway creates the storage gateway if CONQUEST_STORAGE_GATEWAY_URL
// is set; otherwise it returns nils.
func newStorageGateway(cfg *config.Config, tasks storagegw.TaskLookup, log *slog.Logger) (*storagegw.Gateway, remote.Storage, error) {
	if cfg.StorageGatewayURL == "" {
		return nil, nil, nil
	}
	accessKey := strings.TrimSpace(os.Getenv("AWS_ACCESS_KEY_ID"))
	secretKey := strings.TrimSpace(os.Getenv("AWS_SECRET_ACCESS_KEY"))
	if accessKey == "" || secretKey == "" || cfg.S3Endpoint == "" {
		return nil, nil, fmt.Errorf("storage gateway needs CONQUEST_S3_ENDPOINT, AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY")
	}
	s3Client := func(endpoint string) (*objstore.S3Client, error) {
		return objstore.NewS3Client(objstore.S3Config{
			Endpoint:  strings.TrimPrefix(strings.TrimPrefix(endpoint, "https://"), "http://"),
			AccessKey: accessKey,
			SecretKey: secretKey,
			Region:    cfg.S3Region,
			UseSSL:    strings.HasPrefix(endpoint, "https://"),
		})
	}
	public := cfg.S3PublicEndpoint
	if public == "" {
		public = cfg.S3Endpoint
	}
	presigner, err := s3Client(public)
	if err != nil {
		return nil, nil, fmt.Errorf("storage gateway presign client: %w", err)
	}
	lister, err := s3Client(cfg.S3Endpoint)
	if err != nil {
		return nil, nil, fmt.Errorf("storage gateway S3 client: %w", err)
	}
	gw, err := storagegw.New(storagegw.Config{
		PublicURL: cfg.StorageGatewayURL,
		Secret:    []byte(cfg.StorageGatewaySecret),
		Buckets:   []string{cfg.S3Bucket},
	}, tasks, presigner, log)
	if err != nil {
		return nil, nil, err
	}
	log.Info("storage gateway enabled", "public_url", cfg.StorageGatewayURL, "s3_public_endpoint", public)
	return gw, gatewayStorage{Gateway: gw, lister: lister}, nil
}
