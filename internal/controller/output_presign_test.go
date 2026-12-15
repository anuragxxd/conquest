package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/anuragxxd/conquest/internal/domain"
)

type outputSignerStub struct {
	keys []string
}

func (s *outputSignerStub) Presign(_ context.Context, method, bucket, key string, _ time.Duration) (*url.URL, error) {
	s.keys = append(s.keys, method+" "+bucket+"/"+key)
	if strings.HasSuffix(key, "/a.txt") {
		return nil, errors.New("failed request: ?X-Amz-Signature=secret")
	}
	return &url.URL{Scheme: "https", Host: "downloads.example.org", Path: "/" + key}, nil
}

func TestOutputPresignScope(t *testing.T) {
	const root = "conquest/v1/workflow-runs/run-123/outputs/"
	for _, tc := range []struct {
		name, location, version, file string
		sign                          bool
	}{
		{"managed", root, "v1", "counts/s 1#.tsv", true},
		{"stored version", "conquest/v0/workflow-runs/run-123/outputs/", "v0", "out", true},
		{"wrong version", root, "v0", "out", false},
		{"foreign bucket", "other/v1/workflow-runs/run-123/outputs/", "v1", "out", false},
		{"another run", "conquest/v1/workflow-runs/run-1234/outputs/", "v1", "out", false},
		{"logs", "conquest/v1/workflow-runs/run-123/logs/", "v1", "out", false},
		{"traversal", root, "v1", "../logs/log", false},
		{"ambiguous", root, "v1", "sub//out", false},
		{"backslash", root, "v1", "..\\logs\\log", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := &domain.Run{RunID: "run-123", WorkflowEngine: "snakemake", State: domain.StateComplete, OutputPrefix: "s3://" + tc.location, LayoutVersion: tc.version}
			ctrl := newOutputsTestController(run, &artifactStoreStub{objects: map[string][]byte{tc.location + tc.file: []byte("data")}})
			signer := &outputSignerStub{}
			ctrl.SetOutputPresigner(signer, time.Minute)
			result, err := ctrl.GetRun(t.Context(), run.RunID)
			if err != nil {
				t.Fatal(err)
			}
			var listing OutputListing
			if err := json.Unmarshal(result.Outputs, &listing); err != nil || len(listing.Files) != 1 || listing.Files[0].Size != 4 {
				t.Fatalf("missing output metadata: %s", result.Outputs)
			}
			if tc.sign {
				if len(signer.keys) != 1 || signer.keys[0] != http.MethodGet+" "+tc.location+tc.file || listing.Files[0].DownloadURL == "" {
					t.Fatalf("expected GET for original key, got %v", signer.keys)
				}
			} else if len(signer.keys) != 0 || bytes.Contains(result.Outputs, []byte("download_url")) {
				t.Errorf("unexpected signature for %v", signer.keys)
			}
		})
	}
}

func TestPresignFailureKeepsListings(t *testing.T) {
	run := &domain.Run{RunID: "run-123", WorkflowEngine: "nextflow", State: domain.StateComplete}
	ctrl := newOutputsTestController(run, &artifactStoreStub{objects: outputObjects()})
	var logs bytes.Buffer
	ctrl.log = slog.New(slog.NewTextHandler(&logs, nil))
	signer := &outputSignerStub{}
	ctrl.SetOutputPresigner(signer, time.Minute)
	ctrl.SetRunOutputsMaxFiles(2)
	result, err := ctrl.GetRun(t.Context(), run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	var listing OutputListing
	if err := json.Unmarshal(result.Outputs, &listing); err != nil {
		t.Fatal(err)
	}
	if len(signer.keys) != 2 || len(listing.Files) != 2 || !listing.Truncated || listing.Files[0].DownloadURL != "" || listing.Files[0].URL == "" || listing.Files[1].DownloadURL == "" {
		t.Fatalf("unexpected listing after one signing failure: %s", result.Outputs)
	}
	if strings.Contains(logs.String(), "secret") || bytes.Contains(result.Outputs, []byte("secret")) {
		t.Fatal("exposed signing error")
	}
}
