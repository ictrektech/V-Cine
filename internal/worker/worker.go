// Package worker 实现「一个镜像两种模式」中的 Worker 模式。
//
// 只有当部署请求注入的 V_SCHEDULER_BACKEND_CONFIG_B64 解出的 mode 为
// ModeV1 时才启用。Worker 只监听一个端口，不连接数据库、不加载 Web 资源。
//
// 当前阶段只提供能力声明与路由骨架：v-cine 还没有需要放到分节点执行的
// 自有任务（场景检测与结构化属于外部服务），因此执行请求返回
// 501 NO_TASK_TYPES_REGISTERED。
package worker

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"go.uber.org/zap"
)

const (
	// ConfigEnv 调度器注入的部署配置（Base64 编码的 JSON）。
	ConfigEnv = "V_SCHEDULER_BACKEND_CONFIG_B64"
	// ChannelTokenEnv 调度器注入的私有通道凭据。
	ChannelTokenEnv = "V_SCHEDULER_BACKEND_CHANNEL_TOKEN"
	// PortEnv 本地开发时直接指定端口（部署模式下由配置注入）。
	PortEnv = "VCINE_WORKER_PORT"

	// ModeV1 本应用的 Worker 模式标识。
	ModeV1 = "v-cine-worker-v1"
	// DefaultPort Worker 默认监听端口。
	DefaultPort = 8911
)

// Config 部署配置里 v-cine 认识的字段。
type Config struct {
	Mode    string `json:"mode"`
	Profile string `json:"profile"`
	Port    int    `json:"port"`
}

// ConfigFromEnv 解析部署配置。
//
// 返回 (nil, false, nil) 表示当前不是 Worker 模式，调用方应继续正常启动。
// 配置存在但无法解析时返回错误：宁可启动失败，也不要静默按主服务启动。
func ConfigFromEnv() (*Config, bool, error) {
	encoded := strings.TrimSpace(os.Getenv(ConfigEnv))
	if encoded == "" {
		return nil, false, nil
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, false, fmt.Errorf("解析 %s 失败: %w", ConfigEnv, err)
	}
	var cfg Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, false, fmt.Errorf("解析 %s JSON 失败: %w", ConfigEnv, err)
	}
	if cfg.Mode != ModeV1 {
		// 其他应用的部署配置：保持主服务行为，不接管。
		return nil, false, nil
	}
	if cfg.Port <= 0 || cfg.Port > 65535 {
		cfg.Port = envPort()
	}
	if cfg.Port <= 0 {
		cfg.Port = DefaultPort
	}
	return &cfg, true, nil
}

func envPort() int {
	if raw := strings.TrimSpace(os.Getenv(PortEnv)); raw != "" {
		if port, err := strconv.Atoi(raw); err == nil && port > 0 && port <= 65535 {
			return port
		}
	}
	return 0
}

// Server Worker 的 HTTP 服务。
type Server struct {
	cfg        *Config
	channel    string
	logger     *zap.SugaredLogger
	httpServer *http.Server
}

// NewServer 构造 Worker 服务。channelToken 为空时所有 /scheduler/* 请求都会被拒绝。
func NewServer(cfg *Config, channelToken string, logger *zap.SugaredLogger) *Server {
	if logger == nil {
		logger = zap.NewNop().Sugar()
	}
	s := &Server{cfg: cfg, channel: strings.TrimSpace(channelToken), logger: logger}
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", s.handleHealth)
	mux.HandleFunc("/scheduler/capabilities", s.handleCapabilities)
	mux.HandleFunc("/scheduler/model-hub", s.handleModelHub)
	mux.HandleFunc("/scheduler/executions/", s.handleExecution)
	s.httpServer = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	return s
}

// Handler 暴露 http.Handler，便于测试。
func (s *Server) Handler() http.Handler { return s.httpServer.Handler }

// Run 监听并服务，直到 ctx 结束或收到 SIGTERM/SIGINT。
func (s *Server) Run(ctx context.Context) error {
	addr := net.JoinHostPort("0.0.0.0", strconv.Itoa(s.cfg.Port))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("Worker 监听 %s 失败: %w", addr, err)
	}
	s.logger.Infow("worker mode started", "addr", addr, "profile", s.cfg.Profile)

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(stop)

	errCh := make(chan error, 1)
	go func() {
		if serveErr := s.httpServer.Serve(ln); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
	case sig := <-stop:
		s.logger.Infow("worker mode stopping", "signal", sig.String())
	case serveErr := <-errCh:
		if serveErr != nil {
			return serveErr
		}
		return nil
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return s.httpServer.Shutdown(shutdownCtx)
}

// handleHealth 就绪探测，不需要凭据。
func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "mode": ModeV1, "profile": s.cfg.Profile})
}

// requireChannel 校验调度器注入的私有通道凭据。
func (s *Server) requireChannel(w http.ResponseWriter, r *http.Request) bool {
	if s.channel == "" {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": "WORKER_CHANNEL_TOKEN_MISSING"})
		return false
	}
	header := strings.TrimSpace(r.Header.Get("Authorization"))
	const prefix = "Bearer "
	if !strings.HasPrefix(header, prefix) || strings.TrimSpace(strings.TrimPrefix(header, prefix)) != s.channel {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"detail": "WORKER_CHANNEL_UNAUTHORIZED"})
		return false
	}
	return true
}

// handleCapabilities 能力声明。
//
// 当前没有可用任务类型：v-cine 的场景检测与结构化由外部服务提供，
// 预处理转码等自有机算任务尚未接入。
func (s *Server) handleCapabilities(w http.ResponseWriter, r *http.Request) {
	if !s.requireChannel(w, r) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"protocol_version":    1,
		"execution_settings":  map[string]any{"profile": s.cfg.Profile},
		"async_models":        []any{},
		"weight_model_delete": false,
	})
}

// handleModelHub 共享权重目录状态。v-cine 目前不需要模型权重。
func (s *Server) handleModelHub(w http.ResponseWriter, r *http.Request) {
	if !s.requireChannel(w, r) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"state": "unavailable"})
}

// handleExecution 执行路由骨架。
func (s *Server) handleExecution(w http.ResponseWriter, r *http.Request) {
	if !s.requireChannel(w, r) {
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "METHOD_NOT_ALLOWED"})
		return
	}
	// 路径形如 /scheduler/executions/{attempt_id}/{start|inspect|cancel}
	parts := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, "/scheduler/executions/"), "/"), "/")
	if len(parts) != 2 || parts[0] == "" {
		writeJSON(w, http.StatusNotFound, map[string]any{"detail": "UNKNOWN_EXECUTION_ROUTE"})
		return
	}
	switch parts[1] {
	case "start", "inspect", "cancel":
	default:
		writeJSON(w, http.StatusNotFound, map[string]any{"detail": "UNKNOWN_EXECUTION_ACTION"})
		return
	}
	writeJSON(w, http.StatusNotImplemented, map[string]any{
		"detail": "NO_TASK_TYPES_REGISTERED",
		"hint":   "v-cine 目前没有需要分节点执行的自有任务",
	})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
