package handler

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/nowen-video/nowen-video/internal/config"
	"github.com/nowen-video/nowen-video/internal/repository"
	"github.com/nowen-video/nowen-video/internal/service"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

type VideoAnalysisHandler struct {
	service *service.VideoAnalysisService
	worker  *service.VideoAnalysisWorker
	cfg     *config.Config
	// ensureServices 惰性创建视频分析服务；可为 nil（测试场景）。
	ensureServices service.EnsureServicesFn
	// computeScheduler 远程算力客户端；可为 nil（未配置）。
	computeScheduler *service.ComputeSchedulerClient
	logger           *zap.SugaredLogger
}

func NewVideoAnalysisHandler(service *service.VideoAnalysisService, worker *service.VideoAnalysisWorker, cfg *config.Config, logger *zap.SugaredLogger) *VideoAnalysisHandler {
	return &VideoAnalysisHandler{service: service, worker: worker, cfg: cfg, logger: logger}
}

// SetEnsureServices 注入视频分析服务延迟创建入口。
func (h *VideoAnalysisHandler) SetEnsureServices(fn service.EnsureServicesFn) {
	h.ensureServices = fn
}

// SetComputeScheduler 注入远程算力客户端（节点管理与部署使用）。
func (h *VideoAnalysisHandler) SetComputeScheduler(scheduler *service.ComputeSchedulerClient) {
	h.computeScheduler = scheduler
}

func (h *VideoAnalysisHandler) SubmitMedia(c *gin.Context) {
	if h.service == nil || !h.service.IsAvailable() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "视频分析服务未启用或配置无效"})
		return
	}
	var request struct {
		MediaID             string `json:"media_id" binding:"required"`
		Force               bool   `json:"force"`
		IncludeDescriptions bool   `json:"include_descriptions"`
	}
	if err := c.ShouldBindJSON(&request); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请提供 media_id"})
		return
	}
	task, reused, err := h.service.SubmitMedia(request.MediaID, service.VideoAnalysisSubmitOptions{
		Force: request.Force, IncludeDescriptions: request.IncludeDescriptions,
	})
	if err != nil {
		status := http.StatusUnprocessableEntity
		if errors.Is(err, gorm.ErrRecordNotFound) {
			status = http.StatusNotFound
		}
		c.JSON(status, gin.H{"error": err.Error()})
		return
	}
	if h.worker != nil {
		h.worker.Notify()
	}
	c.JSON(http.StatusAccepted, gin.H{"data": task, "reused": reused})
}

func (h *VideoAnalysisHandler) BatchSubmit(c *gin.Context) {
	if h.service == nil || !h.service.IsAvailable() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "视频分析服务未启用或配置无效"})
		return
	}
	var request struct {
		MediaIDs            []string `json:"media_ids" binding:"required,min=1,max=500"`
		Force               bool     `json:"force"`
		IncludeDescriptions bool     `json:"include_descriptions"`
	}
	if err := c.ShouldBindJSON(&request); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请提供 1 到 500 个 media_ids"})
		return
	}
	result := h.service.BatchSubmit(request.MediaIDs, service.VideoAnalysisSubmitOptions{
		Force: request.Force, IncludeDescriptions: request.IncludeDescriptions,
	})
	if h.worker != nil && result.Created > 0 {
		h.worker.Notify()
	}
	c.JSON(http.StatusAccepted, gin.H{"data": result})
}

func (h *VideoAnalysisHandler) GetTask(c *gin.Context) {
	if h.service == nil || !h.service.IsAvailable() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "视频分析服务未启用或配置无效"})
		return
	}
	task, err := h.service.GetTask(c.Param("id"))
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "任务不存在"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "查询任务失败"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": task})
}

func (h *VideoAnalysisHandler) GetLatestTaskByMedia(c *gin.Context) {
	if h.service == nil || !h.service.IsAvailable() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "视频分析服务未启用或配置无效"})
		return
	}
	mediaID := c.Query("media_id")
	if mediaID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请提供 media_id"})
		return
	}
	task, err := h.service.GetLatestTaskByMediaID(mediaID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			c.JSON(http.StatusOK, gin.H{"data": nil})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "查询最新任务失败"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": task})
}

func (h *VideoAnalysisHandler) ListTasks(c *gin.Context) {
	if h.service == nil || !h.service.IsAvailable() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "视频分析服务未启用或配置无效"})
		return
	}
	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	pageSize, _ := strconv.Atoi(c.DefaultQuery("page_size", "20"))
	if page < 1 {
		page = 1
	}
	if pageSize < 1 {
		pageSize = 20
	}
	if pageSize > 100 {
		pageSize = 100
	}
	groupByMedia := c.Query("group_by_media") == "true"
	tasks, total, err := h.service.ListTasks(page, pageSize, c.Query("status"), c.Query("library_id"), c.Query("keyword"), c.Query("media_id"), groupByMedia)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "查询任务列表失败"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{
		"tasks": tasks, "total": total, "page": page, "page_size": pageSize,
	}})
}

func (h *VideoAnalysisHandler) RetryTask(c *gin.Context) {
	if h.service == nil || !h.service.IsAvailable() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "视频分析服务未启用或配置无效"})
		return
	}
	task, err := h.service.RetryTask(c.Param("id"))
	if err != nil {
		switch {
		case errors.Is(err, gorm.ErrRecordNotFound):
			c.JSON(http.StatusNotFound, gin.H{"error": "任务不存在"})
		case errors.Is(err, service.ErrVideoAnalysisTaskActive):
			c.JSON(http.StatusConflict, gin.H{"error": "该媒体已有进行中的视频分析任务", "data": task})
		default:
			c.JSON(http.StatusUnprocessableEntity, gin.H{"error": err.Error()})
		}
		return
	}
	if h.worker != nil {
		h.worker.Notify()
	}
	c.JSON(http.StatusAccepted, gin.H{"data": task})
}

func (h *VideoAnalysisHandler) DeleteTask(c *gin.Context) {
	if h.service == nil || !h.service.IsAvailable() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "视频分析服务未启用或配置无效"})
		return
	}
	if err := h.service.DeleteTask(c.Param("id")); err != nil {
		switch {
		case errors.Is(err, gorm.ErrRecordNotFound):
			c.JSON(http.StatusNotFound, gin.H{"error": "任务不存在"})
		case errors.Is(err, service.ErrVideoAnalysisTaskActive):
			c.JSON(http.StatusConflict, gin.H{"error": "分析中的任务不可删除，请等待完成后再删"})
		default:
			c.JSON(http.StatusUnprocessableEntity, gin.H{"error": err.Error()})
		}
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "任务已删除"})
}

