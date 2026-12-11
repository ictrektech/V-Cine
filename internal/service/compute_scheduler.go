package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/nowen-video/nowen-video/internal/config"
)

// DefaultComputeAppID 应用在 V-Scheduler 的默认应用标识。
const DefaultComputeAppID = "com.ictrek.v-cine"

const (
	// maxComputeSchedulerResponseBytes 单次调度器响应体上限，防止异常上游撑爆内存。
	maxComputeSchedulerResponseBytes = 4 << 20
)

// ComputeSchedulerError 调度器返回的业务错误。
//
// StatusCode 为 HTTP 状态码，Code 为 V-Scheduler 的业务码（如 EXECUTOR_NOT_ALLOWED）。
type ComputeSchedulerError struct {
	StatusCode int
	Code       string
	Message    string
	// HintText 调用点的上下文提示，优先于按 Code 的通用提示。
	HintText string
}

func (e *ComputeSchedulerError) Error() string {
	code := strings.TrimSpace(e.Code)
	if code == "" {
		code = http.StatusText(e.StatusCode)
	}
	msg := strings.TrimSpace(e.Message)
	if msg == "" {
		return fmt.Sprintf("compute scheduler error: http=%d code=%s", e.StatusCode, code)
	}
	return fmt.Sprintf("compute scheduler error: http=%d code=%s message=%s", e.StatusCode, code, msg)
}

// Hint 返回可展示给用户的中文提示与下一步。
func (e *ComputeSchedulerError) Hint() string {
	if hint := strings.TrimSpace(e.HintText); hint != "" {
		return hint
	}
	switch e.Code {
	case "EXECUTOR_NOT_ALLOWED":
		return "当前服务身份未获该 executor 权限：请在 V-Scheduler 为 com.ictrek.v-cine 登记该 executor，或核对 executor_id"
	case "UNAUTHENTICATED", "UNAUTHORIZED":
		return "调度器拒绝了服务身份：该 token 不在调度器的服务身份表里（可能来自其他实例、已被重新发放或填写有误）"
	case "CREDENTIAL_REVOKED":
		return "服务身份已撤销：在 V-Scheduler 重新发放 com.ictrek.v-cine 的服务身份后，把新 token 保存到这里"
	case "FORBIDDEN":
		return "调度器拒绝了该服务身份：确认 token 属于 com.ictrek.v-cine"
	case "BACKEND_STATE_CONFLICT":
		return "该部署已是终态（例如已移除），不能再启动或停止：重新部署会新建一条记录"
	case "BACKEND_BUSY":
		return "调度器正在处理这条部署：等状态稳定后再操作"
	case "BACKEND_TASKS_ACTIVE":
		return "该部署还有运行中的任务：等任务结束后再停止或删除"
	case "BACKEND_REQUEST_CONFLICT":
		return "同一请求键已存在且参数不同：用新的部署请求（重新部署会生成新键）"
	case "BACKEND_DEPLOYMENT_FORBIDDEN":
		return "调度器拒绝了这次部署：token 的 app_id 必须与配置一致，且 V-Scheduler 的部署授权里要包含该节点与镜像仓库（管理员设置 backend-deployment-access）"
	case "NODE_MANAGER_DISABLED":
		return "调度器的节点管理未启用：V-Scheduler 里 NODE_MANAGER 关闭时读不到节点清单"
	case "BACKEND_IMAGE_NOT_PUBLISHED":
		return "镜像或部署模式未被调度器接受：通道模式（application-backend-v1）要求应用在已安装 Compose 里声明 x-v-scheduler-backend-images；手工授权时只能用应用自己的模式"
	case "QUOTA_EXCEEDED":
		return "本应用在调度器上的活动任务过多：先等待或取消部分任务"
	case "INVALID_REQUEST":
		return "任务参数不合规：检查能力映射与参数大小（上限 32 KiB）"
	case "TEMPORARILY_UNAVAILABLE":
		return "调度器暂时不可用：检查 V-Scheduler 与数据库状态后重试"
	}
	switch e.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		// 带上业务码，否则「身份被拒」的多种原因在界面上无法区分。
		if code := strings.TrimSpace(e.Code); code != "" {
			return fmt.Sprintf("调度器拒绝了服务身份（HTTP %d %s）：token 可能无效、已撤销或不属于该应用；可对照 V-Scheduler 的服务身份表核对", e.StatusCode, code)
		}
		return "调度器拒绝了服务身份：token 可能无效、已撤销或不属于该应用"
	case http.StatusConflict:
		return "任务状态冲突：先查询任务当前状态再操作"
	case http.StatusTooManyRequests:
		return "节点资源忙或排队已满：稍后重试"
	case http.StatusServiceUnavailable:
		return "调度器或节点不可用：检查节点心跳与调度器状态"
	}
	return "调度器调用失败：检查配置与服务日志"
}

