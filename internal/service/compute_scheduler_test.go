package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/nowen-video/nowen-video/internal/config"
)

// fakeComputeScheduler 模拟 V-Scheduler 控制器 API 的本应用子集。
type fakeComputeScheduler struct {
	mu          sync.Mutex
	authHeads   []string
	deployments []map[string]any
	// workerOps 记录 start/stop 调用，形如 "start:dep-1"。
	workerOps []string
	// nodes 供 GET /managed-nodes 返回。
	nodes []map[string]any
	// accessImages 供 GET /backend-deployment-access/{app} 返回。
	accessImages map[string]string
	// createBodies 记录 POST /backend-deployments 的请求体。
	createBodies []map[string]any
	// deploymentModels 供 GET /backend-deployments/{id}/models 返回。
	deploymentModels []map[string]any
	// createFailure 非空时，POST /backend-deployments 返回该状态与业务码。
	createFailure *ComputeSchedulerError
}

func newFakeComputeScheduler(t *testing.T) (*fakeComputeScheduler, *httptest.Server) {
	t.Helper()
	fake := &fakeComputeScheduler{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		fake.authHeads = append(fake.authHeads, r.Header.Get("Authorization"))
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/managed-nodes":
			writeSchedulerEnvelope(w, http.StatusOK, map[string]any{"items": fake.nodes, "can_manage": false})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/backend-deployment-access/"):
			writeSchedulerEnvelope(w, http.StatusOK, map[string]any{"automatic": len(fake.accessImages) > 0, "images": fake.accessImages})
		case r.Method == http.MethodPost && r.URL.Path == "/backend-deployments":
			body := readFakeJSON(r)
			fake.createBodies = append(fake.createBodies, body)
			if fake.createFailure != nil {
				w.WriteHeader(fake.createFailure.StatusCode)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code":  fake.createFailure.Code,
					"error": map[string]string{"code": fake.createFailure.Code, "message": fake.createFailure.Message},
				})
				return
			}
			writeSchedulerEnvelope(w, http.StatusOK, map[string]any{
				"id": "dep-new", "target_id": body["target"].(map[string]any)["id"],
				"profile": body["target"].(map[string]any)["profile"], "state": "pending",
			})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/backend-deployments/") && strings.HasSuffix(r.URL.Path, "/models"):
			writeSchedulerEnvelope(w, http.StatusOK, map[string]any{"items": fake.deploymentModels})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/backend-deployments/"):
			id := strings.TrimPrefix(r.URL.Path, "/backend-deployments/")
			writeSchedulerEnvelope(w, http.StatusOK, map[string]any{"id": id, "state": "running", "endpoint": "http://node:42080"})
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/backend-deployments/"):
			id := strings.TrimPrefix(r.URL.Path, "/backend-deployments/")
			fake.workerOps = append(fake.workerOps, "delete:"+id)
			writeSchedulerEnvelope(w, http.StatusOK, map[string]any{"id": id, "state": "deleting"})
		case r.Method == http.MethodGet && r.URL.Path == "/backend-deployments":
			items := fake.deployments
			if items == nil {
				items = []map[string]any{}
			}
			writeSchedulerEnvelope(w, http.StatusOK, map[string]any{"items": items})
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/backend-deployments/") && strings.HasSuffix(r.URL.Path, "/start"),
			r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/backend-deployments/") && strings.HasSuffix(r.URL.Path, "/stop"):
			action := "start"
			if strings.HasSuffix(r.URL.Path, "/stop") {
				action = "stop"
			}
			trimmed := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/backend-deployments/"), "/"+action)
			fake.workerOps = append(fake.workerOps, action+":"+trimmed)
			writeSchedulerEnvelope(w, http.StatusOK, map[string]any{"id": trimmed, "state": "pending"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	return fake, server
}

// readFakeJSON 读取请求体（测试用，失败返回空对象）。
func readFakeJSON(r *http.Request) map[string]any {
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	if body == nil {
		body = map[string]any{}
	}
	return body
}

func writeSchedulerEnvelope(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"code":     "OK",
		"category": "v-scheduler",
		"data":     data,
		"msg":      "OK",
		"version":  "1",
	})
}