func (h *VideoAnalysisHandler) Statistics(c *gin.Context) {
	if h.service == nil || !h.service.IsAvailable() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "视频分析服务未启用或配置无效"})
		return
	}
	counts, err := h.service.Statistics()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "查询任务统计失败"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": counts})
}

func (h *VideoAnalysisHandler) DetailedStatistics(c *gin.Context) {
	if h.service == nil || !h.service.IsAvailable() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "视频分析服务未启用或配置无效"})
		return
	}
	stats, err := h.service.DetailedStatistics()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "查询详细统计失败"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": stats})
}

// GetConfig 返回视频分析服务配置（供前端判断功能可用性）
func (h *VideoAnalysisHandler) GetConfig(c *gin.Context) {
	if h.service == nil || !h.service.IsAvailable() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "视频分析服务未启用或配置无效"})
		return
	}
	config := h.service.GetConfig()
	c.JSON(http.StatusOK, gin.H{"data": config})
}

// GetHealth 返回视频分析服务诊断信息（Scene / Structure 健康状态与关键配置）。
// 与 GetConfig 不同，服务未启用时也返回 200，便于系统设置展示状态。
func (h *VideoAnalysisHandler) GetHealth(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"data": h.service.GetHealth(c.Request.Context())})
}

// ModelHubStatus 查询一个网关模型名在 V-Scheduler 模型仓库的下载状态。
// 用途：describe 阶段因模型缺失失败时，前端据此展示下载入口与进度。
func (h *VideoAnalysisHandler) ModelHubStatus(c *gin.Context) {
	model := strings.TrimSpace(c.Query("model"))
	if model == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请提供 model 参数（如 v-scheduler/ollama-qa/minicpm-v4.6:latest）"})
		return
	}
	client := service.NewModelHubClient(h.cfg.VideoAnalysisSnapshot().ModelHubAPIURL)
	if client == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "未配置 V-Scheduler 模型仓库地址（video_analysis.model_hub_api_url）"})
		return
	}
	status, err := client.Status(c.Request.Context(), model)
	if err != nil {
		respondErr(c, http.StatusBadGateway, "查询 V-Scheduler 模型仓库状态失败", err)
		return
	}
	// 仓库里 ready 只说明模型文件在；网关不认识这个名称时重试仍会 404。
	providerID, apiBase, apiKey := service.ResolveSceneDescribeProvider(h.cfg.AISnapshot())
	service.VerifyGatewayModel(c.Request.Context(), status, providerID, apiBase, apiKey)
	c.JSON(http.StatusOK, gin.H{"data": status})
}

// PullModelHubModel 触发 V-Scheduler 模型仓库下载缺失模型（管理员操作：占用共享存储与带宽）。
func (h *VideoAnalysisHandler) PullModelHubModel(c *gin.Context) {
	var request struct {
		Model string `json:"model" binding:"required"`
	}
	if err := c.ShouldBindJSON(&request); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请提供 model 参数（如 v-scheduler/ollama-qa/minicpm-v4.6:latest）"})
		return
	}
	client := service.NewModelHubClient(h.cfg.VideoAnalysisSnapshot().ModelHubAPIURL)
	if client == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "未配置 V-Scheduler 模型仓库地址（video_analysis.model_hub_api_url）"})
		return
	}
	taskID, err := client.Pull(c.Request.Context(), strings.TrimSpace(request.Model))
	if err != nil {
		switch {
		case errors.Is(err, service.ErrModelHubModelUnsupported):
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		case errors.Is(err, service.ErrModelHubPullConflict):
			c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		default:
			respondErr(c, http.StatusBadGateway, "触发 V-Scheduler 模型仓库下载失败", err)
		}
		return
	}
	operatorID, _ := c.Get("user_id")
	h.logger.Infow("V-Scheduler 模型仓库下载已触发",
		"operator_id", operatorID, "model", request.Model, "task_id", taskID)
	c.JSON(http.StatusAccepted, gin.H{"data": gin.H{"task_id": taskID}})
}

// videoAnalysisSettingsView 是前端读取的视频分析配置视图。
type videoAnalysisSettingsView struct {
	Enabled            bool     `json:"enabled"`
	SceneBaseURL       string   `json:"scene_base_url"`
	StructureBaseURL   string   `json:"structure_base_url"`
	SceneLocalURL      string   `json:"scene_local_url"`
	StructureLocalURL  string   `json:"structure_local_url"`
	SceneBaseURLs      []string `json:"scene_base_urls"`
	StructureBaseURLs  []string `json:"structure_base_urls"`
	RemoteVideoEnabled bool     `json:"remote_video_enabled"`
	AssetDir           string   `json:"asset_dir"`
	DescribeEnabled    bool     `json:"describe_enabled"`
}

// updateVideoAnalysisSettingsRequest 是前端可更新的视频分析配置子集。
// asset_dir 属于数据目录，只读展示，不通过该接口修改；source_token 仅通过配置文件设置。
// media_base_url 无需用户配置：默认使用 compose 服务名，特殊拓扑用环境变量覆盖。
type updateVideoAnalysisSettingsRequest struct {
	Enabled            bool     `json:"enabled"`
	SceneBaseURL       string   `json:"scene_base_url"`
	StructureBaseURL   string   `json:"structure_base_url"`
	SceneLocalURL      string   `json:"scene_local_url"`
	StructureLocalURL  string   `json:"structure_local_url"`
	SceneBaseURLs      []string `json:"scene_base_urls"`
	StructureBaseURLs  []string `json:"structure_base_urls"`
	RemoteVideoEnabled bool     `json:"remote_video_enabled"`
	DescribeEnabled    bool     `json:"describe_enabled"`
}

// GetSettings 返回视频分析可配置项（不要求服务可用，供设置页编辑）。
func (h *VideoAnalysisHandler) GetSettings(c *gin.Context) {
	cfg := h.cfg.VideoAnalysisSnapshot()
	c.JSON(http.StatusOK, gin.H{"data": videoAnalysisSettingsView{
		Enabled:            cfg.Enabled,
		SceneBaseURL:       cfg.SceneBaseURL,
		StructureBaseURL:   cfg.StructureBaseURL,
		SceneLocalURL:      cfg.SceneLocalURL,
		StructureLocalURL:  cfg.StructureLocalURL,
		SceneBaseURLs:      cfg.SceneBaseURLs,
		StructureBaseURLs:  cfg.StructureBaseURLs,
		RemoteVideoEnabled: cfg.RemoteVideoEnabled,
		AssetDir:           cfg.AssetDir,
		DescribeEnabled:    cfg.DescribeEnabled,
	}})
}

