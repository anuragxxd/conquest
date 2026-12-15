package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/anuragxxd/conquest/internal/api/wes"
	"github.com/anuragxxd/conquest/internal/config"
	"github.com/anuragxxd/conquest/internal/controller"
	"github.com/anuragxxd/conquest/internal/domain"
	"github.com/anuragxxd/conquest/internal/repository"
	"github.com/anuragxxd/conquest/internal/storage"
)

type completedRuns struct{ repository.RunStore }

func (completedRuns) Get(_ context.Context, id string) (*domain.Run, error) {
	return &domain.Run{RunID: id, WorkflowEngine: "nextflow", State: domain.StateComplete}, nil
}

func TestWESDownloadURL(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test-secret")
	const key = "v1/workflow-runs/run-123/outputs/s 1#?%2F+.tsv"
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("list-type") != "2" {
			t.Errorf("unexpected S3 request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/xml")
		if _, err := fmt.Fprintf(w, `<ListBucketResult><Name>conquest</Name><Contents><Key>%s</Key><Size>42</Size></Contents></ListBucketResult>`, key); err != nil {
			t.Error(err)
		}
	}))
	defer store.Close()
	for _, tc := range []struct {
		name                 string
		enabled              bool
		public, wantEndpoint string
	}{
		{"disabled", false, "https://downloads.example.org", ""},
		{"public", true, "https://downloads.example.org", "https://downloads.example.org"},
		{"fallback", true, "", store.URL},
		{"unavailable", true, "https://downloads.example.org/bad/path", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{
				S3Endpoint: store.URL, S3PublicEndpoint: tc.public, S3Region: "us-east-1",
				RunOutputsMaxFiles: 1, OutputPresignEnabled: tc.enabled, OutputPresignExpiry: 2 * time.Minute,
			}
			ctrl := controller.NewRunController(completedRuns{}, nil, nil, storage.Layout{Bucket: "conquest"}, nil, slog.Default())
			configureRunOutputs(ctrl, cfg, slog.Default())
			router := chi.NewRouter()
			wes.NewHandler(ctrl, config.WESService{}).Routes(router)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/ga4gh/wes/v1/runs/run-123", nil))
			var body struct {
				Outputs controller.OutputListing `json:"outputs"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusOK || len(body.Outputs.Files) != 1 {
				t.Fatalf("expected run with one file, status %d, err=%v", rec.Code, err)
			}
			f := body.Outputs.Files[0]
			if f.URL != "s3://conquest/v1/workflow-runs/run-123/outputs/s%201%23%3F%252F+.tsv" {
				t.Fatalf("unexpected S3 URI: %s", f.URL)
			}
			if tc.wantEndpoint == "" {
				if f.DownloadURL != "" {
					t.Error("unexpected download URL")
				}
				return
			}
			u, err := url.Parse(f.DownloadURL)
			if err != nil || u.Scheme+"://"+u.Host != tc.wantEndpoint || u.Path != "/conquest/"+key || u.Fragment != "" {
				t.Fatal("incorrect download endpoint or key")
			}
			if u.Query().Get("X-Amz-Expires") != "120" || u.Query().Get("X-Amz-Signature") == "" {
				t.Error("missing signature or incorrect expiry")
			}
			if rec.Header().Get("Cache-Control") != "private, no-store" {
				t.Error("signed response must not be cached")
			}
		})
	}
}
