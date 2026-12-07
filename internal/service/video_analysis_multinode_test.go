package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// structureNode 启动一个最小的 structure 节点：接受提交并回读同一 job。
func structureNode(t *testing.T, jobID string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/video/structure/jobs":
			writeAnalysisResponse(t, w, http.StatusOK, 0, "ok", map[string]any{
				"job_id": jobID, "status": "queued", "poll_url": "/api/v2/video/structure/jobs/" + jobID,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/video/structure/jobs/"+jobID:
			writeAnalysisResponse(t, w, http.StatusOK, 0, "ok", map[string]any{
				"job_id": jobID, "status": "succeeded",
				"result": map[string]any{"video_hash": "hash-1"},
			})
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

// 提交失败要换下一个候选节点，并且轮询回到实际接受 job 的那个节点。
func TestStructureSubmitFailsOverToNextNode(t *testing.T) {
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer broken.Close()
	healthy := structureNode(t, "structure-2")
	defer healthy.Close()

	client, err := NewVideoAnalysisClient(nil, []string{broken.URL, healthy.URL}, nil)
	if err != nil {
		t.Fatal(err)
	}
	job, err := client.SubmitStructureJob(context.Background(), "", StructureJobRequest{
		VideoPath: "http://nowen-video:8080/internal/video-analysis/source/1", DetectJobID: "detect-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if job.BaseURL != healthy.URL {
		t.Fatalf("base URL = %q, want %q", job.BaseURL, healthy.URL)
	}
	if _, err := client.GetStructureJob(context.Background(), job.BaseURL, job.JobID); err != nil {
		t.Fatalf("poll on recorded node: %v", err)
	}
}

// 两个节点都可用时，连续提交应分摊到不同节点（轮转）。
func TestStructureSubmitRotatesAcrossNodes(t *testing.T) {
	first := structureNode(t, "structure-a")
	defer first.Close()
	second := structureNode(t, "structure-b")
	defer second.Close()

	client, err := NewVideoAnalysisClient(nil, []string{first.URL, second.URL}, nil)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for i := 0; i < 4; i++ {
		job, submitErr := client.SubmitStructureJob(context.Background(), "", StructureJobRequest{
			VideoPath: "http://nowen-video:8080/internal/video-analysis/source/1", DetectJobID: "detect-1",
		})
		if submitErr != nil {
			t.Fatal(submitErr)
		}
		seen[job.BaseURL] = true
	}
	if len(seen) != 2 {
		t.Fatalf("expected both nodes to receive jobs, got %v", seen)
	}
}

// 历史任务没有记录节点地址时，回退到第一个候选节点。
func TestStructurePollFallsBackToPrimaryNode(t *testing.T) {
	primary := structureNode(t, "structure-legacy")
	defer primary.Close()

	client, err := NewVideoAnalysisClient(nil, []string{primary.URL}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.GetStructureJob(context.Background(), "", "structure-legacy"); err != nil {
		t.Fatal(err)
	}
}

func TestVideoAnalysisClientRejectsEmptyCandidates(t *testing.T) {
	client, err := NewVideoAnalysisClient(nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.SubmitStructureJob(context.Background(), "", StructureJobRequest{
		VideoPath: "http://nowen-video:8080/x", DetectJobID: "detect-1",
	}); err == nil {
		t.Fatal("expected error when no candidate node is configured")
	}
}

// 带 detect_job_id 时，structure 候选里与 detect 同主机的节点必须排在最前。
func TestTryOrderPrefersDetectHost(t *testing.T) {
	bases, err := normalizeAnalysisBaseURLs([]string{"http://node-a:8911", "http://node-b:8911"})
	if err != nil {
		t.Fatal(err)
	}
	ordered := tryOrder(0, &bases, "http://node-b:8910")
	if len(ordered) != 2 || ordered[0].Hostname() != "node-b" || ordered[1].Hostname() != "node-a" {
		t.Fatalf("order = %v", ordered)
	}
	// 没有同主机候选时退回轮转顺序。
	ordered = tryOrder(0, &bases, "http://node-c:8910")
	if len(ordered) != 2 || ordered[0].Hostname() != "node-a" {
		t.Fatalf("fallback order = %v", ordered)
	}
}

// 每个候选节点都要收到「从它那个方向可达」的媒体源地址，而不是同一个地址。
func TestSubmitStructureUsesPerNodeMediaURL(t *testing.T) {
	var got []string
	var mu struct{ sync.Mutex }
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request StructureJobRequest
		_ = json.NewDecoder(r.Body).Decode(&request)
		mu.Lock()
		got = append(got, request.VideoPath)
		mu.Unlock()
		writeAnalysisResponse(t, w, http.StatusOK, 0, "ok", map[string]any{
			"job_id": "structure-1", "status": "queued", "poll_url": "/api/v2/video/structure/jobs/structure-1",
		})
	}))
	defer server.Close()

	client, err := NewVideoAnalysisClient(nil, []string{server.URL}, nil)
	if err != nil {
		t.Fatal(err)
	}
	client.SetMediaURLResolver(func(targetBase, original string) string {
		return original + "?seen_by=" + targetBase
	})
	if _, err := client.SubmitStructureJob(context.Background(), "", StructureJobRequest{
		VideoPath: "http://nowen-video:8080/internal/video-analysis/source/1", DetectJobID: "detect-1",
	}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 || !strings.HasSuffix(got[0], "?seen_by="+server.URL) {
		t.Fatalf("video path = %v", got)
	}
}