// UpdateSettings 保存视频分析可配置项。
// 所有设置（含 enabled 总开关）保存后立即生效，无需重启。
// asset_dir 只读，不在此接口修改；max_concurrent / poll_interval_seconds / job_timeout_minutes 保持现有值。
func (h *VideoAnalysisHandler) UpdateSettings(c *gin.Context) {
	var req updateVideoAnalysisSettingsRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "配置格式错误"})
		return
	}

	updated := h.cfg.VideoAnalysisSnapshot()
	updated.Enabled = req.Enabled
	updated.SceneBaseURL = strings.TrimSpace(req.SceneBaseURL)
	updated.StructureBaseURL = strings.TrimSpace(req.StructureBaseURL)
	// 缺省（null）表示未选择过额外节点：保留现有值，避免旧前端或未携带字段时静默清空。
	// 空白与重复项由 config.SceneURLList / StructureURLList 在读取时统一清理。
	if strings.TrimSpace(req.SceneLocalURL) != "" {
		updated.SceneLocalURL = strings.TrimRight(strings.TrimSpace(req.SceneLocalURL), "/")
	}
	if strings.TrimSpace(req.StructureLocalURL) != "" {
		updated.StructureLocalURL = strings.TrimRight(strings.TrimSpace(req.StructureLocalURL), "/")
	}
	if req.SceneBaseURLs != nil {
		updated.SceneBaseURLs = req.SceneBaseURLs
	}
	if req.StructureBaseURLs != nil {
		updated.StructureBaseURLs = req.StructureBaseURLs
	}
	updated.RemoteVideoEnabled = req.RemoteVideoEnabled
	updated.DescribeEnabled = req.DescribeEnabled

	if updated.Enabled {
		if updated.SceneBaseURL == "" || updated.StructureBaseURL == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "启用视频分析需要填写 Scene 与 Structure 服务地址"})
			return
		}
		if updated.AssetDir == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "启用视频分析需要配置产物目录 asset_dir"})
			return
		}
	}
	// 服务运行时地址会热更新，保存前先校验格式，避免配置已落盘但热更新失败；
	// 启用时即使服务尚未启动也要校验，避免保存后重启才发现地址非法。
	if updated.Enabled || h.service != nil {
		if _, err := service.NewVideoAnalysisClient(updated.SceneURLList(), updated.StructureURLList(), nil); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "服务地址格式无效: " + err.Error()})
			return
		}
	}

	if err := h.cfg.UpdateVideoAnalysisConfig(func(cfg *config.VideoAnalysisConfig) {
		*cfg = updated
	}); err != nil {
		respondErr(c, http.StatusInternalServerError, "保存配置失败", err)
		return
	}
	// 首次经 UI 启用时动态拉起服务。
	if h.service == nil && updated.Enabled && h.ensureServices != nil {
		if svc, worker := h.ensureServices(); svc != nil {
			h.service, h.worker = svc, worker
		}
	}
	// scene_base_url / structure_base_url 支持热更新，保存后立即生效
	if h.service != nil {
		if err := h.service.SetBaseURLs(updated.SceneURLList(), updated.StructureURLList()); err != nil {
			respondErr(c, http.StatusInternalServerError, "热更新服务地址失败", err)
			return
		}
		h.service.SetDescribeEnabled(updated.DescribeEnabled)
		h.service.SetEnabled(updated.Enabled)
	}
	c.Status(http.StatusOK)
}

func (h *VideoAnalysisHandler) Cleanup(c *gin.Context) {
	if h.service == nil || !h.service.IsAvailable() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "视频分析服务未启用或配置无效"})
		return
	}
	var request struct {
		KeepRecent int `json:"keep_recent"`
	}
	if err := c.ShouldBindJSON(&request); err != nil || request.KeepRecent < 1 {
		request.KeepRecent = 5
	}
	deletedCount, err := h.service.CleanupOldTasks(request.KeepRecent)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "清理任务失败"})
		return
	}

	c.JSON(http.StatusOK, gin.H{"data": gin.H{"deleted_count": deletedCount}})
}

func (h *VideoAnalysisHandler) GetMediaResult(c *gin.Context) {
	if h.service == nil || !h.service.IsAvailable() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "视频分析服务未启用或配置无效"})
		return
	}
	result, err := h.service.GetResultByMedia(c.Param("id"), c.Query("task_id"))
	if err != nil {
		switch {
		case errors.Is(err, gorm.ErrRecordNotFound):
			c.JSON(http.StatusNotFound, gin.H{"error": "未找到可展示的视频分析结果"})
		case err.Error() == "media_id is required":
			c.JSON(http.StatusBadRequest, gin.H{"error": "请提供 media_id"})
		default:
			c.JSON(http.StatusInternalServerError, gin.H{"error": "查询视频分析结果失败"})
		}
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": result})
}

func (h *VideoAnalysisHandler) ServeSceneGrid(c *gin.Context) {
	if h.service == nil || !h.service.IsAvailable() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "视频分析服务未启用或配置无效"})
		return
	}
	sceneIndex, err := strconv.Atoi(c.Param("sceneIndex"))
	if err != nil || sceneIndex < 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "sceneIndex 必须是非负整数"})
		return
	}
	file, contentType, modTime, err := h.service.OpenSceneGridByMedia(c.Param("id"), c.Query("task_id"), sceneIndex)
	if err != nil {
		switch {
		case errors.Is(err, gorm.ErrRecordNotFound):
			c.JSON(http.StatusNotFound, gin.H{"error": "九宫格图片不存在"})
		default:
			c.JSON(http.StatusInternalServerError, gin.H{"error": "读取九宫格图片失败"})
		}
		return
	}
	defer file.Close()
	c.Header("Content-Type", contentType)
	c.Header("Cache-Control", "private, max-age=300")
	c.Header("X-Content-Type-Options", "nosniff")
	http.ServeContent(c.Writer, c.Request, filepath.Base(file.Name()), modTime, file)
}

// sceneSearchMaxMediaIDs 单次检索允许的影片数量上限。
const sceneSearchMaxMediaIDs = 500

// sceneSearchMediaIDs 汇总 media_id 与 media_ids，去空去重。
// media_ids 支持逗号分隔与重复传参两种写法。
func sceneSearchMediaIDs(c *gin.Context) []string {
	out := make([]string, 0, 4)
	seen := make(map[string]struct{}, 4)
	add := func(raw string) {
		for _, part := range strings.Split(raw, ",") {
			id := strings.TrimSpace(part)
			if id == "" {
				continue
			}
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			out = append(out, id)
		}
	}
	add(c.Query("media_id"))
	for _, raw := range c.QueryArray("media_ids") {
		add(raw)
	}
	return out
}