func newTestComputeScheduler(t *testing.T, baseURL string, cfg func(*config.ComputeSchedulerConfig)) *ComputeSchedulerClient {
	t.Helper()
	conf := config.ComputeSchedulerConfig{
		Enabled:        true,
		BaseURL:        baseURL,
		Token:          "svc-token-012345678901234567890123456789",
		TimeoutSeconds: 5,
	}
	if cfg != nil {
		cfg(&conf)
	}
	client, err := NewComputeSchedulerClient(conf, nil)
	if err != nil {
		t.Fatalf("NewComputeSchedulerClient: %v", err)
	}
	return client
}

func TestComputeSchedulerMapsErrorsAndHints(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]any{"code": "EXECUTOR_NOT_ALLOWED", "msg": "forbidden"})
	}))
	t.Cleanup(server.Close)
	client := newTestComputeScheduler(t, server.URL, nil)

	_, err := client.ManagedNodes(context.Background())
	var schedulerErr *ComputeSchedulerError
	if !errors.As(err, &schedulerErr) {
		t.Fatalf("err type = %T, want *ComputeSchedulerError", err)
	}
	if schedulerErr.Code != "EXECUTOR_NOT_ALLOWED" || schedulerErr.StatusCode != http.StatusForbidden {
		t.Fatalf("unexpected error: %+v", schedulerErr)
	}
	if !strings.Contains(schedulerErr.Hint(), "executor") {
		t.Fatalf("hint = %q, want mention of executor authorization", schedulerErr.Hint())
	}
}

func TestComputeSchedulerConfigValidation(t *testing.T) {
	cases := []config.ComputeSchedulerConfig{
		{BaseURL: "ftp://host/scheduler"},
		{BaseURL: "http://user:pa55word@host/x"},
		{BaseURL: ""},
	}
	for _, cfg := range cases {
		if _, err := NewComputeSchedulerClient(cfg, nil); err == nil {
			t.Fatalf("expected validation error for %+v", cfg)
		}
	}
}

func TestComputeSchedulerOmitsAuthorizationWithoutToken(t *testing.T) {
	fake, server := newFakeComputeScheduler(t)
	client := newTestComputeScheduler(t, server.URL, func(c *config.ComputeSchedulerConfig) { c.Token = "" })
	if _, err := client.Deployments(context.Background()); err != nil {
		t.Fatalf("Deployments: %v", err)
	}
	if fake.authHeads[0] != "" {
		t.Fatalf("Authorization = %q, want empty", fake.authHeads[0])
	}
}

func TestComputeSchedulerStartsAndStopsOwnWorkers(t *testing.T) {
	fake, server := newFakeComputeScheduler(t)
	client := newTestComputeScheduler(t, server.URL, nil)
	if err := client.StartDeployment(context.Background(), "dep-1"); err != nil {
		t.Fatalf("StartDeployment: %v", err)
	}
	if err := client.StopDeployment(context.Background(), "dep-1"); err != nil {
		t.Fatalf("StopDeployment: %v", err)
	}
	if len(fake.workerOps) != 2 || fake.workerOps[0] != "start:dep-1" || fake.workerOps[1] != "stop:dep-1" {
		t.Fatalf("worker ops = %#v", fake.workerOps)
	}
}

func TestComputeSchedulerManagedNodesAndAccess(t *testing.T) {
	fake, server := newFakeComputeScheduler(t)
	fake.nodes = []map[string]any{
		{"id": "node-a", "name": "书房", "address": "10.0.0.5", "profile": "jetson-orin", "compatible_profiles": []string{"jetson-orin", "arm-cpu"}},
	}
	fake.accessImages = map[string]string{"jetson-orin": "localhost/v-cine-worker:orin", "": "ignored"}
	client := newTestComputeScheduler(t, server.URL, nil)

	nodes, err := client.ManagedNodes(context.Background())
	if err != nil {
		t.Fatalf("ManagedNodes: %v", err)
	}
	if len(nodes) != 1 || nodes[0].Name != "书房" || nodes[0].Address != "10.0.0.5" || len(nodes[0].CompatibleProfiles) != 2 {
		t.Fatalf("nodes = %+v", nodes)
	}

	access, err := client.Access(context.Background(), "com.ictrek.v-cine")
	if err != nil {
		t.Fatalf("Access: %v", err)
	}
	if !access.Automatic || access.Images["jetson-orin"] != "localhost/v-cine-worker:orin" {
		t.Fatalf("access = %+v", access)
	}
	if _, ok := access.Images[""]; ok {
		t.Fatal("empty profile key must be dropped")
	}
}

