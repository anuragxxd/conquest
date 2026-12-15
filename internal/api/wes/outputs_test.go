package wes

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/anuragxxd/conquest/internal/controller"
	"github.com/anuragxxd/conquest/internal/domain"
	"github.com/anuragxxd/conquest/internal/objstore"
	"github.com/anuragxxd/conquest/internal/storage"
)

type outputRuns struct{ wesRunStoreStub }

func (outputRuns) Get(_ context.Context, id string) (*domain.Run, error) {
	return &domain.Run{RunID: id, WorkflowEngine: "nextflow", State: domain.StateComplete}, nil
}

type outputStore struct {
	objstore.Client
	stall bool
}

const outputName = "counts/s 1#?%2F+.tsv"

func (s outputStore) ListObjects(ctx context.Context, _, prefix string, fn func(objstore.ObjectInfo) bool) error {
	fn(objstore.ObjectInfo{Key: prefix + outputName, Size: 42})
	if s.stall {
		<-ctx.Done()
		return ctx.Err()
	}
	return nil
}

func getOutputRun(t *testing.T, store outputStore) RunLog {
	t.Helper()
	ctrl := controller.NewRunController(&outputRuns{}, nil, nil, storage.Layout{Bucket: "conquest", Version: "v1"}, nil, slog.Default())
	ctrl.SetArtifactStore(store)
	router := chi.NewRouter()
	(&Handler{ctrl: ctrl}).Routes(router)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/ga4gh/wes/v1/runs/run-123", nil))
	var run RunLog
	if err := json.Unmarshal(rec.Body.Bytes(), &run); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK || run.RunID != "run-123" || run.State != domain.StateComplete {
		t.Fatalf("unexpected response: %d %s", rec.Code, rec.Body)
	}
	return run
}

func TestRunOutputURI(t *testing.T) {
	run := getOutputRun(t, outputStore{})
	var listing controller.OutputListing
	if err := json.Unmarshal(run.Outputs, &listing); err != nil {
		t.Fatal(err)
	}
	if len(listing.Files) != 1 || listing.Files[0].Path != outputName {
		t.Fatalf("unexpected listing: %s", run.Outputs)
	}
	u, err := url.Parse(listing.Files[0].URL)
	if err != nil || u.Path != "/v1/workflow-runs/run-123/outputs/"+outputName || u.Fragment != "" || u.RawQuery != "" {
		t.Fatalf("S3 URI did not round-trip: %v, %v", u, err)
	}
}

func TestSlowListingReturnsRunWithoutPartialOutputs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		run := getOutputRun(t, outputStore{stall: true})
		if time.Since(start) >= 30*time.Second || len(run.Outputs) != 0 {
			t.Fatalf("after %v got outputs %s", time.Since(start), run.Outputs)
		}
	})
}