// SearchScenes 搜索场景
// q          文本查询（必需）
// mode       检索目标：
//
//	text  （默认）文搜文：查询文本 vs 场景描述文本 embedding
//	image 文搜图：查询文本 vs 场景视觉 embedding（同一 SigLIP2 模型空间）
//
// limit      返回条数（默认 20，最大 100）
// library_id 只检索该媒体库（可选）
// media_id   只检索该影片（可选）
// media_ids  只检索这些影片，逗号分隔或重复传参（可选）
func (h *VideoAnalysisHandler) SearchScenes(c *gin.Context) {
	if h.service == nil || !h.service.IsAvailable() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "视频分析服务未启用"})
		return
	}
	query := c.Query("q")
	limit, _ := strconv.Atoi(c.DefaultQuery("limit", "20"))
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	mode := c.DefaultQuery("mode", "text")
	if query == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "缺少查询参数 q（文本查询）"})
		return
	}
	mediaIDs := sceneSearchMediaIDs(c)
	if len(mediaIDs) > sceneSearchMaxMediaIDs {
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("media_ids 数量超过上限 %d", sceneSearchMaxMediaIDs)})
		return
	}
	filter := repository.SceneSearchFilter{
		LibraryID: c.Query("library_id"),
		MediaIDs:  mediaIDs,
	}
	var results []repository.SceneSearchResult
	var err error
	switch mode {
	case "image":
		results, err = h.service.SearchScenesByTextToImage(query, limit, filter)
	default:
		results, err = h.service.SearchScenesByTextQuery(query, limit, filter)
	}
	if err != nil {
		respondErr(c, http.StatusInternalServerError, "场景搜索失败", err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": results})
}

// ListScenesByTask 获取某次视频分析的所有场景
func (h *VideoAnalysisHandler) ListScenesByTask(c *gin.Context) {
	if h.service == nil || !h.service.IsAvailable() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "视频分析服务未启用"})
		return
	}
	taskID := c.Param("id")
	if taskID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "taskId 是必填参数"})
		return
	}
	scenes, err := h.service.GetScenesByTaskID(taskID)
	if err != nil {
		respondErr(c, http.StatusInternalServerError, "查询场景失败", err)
		return
	}
	// 列表接口排除 embedding 向量（768维 float32 → ~3KB/个，避免响应过大）
	type sceneListItem struct {
		ID                  string  `json:"id"`
		VideoAnalysisTaskID string  `json:"video_analysis_task_id"`
		SceneIndex          int     `json:"scene_index"`
		StartTime           float64 `json:"start_time"`
		EndTime             float64 `json:"end_time"`
		ImagePath           string  `json:"image_path"`
		Description         string  `json:"description"`
		Status              string  `json:"status"`
		Error               string  `json:"error"`
		CreatedAt           string  `json:"created_at"`
	}
	items := make([]sceneListItem, 0, len(scenes))
	for _, s := range scenes {
		items = append(items, sceneListItem{
			ID:                  s.ID,
			VideoAnalysisTaskID: s.VideoAnalysisTaskID,
			SceneIndex:          s.SceneIndex,
			StartTime:           s.StartTime,
			EndTime:             s.EndTime,
			ImagePath:           s.ImagePath,
			Description:         s.Description,
			Status:              s.Status,
			Error:               s.Error,
			CreatedAt:           s.CreatedAt.Format("2006-01-02T15:04:05Z07:00"),
		})
	}
	c.JSON(http.StatusOK, gin.H{"scenes": items})
}

// GetWorkflow 获取任务工作流状态
func (h *VideoAnalysisHandler) GetWorkflow(c *gin.Context) {
	if h.service == nil || !h.service.IsAvailable() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "视频分析服务未启用"})
		return
	}
	workflow, err := h.service.GetWorkflow(c.Param("id"))
	if err != nil {
		respondErr(c, http.StatusInternalServerError, "查询工作流状态失败", err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": workflow})
}

// RunStage 执行单个阶段
func (h *VideoAnalysisHandler) RunStage(c *gin.Context) {
	if h.service == nil || !h.service.IsAvailable() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "视频分析服务未启用"})
		return
	}
	var request struct {
		Stage string `json:"stage" binding:"required"`
	}
	if err := c.ShouldBindJSON(&request); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请提供 stage 参数 (detect/structure/describe)"})
		return
	}
	if err := h.service.RunStage(c.Request.Context(), c.Param("id"), request.Stage); err != nil {
		respondErr(c, http.StatusInternalServerError, "", err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "阶段已启动"})
}

// RunAll 从第一个未完成阶段跑到尾
func (h *VideoAnalysisHandler) RunAll(c *gin.Context) {
	if h.service == nil || !h.service.IsAvailable() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "视频分析服务未启用"})
		return
	}
	if err := h.service.RunAll(c.Request.Context(), c.Param("id")); err != nil {
		respondErr(c, http.StatusInternalServerError, "", err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "任务已全部执行完成"})
}

// RunMissing 自动补齐缺失阶段
func (h *VideoAnalysisHandler) RunMissing(c *gin.Context) {
	if h.service == nil || !h.service.IsAvailable() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "视频分析服务未启用"})
		return
	}
	if err := h.service.RunMissing(c.Request.Context(), c.Param("id")); err != nil {
		respondErr(c, http.StatusInternalServerError, "", err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "缺失阶段已补齐"})
}

// ==================== 远程算力（V-Scheduler /tasks）====================

type computeSchedulerSettingsView struct {
	Enabled        bool              `json:"enabled"`
	BaseURL        string            `json:"base_url"`
	TokenSet       bool              `json:"token_set"`
	TimeoutSeconds int               `json:"timeout_seconds"`
	WorkerImages   map[string]string `json:"worker_images"`
	// RoleImages 是 role -> profile -> 默认镜像，供界面按角色预填。
	RoleImages map[string]map[string]string `json:"role_images"`
	// Available 表示进程内已有可用的调度器客户端。
	Available bool `json:"available"`
}

type updateComputeSchedulerSettingsRequest struct {
	Enabled        bool   `json:"enabled"`
	BaseURL        string `json:"base_url"`
	Token          string `json:"token"`
	ClearToken     bool   `json:"clear_token"`
	TimeoutSeconds int    `json:"timeout_seconds"`
	// WorkerImages 传非 null 时整体替换默认镜像映射；省略保持原值。
	WorkerImages map[string]string `json:"worker_images"`
	// RoleImages 传非 null 时整体替换角色镜像映射；省略保持原值。
	RoleImages map[string]map[string]string `json:"role_images"`
}

