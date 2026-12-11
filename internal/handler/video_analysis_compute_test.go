package handler

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/nowen-video/nowen-video/internal/config"
	"github.com/nowen-video/nowen-video/internal/service"
	"go.uber.org/zap"
)

// fakeSchedulerState 调整假调度器的行为；零值即默认行为。
type fakeSchedulerState struct {
	// CreateState 是 POST /backend-deployments 返回的状态，默认 pending。
	CreateState string
	// DetailState 是 GET /backend-deployments/{id} 返回的状态，默认 running。
	DetailState string
	// StartCalls 记录 start 被调用的次数。
	StartCalls int
	// Endpoint 是部署详情返回的地址，默认 http://node:42080。
	Endpoint string
	// LastDeploy 记录最后一次 POST /backend-deployments 的请求体。
	LastDeploy map[string]any
	// DetailRole 是部署详情 config.role 的值；空表示 Worker。
	DetailRole string
	// ListItems 覆盖 GET /backend-deployments 的 items；为空时用默认的三条。
	ListItems []map[string]any
}

// fakeSchedulerForHandler 提供 executors / deployments / worker 操作，供管理接口测试使用。
func fakeSchedulerForHandler(t *testing.T, executors []map[string]any, opts ...*fakeSchedulerState) *httptest.Server {
	t.Helper()
	state := &fakeSchedulerState{}
	if len(opts) > 0 && opts[0] != nil {
		state = opts[0]
	}
	if state.CreateState == "" {
		state.CreateState = "pending"
	}
	if state.DetailState == "" {
		state.DetailState = "running"
	}
	if state.Endpoint == "" {
		state.Endpoint = "http://node:42080"
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/scheduler/api/v1")
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && path == "/executors":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": "OK", "data": executors})
		case r.Method == http.MethodGet && path == "/backend-deployments":
			items := state.ListItems
			if len(items) == 0 {
				items = []map[string]any{
					{"id": "dep-1", "target_id": "node-b", "profile": "jetson-orin", "state": "stopped", "endpoint": "", "image": "localhost/v-cine-worker:orin"},
					{"id": "dep-removed", "target_id": "node-b", "profile": "jetson-orin", "state": "removed", "endpoint": "", "image": "localhost/v-cine-worker:dev"},
					{"id": "dep-deleting", "target_id": "node-b", "profile": "jetson-orin", "state": "deleting", "endpoint": "", "image": "localhost/v-cine-worker:dev"},
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": "OK", "data": map[string]any{"items": items}})
		case r.Method == http.MethodGet && path == "/managed-nodes":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": "OK", "data": map[string]any{"items": []map[string]any{
				{"id": "node-b", "name": "客厅", "address": "10.0.0.6", "profile": "jetson-orin", "compatible_profiles": []string{"jetson-orin"}},
			}, "can_manage": false}})
		case r.Method == http.MethodGet && strings.HasPrefix(path, "/backend-deployment-access/"):
			_ = json.NewEncoder(w).Encode(map[string]any{"code": "OK", "data": map[string]any{
				"automatic": true, "images": map[string]string{"jetson-orin": "localhost/v-cine-worker:orin"},
			}})
		case r.Method == http.MethodPost && path == "/backend-deployments":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			state.LastDeploy = body
			target, _ := body["target"].(map[string]any)
			_ = json.NewEncoder(w).Encode(map[string]any{"code": "OK", "data": map[string]any{
				"id": "dep-new", "target_id": target["id"], "profile": target["profile"], "state": state.CreateState,
			}})
		case r.Method == http.MethodGet && strings.HasPrefix(path, "/backend-deployments/") && !strings.HasSuffix(path, "/models"):
			id := strings.TrimPrefix(path, "/backend-deployments/")
			detail := map[string]any{"id": id, "profile": "jetson-orin", "state": state.DetailState, "endpoint": state.Endpoint}
			if state.DetailRole != "" {
				detail["config"] = map[string]any{"role": state.DetailRole}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": "OK", "data": detail})
		case r.Method == http.MethodGet && strings.HasPrefix(path, "/backend-deployments/") && strings.HasSuffix(path, "/models"):
			_ = json.NewEncoder(w).Encode(map[string]any{"code": "OK", "data": map[string]any{"items": []map[string]any{
				{"executor_id": "v-cine.structure.node-b", "task_type": "video.structure", "node_id": "node-b"},
			}}})
		case r.Method == http.MethodPost && strings.HasPrefix(path, "/backend-deployments/") && (strings.HasSuffix(path, "/start") || strings.HasSuffix(path, "/stop")):
			if strings.HasSuffix(path, "/start") {
				state.StartCalls++
			}
			id := strings.TrimSuffix(strings.TrimPrefix(path, "/backend-deployments/"), "/start")
			_ = json.NewEncoder(w).Encode(map[string]any{"code": "OK", "data": map[string]any{"id": id, "state": "pending"}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func newComputeSchedulerTestRouter(h *VideoAnalysisHandler) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/compute-scheduler", h.GetComputeSchedulerSettings)
	r.PUT("/compute-scheduler", h.UpdateComputeSchedulerSettings)
	r.POST("/compute-scheduler/workers/:id/start", h.StartComputeWorker)
	r.POST("/compute-scheduler/workers/:id/stop", h.StopComputeWorker)
	r.GET("/compute-scheduler/nodes", h.ComputeNodes)
	r.GET("/video-analysis/available-nodes", h.AvailableNodes)
	r.POST("/compute-scheduler/nodes/deploy", h.DeployComputeWorker)
	r.POST("/compute-scheduler/nodes/:id/check", h.CheckComputeWorker)
	r.DELETE("/compute-scheduler/nodes/:id", h.DeleteComputeWorker)
	return r
}

func TestComputeSchedulerSettingsNeverLeakToken(t *testing.T) {
	cfg := &config.Config{}
	cfg.SetSaveDir(t.TempDir())
	cfg.ComputeScheduler = config.ComputeSchedulerConfig{
		Enabled:      true,
		BaseURL:      "http://v-scheduler:8080/scheduler/api/v1",
		Token:        "svc-secret-token-value",
		WorkerImages: map[string]string{"jetson-orin": "localhost/v-cine-worker:orin"},
	}
	h := NewVideoAnalysisHandler(nil, nil, cfg, zap.NewNop().Sugar())
	r := newComputeSchedulerTestRouter(h)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/compute-scheduler", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "svc-secret-token-value") {
		t.Fatalf("response leaked the token: %s", w.Body.String())
	}
	var resp struct {
		Data computeSchedulerSettingsView `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.Data.Enabled || !resp.Data.TokenSet || resp.Data.BaseURL == "" {
		t.Fatalf("unexpected view: %+v", resp.Data)
	}
	if resp.Data.WorkerImages["jetson-orin"] != "localhost/v-cine-worker:orin" {
		t.Fatalf("worker_images = %+v", resp.Data.WorkerImages)
	}
}

func TestComputeSchedulerUpdatePersistsAndKeepsToken(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{}
	cfg.SetSaveDir(dir)
	cfg.ComputeScheduler = config.ComputeSchedulerConfig{
		BaseURL: "http://old:8080/scheduler/api/v1",
		Token:   "svc-existing-token",
	}
	h := NewVideoAnalysisHandler(nil, nil, cfg, zap.NewNop().Sugar())
	r := newComputeSchedulerTestRouter(h)

	body := map[string]any{
		"enabled":  true,
		"base_url": "http://new:8080/scheduler/api/v1",
	}
	encoded, _ := json.Marshal(body)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/compute-scheduler", bytes.NewReader(encoded)))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", w.Code, w.Body.String())
	}
	saved := cfg.ComputeSchedulerSnapshot()
	if !saved.Enabled || saved.BaseURL != "http://new:8080/scheduler/api/v1" {
		t.Fatalf("saved config = %+v", saved)
	}
	if saved.Token != "svc-existing-token" {
		t.Fatalf("token changed to %q, want it preserved when the request omits it", saved.Token)
	}
	if h.computeScheduler == nil || h.computeScheduler.Config().BaseURL != "http://new:8080/scheduler/api/v1" {
		t.Fatal("runtime scheduler client was not hot-updated")
	}
}

func TestComputeSchedulerUpdateAllowsConnectionFirst(t *testing.T) {
	cfg := &config.Config{}
	cfg.SetSaveDir(t.TempDir())
	h := NewVideoAnalysisHandler(nil, nil, cfg, zap.NewNop().Sugar())
	r := newComputeSchedulerTestRouter(h)

	// 先保存连接（未指派 executor）是允许的：用户随后去节点管理部署并指派。
	encoded, _ := json.Marshal(map[string]any{"enabled": true, "base_url": "http://host/x"})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/compute-scheduler", bytes.NewReader(encoded)))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 body = %s", w.Code, w.Body.String())
	}
	// 缺少地址仍然拒绝。
	encoded, _ = json.Marshal(map[string]any{"enabled": true, "base_url": ""})
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/compute-scheduler", bytes.NewReader(encoded)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (missing base url)", w.Code)
	}
}

func TestComputeSchedulerWorkerStartStop(t *testing.T) {
	server := fakeSchedulerForHandler(t, []map[string]any{
		{"id": "v-cine.scene", "contract_version": "1", "task_type": "video.scene", "node_id": "node-a"},
	})
	cfg := &config.Config{}
	cfg.SetSaveDir(t.TempDir())
	h := NewVideoAnalysisHandler(nil, nil, cfg, zap.NewNop().Sugar())
	r := newComputeSchedulerTestRouter(h)
	if h.computeScheduler != nil {
		t.Fatal("expected no scheduler client before saving config")
	}

	// 未保存配置时给出可读提示，而不是空指针。
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/compute-scheduler/workers/dep-1/start", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", w.Code)
	}

	encoded, _ := json.Marshal(map[string]any{
		"enabled":  true,
		"base_url": server.URL + "/scheduler/api/v1",
		"token":    "svc-token",
	})
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/compute-scheduler", bytes.NewReader(encoded)))
	if w.Code != http.StatusOK {
		t.Fatalf("save status = %d body = %s", w.Code, w.Body.String())
	}

	for _, action := range []string{"start", "stop"} {
		w = httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/compute-scheduler/workers/dep-1/"+action, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("%s status = %d body = %s", action, w.Code, w.Body.String())
		}
	}
}

func TestComputeNodesPanelReturnsNodesWorkersAndAccess(t *testing.T) {
	server := fakeSchedulerForHandler(t, []map[string]any{
		{"id": "v-cine.structure.node-b", "contract_version": "1", "task_type": "video.structure", "node_id": "node-b"},
	})
	cfg := &config.Config{}
	cfg.SetSaveDir(t.TempDir())
	h := NewVideoAnalysisHandler(nil, nil, cfg, zap.NewNop().Sugar())
	r := newComputeSchedulerTestRouter(h)

	// 先保存配置，建立运行时客户端。
	encoded, _ := json.Marshal(map[string]any{
		"enabled":  true,
		"base_url": server.URL + "/scheduler/api/v1",
		"token":    "svc-token",
	})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/compute-scheduler", bytes.NewReader(encoded)))
	if w.Code != http.StatusOK {
		t.Fatalf("save status = %d body = %s", w.Code, w.Body.String())
	}

	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/compute-scheduler/nodes", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("nodes status = %d body = %s", w.Code, w.Body.String())
	}
	var resp struct {
		Data struct {
			AppID string `json:"app_id"`
			Nodes []struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"nodes"`
			Workers []struct {
				ID        string `json:"id"`
				Executors []struct {
					ExecutorID string `json:"executor_id"`
				} `json:"executors"`
			} `json:"workers"`
			Access struct {
				Images map[string]string `json:"images"`
			} `json:"access"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Data.AppID == "" || len(resp.Data.Nodes) != 1 || resp.Data.Nodes[0].Name != "客厅" {
		t.Fatalf("panel data = %+v", resp.Data)
	}
	if len(resp.Data.Workers) != 1 || len(resp.Data.Workers[0].Executors) != 1 {
		t.Fatalf("workers = %+v", resp.Data.Workers)
	}
	if resp.Data.Access.Images["jetson-orin"] != "localhost/v-cine-worker:orin" {
		t.Fatalf("access images = %+v", resp.Data.Access.Images)
	}
}

func TestDeployComputeWorkerUsesAuthorizedImageOrRejects(t *testing.T) {
	server := fakeSchedulerForHandler(t, []map[string]any{
		{"id": "v-cine.scene.node-b", "contract_version": "1", "task_type": "video.scene", "node_id": "node-b"},
	})
	cfg := &config.Config{}
	cfg.SetSaveDir(t.TempDir())
	h := NewVideoAnalysisHandler(nil, nil, cfg, zap.NewNop().Sugar())
	r := newComputeSchedulerTestRouter(h)

	encoded, _ := json.Marshal(map[string]any{
		"enabled":  true,
		"base_url": server.URL + "/scheduler/api/v1",
		"token":    "svc-token",
	})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/compute-scheduler", bytes.NewReader(encoded)))
	if w.Code != http.StatusOK {
		t.Fatalf("save status = %d body = %s", w.Code, w.Body.String())
	}

	// 未配置镜像且授权清单里有该 Profile → 使用授权镜像部署成功。
	body, _ := json.Marshal(map[string]any{"node_id": "node-b", "profile": "jetson-orin"})
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/compute-scheduler/nodes/deploy", bytes.NewReader(body)))
	if w.Code != http.StatusOK {
		t.Fatalf("deploy status = %d body = %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "dep-new") {
		t.Fatalf("deploy body = %s", w.Body.String())
	}

	// 未授权 Profile 且没有配置镜像 → 400 并给可读原因。
	body, _ = json.Marshal(map[string]any{"node_id": "node-z", "profile": "amd-cuda"})
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/compute-scheduler/nodes/deploy", bytes.NewReader(body)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 body = %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "镜像") {
		t.Fatalf("body = %s, want a readable image hint", w.Body.String())
	}
}

func TestComputeSchedulerPersistsDefaultWorkerImages(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{}
	cfg.SetSaveDir(dir)
	h := NewVideoAnalysisHandler(nil, nil, cfg, zap.NewNop().Sugar())
	r := newComputeSchedulerTestRouter(h)

	encoded, _ := json.Marshal(map[string]any{
		"enabled":       true,
		"base_url":      "http://host/scheduler/api/v1",
		"worker_images": map[string]string{"jetson-orin": "localhost/v-cine-worker:orin", "": "ignored"},
	})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/compute-scheduler", bytes.NewReader(encoded)))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", w.Code, w.Body.String())
	}
	saved := cfg.ComputeSchedulerSnapshot()
	if saved.WorkerImages["jetson-orin"] != "localhost/v-cine-worker:orin" {
		t.Fatalf("worker images = %+v", saved.WorkerImages)
	}
	if _, ok := saved.WorkerImages[""]; ok {
		t.Fatal("empty profile key must be dropped")
	}

	// 读取接口要回传默认镜像，供部署表单预填。
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/compute-scheduler", nil))
	if !strings.Contains(w.Body.String(), "localhost/v-cine-worker:orin") {
		t.Fatalf("settings body = %s, want worker_images", w.Body.String())
	}
}

func TestDeployComputeWorkerRejectsBareImageName(t *testing.T) {
	server := fakeSchedulerForHandler(t, nil)
	cfg := &config.Config{}
	cfg.SetSaveDir(t.TempDir())
	h := NewVideoAnalysisHandler(nil, nil, cfg, zap.NewNop().Sugar())
	r := newComputeSchedulerTestRouter(h)

	encoded, _ := json.Marshal(map[string]any{
		"enabled":  true,
		"base_url": server.URL + "/scheduler/api/v1",
		"token":    "svc-token",
	})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/compute-scheduler", bytes.NewReader(encoded)))
	if w.Code != http.StatusOK {
		t.Fatalf("save status = %d body = %s", w.Code, w.Body.String())
	}

	// V-Scheduler 要求镜像带仓库段；裸名字会在调度器侧变成 422 INVALID_REQUEST。
	body, _ := json.Marshal(map[string]any{
		"node_id": "node-a", "profile": "jetson-orin", "image": "v-cine-worker:dev",
	})
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/compute-scheduler/nodes/deploy", bytes.NewReader(body)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 body = %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "仓库前缀") {
		t.Fatalf("body = %s, want an image-format hint", w.Body.String())
	}
}

func TestWorkerRequestKeyIsUniquePerDeployment(t *testing.T) {
	first := workerRequestKey("01M85RBZB3X6RD5DD6AMMR51PB", "jetson-orin", "worker")
	second := workerRequestKey("01M85RBZB3X6RD5DD6AMMR51PB", "jetson-orin", "worker")
	if first == second {
		t.Fatalf("request key must differ per deployment: %q", first)
	}
	if len(first) > 96 {
		t.Fatalf("request key too long (%d): %q", len(first), first)
	}
	for _, r := range first {
		ok := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_'
		if !ok {
			t.Fatalf("request key has an invalid character: %q", first)
		}
	}

	// 超长节点 ID 也不能把随机后缀截掉：removed 之后重放同一键会拿回旧记录。
	long := workerRequestKey(strings.Repeat("n", 120), "jetson-orin", "worker")
	hexSuffix := regexp.MustCompile(`-[0-9a-f]{8}$`)
	if len(long) > 96 || !hexSuffix.MatchString(long) {
		t.Fatalf("long key = %q (len %d), want it to keep the random suffix", long, len(long))
	}
	if !hexSuffix.MatchString(first) {
		t.Fatalf("key = %q, want a random suffix", first)
	}
}

func TestComputeNodesPanelHidesFinishedDeployments(t *testing.T) {
	server := fakeSchedulerForHandler(t, nil)
	cfg := &config.Config{}
	cfg.SetSaveDir(t.TempDir())
	h := NewVideoAnalysisHandler(nil, nil, cfg, zap.NewNop().Sugar())
	r := newComputeSchedulerTestRouter(h)

	encoded, _ := json.Marshal(map[string]any{
		"enabled":  true,
		"base_url": server.URL + "/scheduler/api/v1",
		"token":    "svc-token",
	})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/compute-scheduler", bytes.NewReader(encoded)))
	if w.Code != http.StatusOK {
		t.Fatalf("save status = %d body = %s", w.Code, w.Body.String())
	}

	// fake 返回 stopped / removed / deleting 各一条：后两者都不应出现在列表里。
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/compute-scheduler/nodes", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("nodes status = %d body = %s", w.Code, w.Body.String())
	}
	var resp struct {
		Data struct {
			Workers []struct {
				ID    string `json:"id"`
				State string `json:"state"`
			} `json:"workers"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Data.Workers) != 1 || resp.Data.Workers[0].ID != "dep-1" {
		t.Fatalf("workers = %+v, want only the active deployment", resp.Data.Workers)
	}
}

func newDeployRequest(t *testing.T, server *httptest.Server, image string) *gin.Engine {
	t.Helper()
	cfg := &config.Config{}
	cfg.SetSaveDir(t.TempDir())
	h := NewVideoAnalysisHandler(nil, nil, cfg, zap.NewNop().Sugar())
	r := newComputeSchedulerTestRouter(h)
	encoded, _ := json.Marshal(map[string]any{
		"enabled":  true,
		"base_url": server.URL + "/scheduler/api/v1",
		"token":    "svc-token",
	})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/compute-scheduler", bytes.NewReader(encoded)))
	if w.Code != http.StatusOK {
		t.Fatalf("save status = %d body = %s", w.Code, w.Body.String())
	}
	return r
}

func deployBody(t *testing.T, r *gin.Engine) map[string]any {
	t.Helper()
	body, _ := json.Marshal(map[string]any{
		"node_id": "node-b", "profile": "jetson-orin", "image": "localhost/v-cine-worker:dev",
	})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/compute-scheduler/nodes/deploy", bytes.NewReader(body)))
	if w.Code != http.StatusOK {
		t.Fatalf("deploy status = %d body = %s", w.Code, w.Body.String())
	}
	var resp struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	return resp.Data
}

func TestDeployComputeWorkerSettlesIntoRunning(t *testing.T) {
	state := &fakeSchedulerState{}
	server := fakeSchedulerForHandler(t, nil, state)

	data := deployBody(t, newDeployRequest(t, server, "localhost/v-cine-worker:dev"))
	// 部署即启动：不再返回 pending 让用户点「启动」。
	if data["state"] != "running" {
		t.Fatalf("state = %v, want running", data["state"])
	}
	if state.StartCalls != 0 {
		t.Fatalf("start calls = %d, want 0 (pending is started by the scheduler)", state.StartCalls)
	}
}

func TestDeployComputeWorkerRetriesFailedDeployment(t *testing.T) {
	state := &fakeSchedulerState{CreateState: "failed"}
	server := fakeSchedulerForHandler(t, nil, state)

	data := deployBody(t, newDeployRequest(t, server, "localhost/v-cine-worker:dev"))
	if state.StartCalls != 1 {
		t.Fatalf("start calls = %d, want 1 retry after a failed deployment", state.StartCalls)
	}
	if data["state"] != "running" {
		t.Fatalf("state = %v, want running after the retry", data["state"])
	}
}

func checkWorker(t *testing.T, r *gin.Engine, id string) ComputeWorkerCheck {
	t.Helper()
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/compute-scheduler/nodes/"+id+"/check", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("check status = %d body = %s", w.Code, w.Body.String())
	}
	var resp struct {
		Check ComputeWorkerCheck `json:"check"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	return resp.Check
}

func TestCheckComputeWorkerProbesHealth(t *testing.T) {
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok", "mode": "v-cine-worker-v1"})
	}))
	t.Cleanup(worker.Close)

	server := fakeSchedulerForHandler(t, nil, &fakeSchedulerState{Endpoint: worker.URL})
	check := checkWorker(t, newDeployRequest(t, server, "localhost/v-cine-worker:dev"), "dep-1")

	// 「检查」= 容器在跑 + Worker 应答：两项都成立才算有效。
	if !check.OK || check.Reason != "ok" || check.Mode != "v-cine-worker-v1" {
		t.Fatalf("check = %+v, want a valid worker", check)
	}
	if check.HTTPStatus != http.StatusOK {
		t.Fatalf("http status = %d", check.HTTPStatus)
	}
}

func TestCheckComputeWorkerReportsNotRunningAndUnreachable(t *testing.T) {
	// 容器没在跑：不必探测，直接判定无效。
	stopped := fakeSchedulerForHandler(t, nil, &fakeSchedulerState{DetailState: "failed"})
	check := checkWorker(t, newDeployRequest(t, stopped, "localhost/v-cine-worker:dev"), "dep-1")
	if check.OK || check.Reason != "not_running" || check.State != "failed" {
		t.Fatalf("check = %+v, want not_running", check)
	}

	// 容器在跑但地址连不上：同样判定无效，并给出原因。
	closed := fakeSchedulerForHandler(t, nil, &fakeSchedulerState{Endpoint: "http://127.0.0.1:1"})
	check = checkWorker(t, newDeployRequest(t, closed, "localhost/v-cine-worker:dev"), "dep-1")
	if check.OK || check.Reason != "unreachable" || check.Detail == "" {
		t.Fatalf("check = %+v, want unreachable with a detail", check)
	}
}

// 场景检测与结构化用各自的固定端口，角色写进 config.role，请求键按角色区分。
func TestDeployComputeWorkerSendsRolePortAndConfig(t *testing.T) {
	state := &fakeSchedulerState{}
	server := fakeSchedulerForHandler(t, nil, state)
	cfg := &config.Config{}
	cfg.SetSaveDir(t.TempDir())
	cfg.ComputeScheduler.WorkerContainerPort = 8977
	h := NewVideoAnalysisHandler(nil, nil, cfg, zap.NewNop().Sugar())
	r := newComputeSchedulerTestRouter(h)

	encoded, _ := json.Marshal(map[string]any{"enabled": true, "base_url": server.URL + "/scheduler/api/v1", "token": "svc-token"})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/compute-scheduler", bytes.NewReader(encoded)))
	if w.Code != http.StatusOK {
		t.Fatalf("save status = %d body = %s", w.Code, w.Body.String())
	}

	cases := map[string]float64{"scene-detect": 8910, "structure": 8911, "worker": 8977, "": 8977}
	keys := map[string]bool{}
	for role, wantPort := range cases {
		body, _ := json.Marshal(map[string]any{"node_id": "node-b", "profile": "jetson-orin", "role": role})
		w = httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/compute-scheduler/nodes/deploy", bytes.NewReader(body)))
		if w.Code != http.StatusOK {
			t.Fatalf("role %q deploy status = %d body = %s", role, w.Code, w.Body.String())
		}
		if got := state.LastDeploy["container_port"]; got != wantPort {
			t.Fatalf("role %q container_port = %v, want %v", role, got, wantPort)
		}
		config, _ := state.LastDeploy["config"].(map[string]any)
		gotRole, _ := config["role"].(string)
		wantRole := role
		if role == "worker" || role == "" {
			// Worker 保持原有配置，不新增 role 字段。
			wantRole = ""
		}
		if gotRole != wantRole {
			t.Fatalf("role %q config.role = %q, want %q", role, gotRole, wantRole)
		}
		keys[state.LastDeploy["request_key"].(string)] = true
	}
	if len(keys) != len(cases) {
		t.Fatalf("request keys collapsed: %v", keys)
	}

	// 未知角色必须被拒绝，不能落成 Worker。
	body, _ := json.Marshal(map[string]any{"node_id": "node-b", "profile": "jetson-orin", "role": "nope"})
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/compute-scheduler/nodes/deploy", bytes.NewReader(body)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("unknown role status = %d, want 400 body = %s", w.Code, w.Body.String())
	}
}

// 角色镜像优先于旧 worker_images 与授权清单；未配角色镜像时仍可回退到授权清单。
func TestDeployComputeWorkerPrefersRoleImage(t *testing.T) {
	state := &fakeSchedulerState{}
	server := fakeSchedulerForHandler(t, nil, state)
	cfg := &config.Config{}
	cfg.SetSaveDir(t.TempDir())
	cfg.ComputeScheduler.RoleImages = map[string]map[string]string{
		"scene-detect": {"jetson-orin": "localhost/video-structure:orin-scene"},
	}
	cfg.ComputeScheduler.WorkerImages = map[string]string{"jetson-orin": "localhost/v-cine-worker:orin"}
	h := NewVideoAnalysisHandler(nil, nil, cfg, zap.NewNop().Sugar())
	r := newComputeSchedulerTestRouter(h)

	encoded, _ := json.Marshal(map[string]any{"enabled": true, "base_url": server.URL + "/scheduler/api/v1", "token": "svc-token"})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/compute-scheduler", bytes.NewReader(encoded)))
	if w.Code != http.StatusOK {
		t.Fatalf("save status = %d body = %s", w.Code, w.Body.String())
	}

	for role, want := range map[string]string{
		"scene-detect": "localhost/video-structure:orin-scene", // 角色镜像优先
		"worker":       "localhost/v-cine-worker:orin",         // 没配角色镜像 → 旧 worker_images
		"structure":    "localhost/v-cine-worker:orin",         // 都没有 → 授权清单兜底
	} {
		body, _ := json.Marshal(map[string]any{"node_id": "node-b", "profile": "jetson-orin", "role": role})
		w = httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/compute-scheduler/nodes/deploy", bytes.NewReader(body)))
		if w.Code != http.StatusOK {
			t.Fatalf("role %q deploy status = %d body = %s", role, w.Code, w.Body.String())
		}
		if got := state.LastDeploy["image"]; got != want {
			t.Fatalf("role %q image = %v, want %v", role, got, want)
		}
	}
}

// 视频分析角色探 /api/health，Worker 探 /healthz。
func TestCheckComputeWorkerUsesRoleHealthPath(t *testing.T) {
	var seen []string
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.URL.Path)
		if r.URL.Path != "/api/health" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]string{"status": "ok", "service": "scene-detection"}})
	}))
	t.Cleanup(worker.Close)

	server := fakeSchedulerForHandler(t, nil, &fakeSchedulerState{Endpoint: worker.URL, DetailRole: "scene-detect"})
	check := checkWorker(t, newDeployRequest(t, server, "localhost/video-structure:arm-role"), "dep-1")
	if !check.OK || check.Reason != "ok" {
		t.Fatalf("check = %+v, want ok", check)
	}
	if len(seen) != 1 || seen[0] != "/api/health" {
		t.Fatalf("probe paths = %v, want [/api/health]", seen)
	}
}

// 自管部署的端点要出现在「可用节点」里，且不带默认端口拼出来的地址。
func TestAvailableNodesIncludesDeploymentEndpoints(t *testing.T) {
	scene := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/health" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]string{"status": "ok", "service": "scene-detection"}})
	}))
	t.Cleanup(scene.Close)

	state := &fakeSchedulerState{ListItems: []map[string]any{
		{"id": "dep-scene", "target_id": "node-b", "profile": "jetson-orin", "state": "running",
			"endpoint": scene.URL, "image": "localhost/video-structure:arm-role",
			"config": map[string]any{"role": "scene-detect"}},
	}}
	server := fakeSchedulerForHandler(t, nil, state)
	cfg := &config.Config{}
	cfg.SetSaveDir(t.TempDir())
	h := NewVideoAnalysisHandler(nil, nil, cfg, zap.NewNop().Sugar())
	r := newComputeSchedulerTestRouter(h)

	encoded, _ := json.Marshal(map[string]any{"enabled": true, "base_url": server.URL + "/scheduler/api/v1", "token": "svc-token"})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/compute-scheduler", bytes.NewReader(encoded)))
	if w.Code != http.StatusOK {
		t.Fatalf("save status = %d body = %s", w.Code, w.Body.String())
	}

	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/video-analysis/available-nodes", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("available nodes status = %d body = %s", w.Code, w.Body.String())
	}
	var body struct {
		Data struct {
			Items []service.VideoAnalysisNodeCandidate `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	found := false
	for _, item := range body.Data.Items {
		if item.SceneURL == scene.URL {
			found = true
			if !item.SceneOK {
				t.Fatalf("scene candidate not ok: %+v", item)
			}
			if item.StructureURL != "" {
				t.Fatalf("scene candidate must not carry a structure URL: %+v", item)
			}
		}
	}
	if !found {
		t.Fatalf("deployment endpoint %s missing from items: %+v", scene.URL, body.Data.Items)
	}
}
