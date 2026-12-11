package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"
)

func healthServer(t *testing.T, service string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/health" {
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		writeAnalysisResponse(t, w, http.StatusOK, 0, "ok", map[string]any{"status": "ok", "service": service})
	}))
}

func testPortOf(t *testing.T, raw string) int {
	t.Helper()
	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(parsed.Port())
	if err != nil {
		t.Fatal(err)
	}
	return port
}

// 只有 /api/health 应答的节点才算装了对应服务；不可达节点两个角色都标为不可用。
func TestProbeVideoAnalysisNodes(t *testing.T) {
	scene := healthServer(t, "scenes")
	defer scene.Close()
	structure := healthServer(t, "structure")
	defer structure.Close()

	nodes := []ComputeNode{
		{ID: "n1", Name: "书房", Address: "127.0.0.1", Status: "online", Profile: "jetson-orin"},
		{ID: "n2", Name: "客厅", Address: "127.0.0.2", Status: "online", Profile: "arm64-cpu"},
	}
	got := ProbeVideoAnalysisNodes(context.Background(), nodes,
		testPortOf(t, scene.URL), testPortOf(t, structure.URL), time.Second)
	if len(got) != 2 {
		t.Fatalf("candidates = %d", len(got))
	}
	if !got[0].SceneOK || !got[0].StructureOK {
		t.Fatalf("node 1 should serve both roles: %+v", got[0])
	}
	if got[0].SceneURL != "http://127.0.0.1:"+strconv.Itoa(testPortOf(t, scene.URL)) {
		t.Fatalf("scene URL = %q", got[0].SceneURL)
	}
	if got[1].SceneOK || got[1].StructureOK {
		t.Fatalf("node 2 should be unreachable: %+v", got[1])
	}
	if got[1].SceneError == "" {
		t.Fatal("node 2 should record a probe error")
	}
}

// 没装服务的节点返回 404，必须判为不可用。
func TestProbeVideoAnalysisNodesRejectsNonHealthResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	got := ProbeVideoAnalysisNodes(context.Background(),
		[]ComputeNode{{ID: "n1", Address: "127.0.0.1"}},
		testPortOf(t, server.URL), testPortOf(t, server.URL), time.Second)
	if got[0].SceneOK || got[0].StructureOK {
		t.Fatalf("non-health response must be unavailable: %+v", got[0])
	}
}

// 主节点单独探测必须只看传入的地址：地址不通就报错，不能借用其他节点的成功结果。
func TestCheckAnalysisHealthProbesOnlyGivenAddress(t *testing.T) {
	alive := healthServer(t, "scenes")
	defer alive.Close()

	if _, err := CheckAnalysisHealth(context.Background(), alive.URL, true, time.Second); err != nil {
		t.Fatalf("alive address should be ok: %v", err)
	}
	dead := "http://127.0.0.2:" + strconv.Itoa(testPortOf(t, alive.URL))
	if _, err := CheckAnalysisHealth(context.Background(), dead, true, time.Second); err == nil {
		t.Fatal("unreachable address must report an error")
	}
	if _, err := CheckAnalysisHealth(context.Background(), alive.URL, false, time.Second); err != nil {
		t.Fatalf("structure role should be ok: %v", err)
	}
}

// 自管部署的端口由 Scheduler 分配，候选必须直接用部署端点，不能按默认端口拼。
func TestProbeDeploymentCandidatesUsesEndpoint(t *testing.T) {
	scene := healthServer(t, "scene-detection")
	t.Cleanup(scene.Close)
	structure := healthServer(t, "structure")
	t.Cleanup(structure.Close)

	candidates := ProbeDeploymentCandidates(context.Background(), []DeploymentEndpoint{
		{ID: "dep-scene", NodeID: "node-1", Name: "192 orin nx", Profile: "jetson-orin", Role: DeploymentRoleScene, Endpoint: scene.URL},
		{ID: "dep-structure", NodeID: "node-1", Name: "192 orin nx", Profile: "jetson-orin", Role: DeploymentRoleStructure, Endpoint: structure.URL},
	}, 2*time.Second)

	if len(candidates) != 2 {
		t.Fatalf("candidates = %d, want 2", len(candidates))
	}
	if candidates[0].SceneURL != scene.URL || !candidates[0].SceneOK {
		t.Fatalf("scene candidate = %+v, want ok on %s", candidates[0], scene.URL)
	}
	if candidates[0].StructureURL != "" || candidates[0].StructureOK {
		t.Fatalf("scene candidate must not probe structure: %+v", candidates[0])
	}
	if candidates[1].StructureURL != structure.URL || !candidates[1].StructureOK {
		t.Fatalf("structure candidate = %+v, want ok on %s", candidates[1], structure.URL)
	}
}

// 未运行的部署、Worker 角色、空端点都不进候选。
func TestProbeDeploymentCandidatesSkipsUnusable(t *testing.T) {
	candidates := ProbeDeploymentCandidates(context.Background(), []DeploymentEndpoint{
		{ID: "dep-worker", Role: DeploymentRoleWorker, Endpoint: "http://127.0.0.1:1"},
		{ID: "dep-empty", Role: DeploymentRoleScene, Endpoint: ""},
	}, time.Second)
	if len(candidates) != 0 {
		t.Fatalf("candidates = %+v, want none", candidates)
	}
}