func computeSchedulerView(cfg config.ComputeSchedulerConfig, available bool) computeSchedulerSettingsView {
	return computeSchedulerSettingsView{
		Enabled:        cfg.Enabled,
		BaseURL:        cfg.BaseURL,
		TokenSet:       strings.TrimSpace(cfg.Token) != "",
		TimeoutSeconds: cfg.TimeoutSeconds,
		WorkerImages:   cfg.WorkerImages,
		RoleImages:     cfg.RoleImages,
		Available:      available,
	}
}

// GetComputeSchedulerSettings 返回远程算力配置（token 只回报是否已设置）。
func (h *VideoAnalysisHandler) GetComputeSchedulerSettings(c *gin.Context) {
	cfg := h.cfg.ComputeSchedulerSnapshot()
	c.JSON(http.StatusOK, gin.H{"data": computeSchedulerView(cfg, h.computeScheduler != nil)})
}

// UpdateComputeSchedulerSettings 保存远程算力配置并立即生效。
func (h *VideoAnalysisHandler) UpdateComputeSchedulerSettings(c *gin.Context) {
	var req updateComputeSchedulerSettingsRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "配置格式错误"})
		return
	}

	current := h.cfg.ComputeSchedulerSnapshot()
	updated := current
	updated.Enabled = req.Enabled
	updated.BaseURL = strings.TrimSpace(req.BaseURL)
	if req.TimeoutSeconds > 0 {
		updated.TimeoutSeconds = req.TimeoutSeconds
	}
	if req.WorkerImages != nil {
		updated.WorkerImages = map[string]string{}
		for profile, image := range req.WorkerImages {
			profile = strings.TrimSpace(profile)
			image = strings.TrimSpace(image)
			if profile != "" && image != "" {
				updated.WorkerImages[profile] = image
			}
		}
	}
	if req.RoleImages != nil {
		updated.RoleImages = cleanRoleImages(req.RoleImages)
	}
	switch {
	case req.ClearToken:
		updated.Token = ""
	case strings.TrimSpace(req.Token) != "":
		updated.Token = strings.TrimSpace(req.Token)
	}

	if updated.Enabled {
		if updated.BaseURL == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "启用远程算力需要填写调度器地址"})
			return
		}
	}

	// 先校验地址，避免配置已落盘但运行时热更新失败。
	probe, err := service.NewComputeSchedulerClient(updated, nil)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "调度器地址无效: " + err.Error()})
		return
	}

	if err := h.cfg.UpdateComputeSchedulerConfig(func(cfg *config.ComputeSchedulerConfig) {
		*cfg = updated
	}); err != nil {
		respondErr(c, http.StatusInternalServerError, "保存配置失败", err)
		return
	}

	if h.computeScheduler == nil {
		h.computeScheduler = probe
	} else if err := h.computeScheduler.Update(updated); err != nil {
		respondErr(c, http.StatusInternalServerError, "热更新调度器配置失败", err)
		return
	}

	// 首次开启远程算力且视频分析已启用时，动态拉起服务。
	// 承载客户端在服务启动时创建并注入，热更新用的是同一个对象。
	if h.service == nil && updated.Enabled && h.cfg.VideoAnalysisSnapshot().Enabled && h.ensureServices != nil {
		if svc, worker := h.ensureServices(); svc != nil {
			h.service, h.worker = svc, worker
		}
	}
	c.Status(http.StatusOK)
}

// cleanRoleImages 丢弃空值、非法角色与空 Profile，避免部署时提交非法条目。
func cleanRoleImages(raw map[string]map[string]string) map[string]map[string]string {
	cleaned := map[string]map[string]string{}
	for role, byProfile := range raw {
		role = strings.TrimSpace(role)
		if role != service.DeploymentRoleWorker && role != service.DeploymentRoleScene && role != service.DeploymentRoleStructure {
			continue
		}
		for profile, image := range byProfile {
			profile = strings.TrimSpace(profile)
			image = strings.TrimSpace(image)
			if profile == "" || image == "" {
				continue
			}
			if cleaned[role] == nil {
				cleaned[role] = map[string]string{}
			}
			cleaned[role][profile] = image
		}
	}
	return cleaned
}

// 节点探测超时：单节点 3 秒，全部节点合计 8 秒。
const (
	availableNodesProbePerNode = 3 * time.Second
	availableNodesProbeTimeout = 8 * time.Second
)

// AvailableNodes 列出 V-Scheduler 节点，并探测哪些节点上跑着场景检测与结构化服务。
//
// 判定依据是节点上 video-structure 的 /api/health，不是 V-Scheduler 的安装记录：
// /managed-nodes 不包含「哪台机器装了什么应用」。
func (h *VideoAnalysisHandler) AvailableNodes(c *gin.Context) {
	if h.computeScheduler == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "远程算力未配置：先在节点管理里填写 V-Scheduler 地址与 token"})
		return
	}
	cfg := h.computeScheduler.Config()
	ctx, cancel := context.WithTimeout(c.Request.Context(), time.Duration(maxInt(cfg.TimeoutSeconds, 5))*time.Second)
	defer cancel()

	nodes, err := h.computeScheduler.ManagedNodes(ctx)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": computeErrorMessage(err)})
		return
	}

	probeCtx, probeCancel := context.WithTimeout(c.Request.Context(), availableNodesProbeTimeout)
	defer probeCancel()
	candidates := service.ProbeVideoAnalysisNodes(
		probeCtx, nodes, service.DefaultSceneHostPort, service.DefaultStructureHostPort, availableNodesProbePerNode,
	)
	// 自管部署的端口由 Scheduler 分配，不在默认端口上，单独作为候选。
	candidates = append(candidates, h.deploymentCandidates(probeCtx, nodes)...)
	if h.logger != nil {
		// 下拉框只展示这里返回的候选，排障时直接看这些地址。
		entries := make([]string, 0, len(candidates))
		for _, candidate := range candidates {
			entries = append(entries, fmt.Sprintf("%s|%s|scene=%t|structure=%t",
				candidate.Name, firstNonEmpty(candidate.SceneURL, candidate.StructureURL), candidate.SceneOK, candidate.StructureOK))
		}
		h.logger.Debugw("video analysis node candidates", "count", len(candidates), "items", entries)
	}

	va := h.cfg.VideoAnalysisSnapshot()
	// 远端节点要自己回源拉流：媒体源地址必须是它能访问到的地址。
	mediaProblem := service.MediaSourceProblem(va.MediaBaseURL, va.MediaBasePort, append(va.SceneURLList(), va.StructureURLList()...))
	scenePrimary := strings.TrimRight(strings.TrimSpace(va.SceneBaseURL), "/")
	structurePrimary := strings.TrimRight(strings.TrimSpace(va.StructureBaseURL), "/")
	sceneExtras := make(map[string]bool, len(va.SceneBaseURLs))
	for _, u := range va.SceneBaseURLs {
		sceneExtras[strings.TrimRight(strings.TrimSpace(u), "/")] = true
	}
	structureExtras := make(map[string]bool, len(va.StructureBaseURLs))
	for _, u := range va.StructureBaseURLs {
		structureExtras[strings.TrimRight(strings.TrimSpace(u), "/")] = true
	}

	items := make([]gin.H, 0, len(candidates))
	for _, candidate := range candidates {
		items = append(items, gin.H{
			"node_id": candidate.NodeID, "name": candidate.Name, "address": candidate.Address,
			"status": candidate.Status, "profile": candidate.Profile,
			"scene_url": candidate.SceneURL, "scene_ok": candidate.SceneOK,
			"scene_error": candidate.SceneError, "scene_selected": sceneExtras[candidate.SceneURL],
			"scene_primary": candidate.SceneURL == scenePrimary && scenePrimary != "",
			"structure_url": candidate.StructureURL, "structure_ok": candidate.StructureOK,
			"structure_error": candidate.StructureErr, "structure_selected": structureExtras[candidate.StructureURL],
			"structure_primary": candidate.StructureURL == structurePrimary && structurePrimary != "",
		})
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{
		"items":             items,
		"scene_primary":     scenePrimary,
		"structure_primary": structurePrimary,
		"media_problem":     mediaProblem,
	}})
}