func TestComputeSchedulerCreateDeploymentSendsChannelMode(t *testing.T) {
	fake, server := newFakeComputeScheduler(t)
	client := newTestComputeScheduler(t, server.URL, nil)
	dep, err := client.CreateDeployment(context.Background(), ComputeDeploymentInput{
		RequestKey: "v-cine-node-a-jetson-orin", TargetKind: "ssh", TargetID: "node-a",
		Profile: "jetson-orin", Image: "localhost/v-cine-worker:orin", ContainerPort: 8911,
		ChannelMode: true,
	})
	if err != nil {
		t.Fatalf("CreateDeployment: %v", err)
	}
	if dep.ID != "dep-new" || dep.TargetID != "node-a" {
		t.Fatalf("deployment = %+v", dep)
	}
	if len(fake.createBodies) != 1 {
		t.Fatalf("create bodies = %d", len(fake.createBodies))
	}
	body := fake.createBodies[0]
	if body["request_key"] != "v-cine-node-a-jetson-orin" || body["container_port"] != float64(8911) {
		t.Fatalf("body = %#v", body)
	}
	if cfg, _ := body["config"].(map[string]any); cfg["mode"] != "application-backend-v1" {
		t.Fatalf("config = %#v, want application-backend-v1 (worker channel needs it)", body["config"])
	}
	target, _ := body["target"].(map[string]any)
	if target["kind"] != "ssh" || target["id"] != "node-a" || target["profile"] != "jetson-orin" {
		t.Fatalf("target = %#v", target)
	}
}

func TestComputeSchedulerDeploymentExecutorsAndRemoval(t *testing.T) {
	fake, server := newFakeComputeScheduler(t)
	fake.deploymentModels = []map[string]any{
		{"model_id": "v-cine-worker", "executor_id": "v-cine.structure.node-a", "node_id": "node-a", "profile": "jetson-orin", "task_type": "video.structure"},
	}
	client := newTestComputeScheduler(t, server.URL, nil)
	executors, err := client.DeploymentExecutors(context.Background(), "dep-1")
	if err != nil {
		t.Fatalf("DeploymentExecutors: %v", err)
	}
	if len(executors) != 1 || executors[0].ExecutorID != "v-cine.structure.node-a" {
		t.Fatalf("executors = %+v", executors)
	}
	if _, err := client.RemoveDeployment(context.Background(), "dep-1"); err != nil {
		t.Fatalf("RemoveDeployment: %v", err)
	}
	if len(fake.workerOps) != 1 || fake.workerOps[0] != "delete:dep-1" {
		t.Fatalf("worker ops = %#v", fake.workerOps)
	}
}

func TestValidateWorkerImageMatchesSchedulerRules(t *testing.T) {
	valid := []string{
		"localhost/v-cine-worker:dev",
		"localhost/v-cine-worker:orin",
		"registry.example.com/team/v-cine-worker:orin",
		"registry.example.com:5000/team/v-cine-worker:1.2.3",
		"localhost/v-cine-worker@sha256:" + strings.Repeat("a", 64),
	}
	for _, image := range valid {
		if err := ValidateWorkerImage(image); err != nil {
			t.Errorf("%s should be valid: %v", image, err)
		}
	}
	invalid := []string{
		"",
		"v-cine-worker:dev",           // 裸名字：缺仓库段
		"v-cine/v-cine-worker:dev",    // 仓库段既无点也无冒号
		"localhost/v-cine-worker",     // 缺标签
		"localhost/V-Cine-Worker:dev", // 路径必须小写
		"localhost/v-cine-worker:",    // 空标签
		"localhost/v-cine-worker:dev@sha256:" + strings.Repeat("A", 64),
	}
	for _, image := range invalid {
		if err := ValidateWorkerImage(image); err == nil {
			t.Errorf("%s should be rejected", image)
		}
	}
}