// ComputeDeployment 本应用通过 /backend-deployments 部署的 Worker。
type ComputeDeployment struct {
	ID         string `json:"id"`
	AppID      string `json:"app_id"`
	TargetKind string `json:"target_kind"`
	TargetID   string `json:"target_id"`
	Host       string `json:"host"`
	Profile    string `json:"profile"`
	Image      string `json:"image"`
	State      string `json:"state"`
	Endpoint   string `json:"endpoint"`
	LastError  string `json:"last_error"`
	// Config 是部署时提交的配置；control 里的 role 决定这台部署跑哪个服务。
	Config map[string]any `json:"config"`
}

// ComputeNode 可控的算力节点（来自 /managed-nodes）。
type ComputeNode struct {
	ID                 string   `json:"id"`
	Name               string   `json:"name"`
	Hostname           string   `json:"hostname"`
	Address            string   `json:"address"`
	Status             string   `json:"status"`
	ConnectionError    string   `json:"connection_error"`
	Profile            string   `json:"profile"`
	DetectedProfile    string   `json:"detected_profile"`
	CompatibleProfiles []string `json:"compatible_profiles"`
	GPUModel           string   `json:"gpu_model"`
	Arch               string   `json:"arch"`
}

// ComputeAccess 本应用的部署授权：允许的目标与已发布镜像。
type ComputeAccess struct {
	Automatic    bool              `json:"automatic"`
	Targets      []json.RawMessage `json:"targets"`
	Repositories []string          `json:"repositories"`
	Images       map[string]string `json:"images"`
}

// ComputeDeploymentInput 创建部署的请求（固定单端口 + 应用后端通道模式）。
type ComputeDeploymentInput struct {
	RequestKey    string `json:"request_key"`
	TargetKind    string `json:"target_kind"`
	TargetID      string `json:"target_id"`
	Profile       string `json:"profile"`
	Image         string `json:"image"`
	ContainerPort int    `json:"container_port"`
	// Role 写进 config.role，供视频分析镜像选角色（场景检测 / 结构化）。
	// 为空表示 v-cine 自己的 Worker，不改原有配置。
	Role string `json:"role"`
	// ChannelMode 为 true 时使用 V-Scheduler 的私有通道模式
	// （application-backend-v1）：注入通道凭据，调度器可探测能力。
	// 该模式要求应用在已安装的 Compose 里声明 x-v-scheduler-backend-images。
	ChannelMode bool `json:"channel_mode"`
}

// 部署角色。scene-detect 与 structure 交给视频分析镜像自行启动。
const (
	DeploymentRoleWorker    = "worker"
	DeploymentRoleScene     = "scene-detect"
	DeploymentRoleStructure = "structure"
)

// 视频分析服务在容器内的默认端口，与 video-structure 应用包一致。
const (
	SceneContainerPort     = 8910
	StructureContainerPort = 8911
)

// RoleContainerPort 返回某个角色在容器内的监听端口。
// Worker 用配置里的端口；场景检测与结构化用各自服务的固定端口。
func RoleContainerPort(role string, workerPort int) int {
	switch role {
	case DeploymentRoleScene:
		return SceneContainerPort
	case DeploymentRoleStructure:
		return StructureContainerPort
	}
	return workerPort
}

// WorkerConfigMode 返回本次部署应写入的 config.mode。
//
// 通道模式需要「已发布镜像」（自动访问）；手工授权（targets + repositories）
// 时调度器拒绝 application-backend-v1，只能用应用自己的模式，此时不会注入
// 通道凭据，调度器也不会探测能力。
func WorkerConfigMode(channel bool) string {
	if channel {
		return "application-backend-v1"
	}
	return "v-cine-worker-v1"
}

type ComputeSchedulerClient struct {
	mu         sync.RWMutex
	cfg        config.ComputeSchedulerConfig
	base       *url.URL
	httpClient *http.Client
}