// deploymentCandidates 把本应用自己部署的场景检测 / 结构化服务列成候选节点。
//
// 部署的宿主端口由 Scheduler 从 42000-42999 分配，按节点地址拼默认端口探测不到。
func (h *VideoAnalysisHandler) deploymentCandidates(ctx context.Context, nodes []service.ComputeNode) []service.VideoAnalysisNodeCandidate {
	if h.computeScheduler == nil {
		return nil
	}
	deployments, err := h.computeScheduler.Deployments(ctx)
	if err != nil {
		return nil
	}
	names := make(map[string]service.ComputeNode, len(nodes))
	for _, node := range nodes {
		names[node.ID] = node
	}
	endpoints := make([]service.DeploymentEndpoint, 0, len(deployments))
	for _, deployment := range deployments {
		if deployment.State != "running" || strings.TrimSpace(deployment.Endpoint) == "" {
			continue
		}
		node := names[deployment.TargetID]
		name := deployment.Host
		if node.Name != "" {
			name = node.Name
		}
		endpoints = append(endpoints, service.DeploymentEndpoint{
			ID: deployment.ID, NodeID: deployment.TargetID, Name: name,
			Address: node.Address, Profile: deployment.Profile,
			Role: deploymentRole(deployment.Config), Endpoint: deployment.Endpoint,
		})
	}
	return service.ProbeDeploymentCandidates(ctx, endpoints, availableNodesProbePerNode)
}

// ComputeNodes 节点管理面板：节点清单、部署、授权与镜像。
//
// 一次性返回渲染表格所需的全部数据；单项失败只记在对应字段，不整体失败。
func (h *VideoAnalysisHandler) ComputeNodes(c *gin.Context) {
	if h.computeScheduler == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "远程算力未配置：请先填写调度器地址与 token 并保存"})
		return
	}
	cfg := h.computeScheduler.Config()
	ctx, cancel := context.WithTimeout(c.Request.Context(), time.Duration(maxInt(cfg.TimeoutSeconds, 5))*time.Second)
	defer cancel()

	payload := gin.H{
		"app_id":              cfg.AppID,
		"images":              cfg.WorkerImages,
		"role_images":         cfg.RoleImages,
		"role_image_defaults": cfg.RoleImageDefaults,
		"nodes":               []any{},
		"workers":             []any{},
		"access":              nil,
	}
	if nodes, err := h.computeScheduler.ManagedNodes(ctx); err == nil {
		payload["nodes"] = nodes
	} else {
		payload["nodes_error"] = computeErrorMessage(err)
	}
	if deployments, err := h.computeScheduler.Deployments(ctx); err == nil {
		// 行内展示每个部署已登记的 executor，供「设为场景检测/结构化」使用。
		rows := make([]gin.H, 0, len(deployments))
		for _, deployment := range deployments {
			if deployment.State == "removed" || deployment.State == "deleting" {
				// removed/deleting 都没有可操作的容器：removed 已删干净，
				// deleting 正在删。留着只会让人重复点「删除」或「启动」。
				continue
			}
			row := gin.H{
				"id": deployment.ID, "target_id": deployment.TargetID, "target_kind": deployment.TargetKind,
				"host": deployment.Host, "profile": deployment.Profile, "image": deployment.Image,
				"state": deployment.State, "endpoint": deployment.Endpoint, "last_error": deployment.LastError,
				"role": deploymentRole(deployment.Config), "executors": []any{},
			}
			if executors, eerr := h.computeScheduler.DeploymentExecutors(ctx, deployment.ID); eerr == nil {
				row["executors"] = executors
			}
			rows = append(rows, row)
		}
		payload["workers"] = rows
	} else {
		payload["workers_error"] = computeErrorMessage(err)
	}
	if access, err := h.computeScheduler.Access(ctx, cfg.AppID); err == nil {
		payload["access"] = access
	} else {
		payload["access_error"] = computeErrorMessage(err)
	}
	c.JSON(http.StatusOK, gin.H{"data": payload})
}