func TestCreateDeploymentInvalidRequestGetsDeploymentHint(t *testing.T) {
	fake, server := newFakeComputeScheduler(t)
	fake.createFailure = &ComputeSchedulerError{StatusCode: http.StatusUnprocessableEntity, Code: "INVALID_REQUEST"}
	client := newTestComputeScheduler(t, server.URL, nil)

	_, err := client.CreateDeployment(context.Background(), ComputeDeploymentInput{
		RequestKey: "v-cine-node-a-jetson-orin", TargetKind: "ssh", TargetID: "node-a",
		Profile: "jetson-orin", Image: "localhost/v-cine-worker:dev", ContainerPort: 8911,
	})
	var schedulerErr *ComputeSchedulerError
	if !errors.As(err, &schedulerErr) {
		t.Fatalf("err = %v", err)
	}
	// /tasks 的通用文案（参数大小）在部署场景里会误导。
	if !strings.Contains(schedulerErr.Hint(), "仓库/路径") {
		t.Fatalf("hint = %q, want an image-format hint", schedulerErr.Hint())
	}
	if strings.Contains(schedulerErr.Hint(), "32 KiB") {
		t.Fatalf("hint = %q, should not mention task parameter limits", schedulerErr.Hint())
	}
}

func TestComputeSchedulerHintsDistinguishRejectedIdentities(t *testing.T) {
	stale := &ComputeSchedulerError{StatusCode: http.StatusUnauthorized, Code: "UNAUTHENTICATED"}
	if !strings.Contains(stale.Hint(), "服务身份表") {
		t.Fatalf("401 hint = %q, want it to say the token is unknown", stale.Hint())
	}
	otherApp := &ComputeSchedulerError{StatusCode: http.StatusForbidden, Code: "BACKEND_DEPLOYMENT_FORBIDDEN"}
	if !strings.Contains(otherApp.Hint(), "app_id") {
		t.Fatalf("403 hint = %q, want it to mention the app_id mismatch", otherApp.Hint())
	}
	terminal := &ComputeSchedulerError{StatusCode: http.StatusConflict, Code: "BACKEND_STATE_CONFLICT"}
	if !strings.Contains(terminal.Hint(), "终态") {
		t.Fatalf("state conflict hint = %q, want it to explain the terminal state", terminal.Hint())
	}
	generic := &ComputeSchedulerError{StatusCode: http.StatusForbidden, Code: "SOME_NEW_CODE"}
	if !strings.Contains(generic.Hint(), "SOME_NEW_CODE") {
		t.Fatalf("fallback hint = %q, want the business code to be visible", generic.Hint())
	}
}

func TestCreateDeploymentWithoutPublishedImagesUsesAppMode(t *testing.T) {
	fake, server := newFakeComputeScheduler(t)
	client := newTestComputeScheduler(t, server.URL, nil)
	// 手工授权（targets + repositories）时，调度器拒绝 application-backend-v1。
	if _, err := client.CreateDeployment(context.Background(), ComputeDeploymentInput{
		RequestKey: "v-cine-node-a-jetson-orin", TargetKind: "ssh", TargetID: "node-a",
		Profile: "jetson-orin", Image: "localhost/v-cine-worker:dev", ContainerPort: 8911,
	}); err != nil {
		t.Fatalf("CreateDeployment: %v", err)
	}
	cfg, _ := fake.createBodies[0]["config"].(map[string]any)
	if cfg["mode"] != "v-cine-worker-v1" || cfg["profile"] != "jetson-orin" {
		t.Fatalf("config = %#v, want the app's own worker mode", cfg)
	}
	if WorkerConfigMode(true) != "application-backend-v1" {
		t.Fatalf("channel mode = %q", WorkerConfigMode(true))
	}
}