// NewComputeSchedulerClient 创建调度器客户端。配置不合法时返回错误。
func NewComputeSchedulerClient(cfg config.ComputeSchedulerConfig, client *http.Client) (*ComputeSchedulerClient, error) {
	// 未经过 Load 的配置（测试、手工构造）也要有稳定的应用标识。
	if strings.TrimSpace(cfg.AppID) == "" {
		cfg.AppID = DefaultComputeAppID
	}
	if cfg.WorkerContainerPort <= 0 {
		cfg.WorkerContainerPort = 8911
	}
	base, err := validateComputeSchedulerConfig(cfg)
	if err != nil {
		return nil, err
	}
	if client == nil {
		client = &http.Client{Timeout: time.Duration(cfg.TimeoutSeconds) * time.Second}
	}
	return &ComputeSchedulerClient{cfg: cfg, base: base, httpClient: client}, nil
}

// validateComputeSchedulerConfig 校验并规范化调度器地址。
func validateComputeSchedulerConfig(cfg config.ComputeSchedulerConfig) (*url.URL, error) {
	base, err := parseComputeBaseURL(cfg.BaseURL)
	if err != nil {
		return nil, fmt.Errorf("调度器地址无效: %w", err)
	}
	return base, nil
}

func parseComputeBaseURL(raw string) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, fmt.Errorf("地址不能为空")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, err
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("只支持 http/https")
	}
	if u.Host == "" {
		return nil, fmt.Errorf("缺少主机名")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("不支持账号密码、查询串或 fragment")
	}
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawPath = ""
	return u, nil
}

// Update 热更新配置。地址非法时返回错误并保留旧配置。
func (c *ComputeSchedulerClient) Update(cfg config.ComputeSchedulerConfig) error {
	base, err := validateComputeSchedulerConfig(cfg)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cfg = cfg
	c.base = base
	if cfg.TimeoutSeconds > 0 {
		c.httpClient.Timeout = time.Duration(cfg.TimeoutSeconds) * time.Second
	}
	return nil
}

// Enabled 是否启用远程执行。
func (c *ComputeSchedulerClient) Enabled() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cfg.Enabled
}

// Config 返回当前配置副本。
func (c *ComputeSchedulerClient) Config() config.ComputeSchedulerConfig {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cfg
}

// Capability 返回任务类型对应的 executor 配置；未配置时第二个返回值为 false。
// ManagedNodes 读取可控制的算力节点（GET /managed-nodes）。
// 提交身份可读；写操作仍受 V-Scheduler 授权约束。
func (c *ComputeSchedulerClient) ManagedNodes(ctx context.Context) ([]ComputeNode, error) {
	var out struct {
		Items []ComputeNode `json:"items"`
	}
	if err := c.do(ctx, http.MethodGet, "/managed-nodes", nil, &out); err != nil {
		return nil, err
	}
	return out.Items, nil
}

// Access 读取本应用的部署授权（GET /backend-deployment-access/{app_id}）。
func (c *ComputeSchedulerClient) Access(ctx context.Context, appID string) (*ComputeAccess, error) {
	var out ComputeAccess
	if err := c.do(ctx, http.MethodGet, "/backend-deployment-access/"+url.PathEscape(appID), nil, &out); err != nil {
		return nil, err
	}
	out.Images = normalizeImages(out.Images)
	return &out, nil
}

// normalizeImages 过滤空镜像并去掉 profile 空白。
func normalizeImages(images map[string]string) map[string]string {
	out := make(map[string]string, len(images))
	for profile, image := range images {
		profile = strings.TrimSpace(profile)
		image = strings.TrimSpace(image)
		if profile != "" && image != "" {
			out[profile] = image
		}
	}
	return out
}

// CreateDeployment 创建本应用的 Worker 部署（POST /backend-deployments）。
func (c *ComputeSchedulerClient) CreateDeployment(ctx context.Context, input ComputeDeploymentInput) (*ComputeDeployment, error) {
	config := map[string]any{"mode": WorkerConfigMode(input.ChannelMode)}
	if !input.ChannelMode {
		// 手工授权部署：带上 Profile，Worker 用它做自检与日志。
		config["profile"] = input.Profile
	}
	if input.Role != "" && input.Role != DeploymentRoleWorker {
		// 视频分析角色：镜像入口读 config.role 决定起哪个服务。
		config["role"] = input.Role
	}
	body := map[string]any{
		"request_key": input.RequestKey,
		"target": map[string]any{
			"kind":    input.TargetKind,
			"id":      input.TargetID,
			"profile": input.Profile,
		},
		"image":          input.Image,
		"container_port": input.ContainerPort,
		"config":         config,
	}
	var out ComputeDeployment
	if err := c.do(ctx, http.MethodPost, "/backend-deployments", body, &out); err != nil {
		var schedulerErr *ComputeSchedulerError
		if errors.As(err, &schedulerErr) && schedulerErr.Code == "INVALID_REQUEST" {
			// /tasks 的通用文案在这里会误导：部署被拒通常不是参数大小。
			schedulerErr.HintText = "部署参数被调度器拒绝：镜像需写成 仓库/路径:标签（例如 localhost/v-cine-worker:dev），并核对节点 ID、Profile 与请求键"
		}
		return nil, err
	}
	return &out, nil
}