// DeployComputeWorker 在指定节点部署本应用的 Worker。
func (h *VideoAnalysisHandler) DeployComputeWorker(c *gin.Context) {
	if h.computeScheduler == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "远程算力未配置：请先填写调度器地址与 token 并保存"})
		return
	}
	var req struct {
		NodeID  string `json:"node_id"`
		Target  string `json:"target_kind"`
		Profile string `json:"profile"`
		Image   string `json:"image"`
		Role    string `json:"role"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}
	nodeID := strings.TrimSpace(req.NodeID)
	profile := strings.TrimSpace(req.Profile)
	if nodeID == "" || profile == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "缺少节点或硬件 Profile"})
		return
	}
	role, roleErr := normalizeDeploymentRole(req.Role)
	if roleErr != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": roleErr.Error()})
		return
	}
	cfg := h.computeScheduler.Config()
	ctx, cancel := context.WithTimeout(c.Request.Context(), time.Duration(maxInt(cfg.TimeoutSeconds, 5))*time.Second)
	defer cancel()
	// 已安装应用在 Compose 声明 x-v-scheduler-backend-images 时，镜像清单与
	// 「自动访问」都由调度器下发；只有自动访问才能使用私有通道模式。
	access, accessErr := h.computeScheduler.Access(ctx, cfg.AppID)
	channelMode := accessErr == nil && access != nil && access.Automatic
	image := strings.TrimSpace(req.Image)
	if image == "" {
		image = strings.TrimSpace(cfg.RoleImages[role][profile])
	}
	if image == "" && role == service.DeploymentRoleWorker {
		// 旧配置只存了 Worker 的镜像，继续兼容。
		image = strings.TrimSpace(cfg.WorkerImages[profile])
	}
	if image == "" && access != nil {
		image = strings.TrimSpace(access.Images[profile])
	}
	if image == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "尚未配置该角色的镜像：请在部署表单里填写并勾选「记为默认值」，或配置 compute_scheduler.role_images，或在 V-Scheduler 授权本应用该 Profile 的镜像"})
		return
	}
	if err := service.ValidateWorkerImage(image); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	kind := strings.TrimSpace(req.Target)
	if kind == "" {
		kind = "ssh"
	}
	deployment, err := h.computeScheduler.CreateDeployment(ctx, service.ComputeDeploymentInput{
		RequestKey:    workerRequestKey(nodeID, profile, role),
		TargetKind:    kind,
		TargetID:      nodeID,
		Profile:       profile,
		Image:         image,
		Role:          role,
		ContainerPort: service.RoleContainerPort(role, cfg.WorkerContainerPort),
		ChannelMode:   channelMode,
	})
	if err != nil {
		c.JSON(computeStatusOf(err), gin.H{"error": computeErrorMessage(err)})
		return
	}
	// 部署即启动：调度器会自动拉起 pending，落到 failed/stopped 时重试一次，
	// 然后等它离开 pending，避免界面先显示「未启动」再要求点一次「启动」。
	if deployment.State == "failed" || deployment.State == "stopped" {
		if err := h.computeScheduler.StartDeployment(ctx, deployment.ID); err != nil {
			c.JSON(computeStatusOf(err), gin.H{"error": computeErrorMessage(err)})
			return
		}
		if latest, err := h.computeScheduler.Deployment(ctx, deployment.ID); err == nil {
			deployment = latest
		}
	}
	c.JSON(http.StatusOK, gin.H{"data": h.settleDeployment(ctx, deployment)})
}

// computeSettleInterval 部署后读取状态的间隔；总等待约 8×间隔。
const computeSettleInterval = 500 * time.Millisecond

// settleDeployment 按短间隔读取部署状态，直到离开 pending 或超时。
//
// 容器起不来时调度器会把状态改成 failed 并写入 last_error，
// 这里尽早把它读回来，界面就能直接显示原因。
func (h *VideoAnalysisHandler) settleDeployment(ctx context.Context, deployment *service.ComputeDeployment) *service.ComputeDeployment {
	for attempt := 0; attempt < 8 && deployment.State == "pending"; attempt++ {
		select {
		case <-ctx.Done():
			return deployment
		case <-time.After(computeSettleInterval):
		}
		latest, err := h.computeScheduler.Deployment(ctx, deployment.ID)
		if err != nil {
			return deployment
		}
		deployment = latest
	}
	return deployment
}

// CheckComputeWorker 刷新一个部署的状态。
func (h *VideoAnalysisHandler) CheckComputeWorker(c *gin.Context) {
	if h.computeScheduler == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "远程算力未配置"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), time.Duration(maxInt(h.computeScheduler.Config().TimeoutSeconds, 5))*time.Second)
	defer cancel()
	deployment, err := h.computeScheduler.Deployment(ctx, strings.TrimSpace(c.Param("id")))
	if err != nil {
		c.JSON(computeStatusOf(err), gin.H{"error": computeErrorMessage(err)})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": deployment, "check": probeComputeWorker(ctx, deployment)})
}

// ComputeWorkerCheck 「检查」的结论：这个 Worker 现在能不能用。
type ComputeWorkerCheck struct {
	// OK 为 true 表示容器在运行且服务应答了健康接口。
	OK bool `json:"ok"`
	// Reason 是给界面用的判定码：ok / not_running / no_endpoint / unreachable。
	Reason   string `json:"reason"`
	State    string `json:"state"`
	Endpoint string `json:"endpoint"`
	// Mode 来自 Worker 的 /healthz，例如 v-cine-worker-v1。
	Mode       string `json:"mode,omitempty"`
	HTTPStatus int    `json:"http_status,omitempty"`
	Detail     string `json:"detail,omitempty"`
}

// computeProbeTimeout 单次探测 Worker 的超时。
const computeProbeTimeout = 3 * time.Second

// firstNonEmpty 返回第一个非空字符串，日志里用来挑出候选的主地址。
func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

// computeHealthPath 返回角色对应的健康接口。
//
// v-cine Worker 自己暴露 /healthz；video-structure 的两个服务在 /api/health。
func computeHealthPath(role string) string {
	switch role {
	case service.DeploymentRoleScene, service.DeploymentRoleStructure:
		return "/api/health"
	}
	return "/healthz"
}

// probeComputeWorker 判断部署是否可用。
//
// 调度器的 state 只说明容器在跑；能不能用还要看服务是否应答健康接口。
// 探测地址取自调度器返回的端点，只允许 http/https。
func probeComputeWorker(ctx context.Context, deployment *service.ComputeDeployment) ComputeWorkerCheck {
	check := ComputeWorkerCheck{State: deployment.State, Endpoint: deployment.Endpoint}
	if deployment.State != "running" {
		check.Reason = "not_running"
		check.Detail = deployment.LastError
		return check
	}
	target, err := url.Parse(strings.TrimSpace(deployment.Endpoint))
	if deployment.Endpoint == "" || err != nil || (target.Scheme != "http" && target.Scheme != "https") || target.Host == "" {
		check.Reason = "no_endpoint"
		return check
	}
	target.Path = strings.TrimRight(target.Path, "/") + computeHealthPath(deploymentRole(deployment.Config))
	probeCtx, cancel := context.WithTimeout(ctx, computeProbeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, target.String(), nil)
	if err != nil {
		check.Reason = "unreachable"
		check.Detail = err.Error()
		return check
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		check.Reason = "unreachable"
		check.Detail = err.Error()
		return check
	}
	defer resp.Body.Close()
	check.HTTPStatus = resp.StatusCode
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	if resp.StatusCode != http.StatusOK {
		check.Reason = "unreachable"
		check.Detail = fmt.Sprintf("HTTP %d", resp.StatusCode)
		return check
	}
	var health struct {
		Status string `json:"status"`
		Mode   string `json:"mode"`
		// video-structure 把 status 放在统一响应信封的 data 里。
		Data *struct {
			Status string `json:"status"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &health); err != nil {
		check.Reason = "unreachable"
		check.Detail = "Worker 健康检查返回的不是 JSON"
		return check
	}
	if health.Status == "" && health.Data != nil {
		health.Status = health.Data.Status
	}
	if health.Status != "ok" {
		check.Reason = "unreachable"
		check.Detail = "Worker 健康检查没有返回 ok"
		return check
	}
	check.OK = true
	check.Reason = "ok"
	check.Mode = health.Mode
	return check
}

// DeleteComputeWorker 删除部署并释放端口。
func (h *VideoAnalysisHandler) DeleteComputeWorker(c *gin.Context) {
	if h.computeScheduler == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "远程算力未配置"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), time.Duration(maxInt(h.computeScheduler.Config().TimeoutSeconds, 5))*time.Second)
	defer cancel()
	deployment, err := h.computeScheduler.RemoveDeployment(ctx, strings.TrimSpace(c.Param("id")))
	if err != nil {
		c.JSON(computeStatusOf(err), gin.H{"error": computeErrorMessage(err)})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": deployment})
}

// workerRequestKey 生成部署幂等键。
//
// 末尾带随机后缀：removed 是终态，同一 request_key 重放只会返回那条旧记录
// （调度器按 request_key 去重），不会真的重新部署。
func workerRequestKey(nodeID, profile, role string) string {
	raw := "v-cine-" + nodeID + "-" + profile
	if role != "" && role != service.DeploymentRoleWorker {
		// 同一节点同一 Profile 要能同时跑场景检测、结构化与 Worker，键必须区分角色。
		raw += "-" + role
	}
	cleaned := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			return r
		}
		return '-'
	}, raw)
	suffix := "-" + randomHex(4)
	// identifier 上限 96，后缀必须保留。
	if max := 96 - len(suffix); len(cleaned) > max {
		cleaned = cleaned[:max]
	}
	return cleaned + suffix
}

// deploymentRole 从部署配置里取角色；旧部署没有该字段，按 Worker 处理。
func deploymentRole(config map[string]any) string {
	if role, ok := config["role"].(string); ok && role != "" {
		return role
	}
	return service.DeploymentRoleWorker
}

// normalizeDeploymentRole 校验部署角色；空值按 Worker 处理。
func normalizeDeploymentRole(raw string) (string, error) {
	switch role := strings.TrimSpace(raw); role {
	case "", service.DeploymentRoleWorker:
		return service.DeploymentRoleWorker, nil
	case service.DeploymentRoleScene, service.DeploymentRoleStructure:
		return role, nil
	default:
		return "", errors.New("未知的部署角色：只能是 worker、scene-detect 或 structure")
	}
}

// randomHex 返回 2*n 位小写十六进制随机串。
func randomHex(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		// 随机源不可用时退回时间戳，保证键仍唯一。
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return hex.EncodeToString(buf)
}

// computeStatusOf 把调度器错误映射成 HTTP 状态。
func computeStatusOf(err error) int {
	if e, ok := err.(*service.ComputeSchedulerError); ok {
		switch e.StatusCode {
		case http.StatusConflict:
			return http.StatusConflict
		case http.StatusNotFound:
			return http.StatusNotFound
		case http.StatusForbidden, http.StatusUnauthorized:
			return http.StatusForbidden
		case http.StatusUnprocessableEntity:
			return http.StatusBadRequest
		}
	}
	return http.StatusBadGateway
}

// computeErrorMessage 返回可读错误（优先用提示文案）。
func computeErrorMessage(err error) string {
	if e, ok := err.(*service.ComputeSchedulerError); ok {
		if hint := e.Hint(); hint != "" {
			return hint
		}
	}
	return err.Error()
}

// StartComputeWorker 启动/重试本应用在 V-Scheduler 上的 Worker 部署。
func (h *VideoAnalysisHandler) StartComputeWorker(c *gin.Context) {
	h.changeComputeWorker(c, true)
}

// StopComputeWorker 停止本应用在 V-Scheduler 上的 Worker 部署。
func (h *VideoAnalysisHandler) StopComputeWorker(c *gin.Context) {
	h.changeComputeWorker(c, false)
}

func (h *VideoAnalysisHandler) changeComputeWorker(c *gin.Context, start bool) {
	if h.computeScheduler == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "远程算力未配置：请先填写调度器地址与 token 并保存"})
		return
	}
	id := strings.TrimSpace(c.Param("id"))
	if id == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "缺少部署 ID"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), time.Duration(maxInt(h.computeScheduler.Config().TimeoutSeconds, 5))*time.Second)
	defer cancel()
	var err error
	if start {
		err = h.computeScheduler.StartDeployment(ctx, id)
	} else {
		err = h.computeScheduler.StopDeployment(ctx, id)
	}
	if err != nil {
		status := http.StatusBadGateway
		message := err.Error()
		if e, ok := err.(*service.ComputeSchedulerError); ok {
			switch e.StatusCode {
			case http.StatusConflict:
				status = http.StatusConflict
			case http.StatusNotFound:
				status = http.StatusNotFound
			case http.StatusForbidden, http.StatusUnauthorized:
				status = http.StatusForbidden
			}
			message = e.Hint()
		}
		c.JSON(status, gin.H{"error": message})
		return
	}
	c.Status(http.StatusOK)
}

// computeClientForRequest 用请求覆盖项或已保存配置构造一次性客户端。
func (h *VideoAnalysisHandler) computeClientForRequest(c *gin.Context, req updateComputeSchedulerSettingsRequest) (*service.ComputeSchedulerClient, bool) {
	cfg := h.cfg.ComputeSchedulerSnapshot()
	if strings.TrimSpace(req.BaseURL) != "" {
		cfg.BaseURL = strings.TrimSpace(req.BaseURL)
	}
	if req.TimeoutSeconds > 0 {
		cfg.TimeoutSeconds = req.TimeoutSeconds
	}
	if strings.TrimSpace(req.Token) != "" {
		cfg.Token = strings.TrimSpace(req.Token)
	}
	client, err := service.NewComputeSchedulerClient(cfg, nil)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "调度器地址无效: " + err.Error()})
		return nil, false
	}
	return client, true
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