// DeploymentExecution 部署下已登记的 executor（GET /backend-deployments/{id}/models）。
type DeploymentExecution struct {
	ModelID    string `json:"model_id"`
	ExecutorID string `json:"executor_id"`
	NodeID     string `json:"node_id"`
	Profile    string `json:"profile"`
	TaskType   string `json:"task_type"`
}

// DeploymentExecutors 读取某个部署下已登记的 executor 列表。
func (c *ComputeSchedulerClient) DeploymentExecutors(ctx context.Context, id string) ([]DeploymentExecution, error) {
	var out struct {
		Items []DeploymentExecution `json:"items"`
	}
	if err := c.do(ctx, http.MethodGet, "/backend-deployments/"+url.PathEscape(id)+"/models", nil, &out); err != nil {
		return nil, err
	}
	return out.Items, nil
}

// Deployment 读取单个部署详情（GET /backend-deployments/{id}）。
func (c *ComputeSchedulerClient) Deployment(ctx context.Context, id string) (*ComputeDeployment, error) {
	var out ComputeDeployment
	if err := c.do(ctx, http.MethodGet, "/backend-deployments/"+url.PathEscape(id), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// RemoveDeployment 删除部署并释放端口（DELETE /backend-deployments/{id}）。
func (c *ComputeSchedulerClient) RemoveDeployment(ctx context.Context, id string) (*ComputeDeployment, error) {
	var out ComputeDeployment
	if err := c.do(ctx, http.MethodDelete, "/backend-deployments/"+url.PathEscape(id), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Deployments 读取本应用自己的 Worker 部署（GET /backend-deployments）。
func (c *ComputeSchedulerClient) Deployments(ctx context.Context) ([]ComputeDeployment, error) {
	var out struct {
		Items []ComputeDeployment `json:"items"`
	}
	if err := c.do(ctx, http.MethodGet, "/backend-deployments", nil, &out); err != nil {
		return nil, err
	}
	return out.Items, nil
}

// StartDeployment 启动或重试本应用的 Worker 部署。
func (c *ComputeSchedulerClient) StartDeployment(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodPost, "/backend-deployments/"+url.PathEscape(id)+"/start", map[string]any{}, nil)
}

// StopDeployment 停止本应用的 Worker 部署。
func (c *ComputeSchedulerClient) StopDeployment(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodPost, "/backend-deployments/"+url.PathEscape(id)+"/stop", map[string]any{}, nil)
}

// computeEnvelope 调度器统一响应外壳。
type computeEnvelope struct {
	Code  string          `json:"code"`
	Msg   string          `json:"msg"`
	Data  json.RawMessage `json:"data"`
	Error *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// do 发起一次调度器调用，并把 envelope.data 解到 out。
func (c *ComputeSchedulerClient) do(ctx context.Context, method, path string, body any, out any) error {
	c.mu.RLock()
	base := c.base
	token := strings.TrimSpace(c.cfg.Token)
	c.mu.RUnlock()
	if base == nil {
		return fmt.Errorf("调度器地址未配置")
	}
	target := *base
	target.Path = strings.TrimRight(base.Path, "/") + path
	if base.RawQuery != "" {
		target.RawQuery = base.RawQuery
	}

	var payload io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("请求序列化失败: %w", err)
		}
		payload = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, target.String(), payload)
	if err != nil {
		return fmt.Errorf("构造请求失败: %w", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("调度器不可达: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxComputeSchedulerResponseBytes+1))
	if err != nil {
		return fmt.Errorf("读取调度器响应失败: %w", err)
	}
	if len(raw) > maxComputeSchedulerResponseBytes {
		return fmt.Errorf("调度器响应超过 %d 字节上限", maxComputeSchedulerResponseBytes)
	}

	var envelope computeEnvelope
	_ = json.Unmarshal(raw, &envelope)

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		code := envelope.Code
		message := envelope.Msg
		if envelope.Error != nil {
			if envelope.Error.Code != "" {
				code = envelope.Error.Code
			}
			if envelope.Error.Message != "" {
				message = envelope.Error.Message
			}
		}
		if code == "" {
			code = strings.TrimSpace(string(raw))
			if len(code) > 200 {
				code = code[:200]
			}
		}
		return &ComputeSchedulerError{StatusCode: resp.StatusCode, Code: code, Message: message}
	}
	if envelope.Code != "" && !strings.EqualFold(envelope.Code, "OK") {
		message := envelope.Msg
		if envelope.Error != nil && envelope.Error.Message != "" {
			message = envelope.Error.Message
		}
		return &ComputeSchedulerError{StatusCode: resp.StatusCode, Code: envelope.Code, Message: message}
	}
	if out == nil {
		return nil
	}
	if len(envelope.Data) == 0 || string(envelope.Data) == "null" {
		return nil
	}
	if err := json.Unmarshal(envelope.Data, out); err != nil {
		return fmt.Errorf("解析调度器响应失败: %w", err)
	}
	return nil
}

// ValidateWorkerImage 按 V-Scheduler 的规则校验 worker 镜像地址。
//
// 规则来自 V-Scheduler/backend/platform/shared/application_backend.rs：
// 镜像必须写成「仓库/路径:标签」或「仓库/路径@sha256:<64 hex>」，仓库段需带
// 点、冒号，或为 localhost。裸名字（如 v-cine-worker:dev）会被调度器拒绝。
func ValidateWorkerImage(image string) error {
	image = strings.TrimSpace(image)
	if image == "" {
		return fmt.Errorf("镜像不能为空")
	}
	const example = "localhost/v-cine-worker:dev"
	if len(image) > 512 {
		return fmt.Errorf("镜像地址过长（上限 512 字符）")
	}
	name, digest := image, false
	if at := strings.Index(image, "@"); at >= 0 {
		name = image[:at]
		hash, ok := strings.CutPrefix(image[at+1:], "sha256:")
		if !ok || len(hash) != 64 || !isLowerHex(hash) {
			return fmt.Errorf("镜像摘要需写成 sha256:<64 位小写十六进制>，例如 %s", example)
		}
		digest = true
	}
	if !strings.Contains(name, "/") {
		return fmt.Errorf("镜像需带仓库前缀，写成 仓库/路径:标签，例如 %s（调度器不接受裸名字 %q）", example, image)
	}
	path := name[strings.Index(name, "/")+1:]
	if colon := strings.LastIndex(path, ":"); colon >= 0 {
		tag := path[colon+1:]
		if tag == "" || len(tag) > 128 || !isTagStart(tag[0]) || !isTagBody(tag) {
			return fmt.Errorf("镜像标签不合法，例如 %s", example)
		}
		name = name[:len(name)-len(tag)-1]
	} else if !digest {
		return fmt.Errorf("镜像需带标签，例如 %s", example)
	}
	registry, repoPath, _ := strings.Cut(name, "/")
	if registry != "localhost" && !strings.ContainsAny(registry, ".:") {
		return fmt.Errorf("镜像仓库段需带点或冒号，或为 localhost，例如 %s", example)
	}
	if !isRegistryPart(registry) {
		return fmt.Errorf("镜像仓库段只能用小写字母、数字与 .:-，例如 %s", example)
	}
	for _, part := range strings.Split(repoPath, "/") {
		if part == "" || !isLowerAlnum(part[0]) || !isLowerAlnum(part[len(part)-1]) || !isRepoPathPart(part) {
			return fmt.Errorf("镜像路径只能用小写字母、数字与 ._-，例如 %s", example)
		}
	}
	return nil
}

func isLowerHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9') && !(c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func isLowerAlnum(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
}

func isTagStart(c byte) bool { return isLowerAlnum(c) || (c >= 'A' && c <= 'Z') || c == '_' }

func isTagBody(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !isTagStart(c) && c != '.' && c != '-' {
			return false
		}
	}
	return true
}

func isRegistryPart(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !isLowerAlnum(c) && !strings.ContainsRune(".:-", rune(c)) {
			return false
		}
	}
	return true
}

func isRepoPathPart(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !isLowerAlnum(c) && !strings.ContainsRune("._-", rune(c)) {
			return false
		}
	}
	return true
}
