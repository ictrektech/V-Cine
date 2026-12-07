package service

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
)

const maxVideoAnalysisResponseBytes = 4 << 20

type SceneBoundary struct {
	SceneIndex int     `json:"scene_index"`
	StartFrame int64   `json:"start_frame"`
	EndFrame   int64   `json:"end_frame"`
	StartTime  float64 `json:"start_time"`
	EndTime    float64 `json:"end_time"`
}

type DetectJobRequest struct {
	VideoPath     string  `json:"video_path"`
	Threshold     float64 `json:"threshold,omitempty"`
	MaxScenes     int     `json:"max_scenes,omitempty"`
	ScaleWidth    int     `json:"scale_width,omitempty"`
	DecodeThreads int     `json:"decode_threads,omitempty"`
}

type StructureJobRequest struct {
	VideoPath   string          `json:"video_path"`
	DetectJobID string          `json:"detect_job_id,omitempty"`
	Scenes      []SceneBoundary `json:"scenes,omitempty"`
	FrameGrid   bool            `json:"frame_grid"`
	GridRows    int             `json:"grid_rows,omitempty"`
	GridCols    int             `json:"grid_cols,omitempty"`
}

// DescribeModelCfg 场景描述阶段调用的 LLM 配置
// 由 Nowen 的 AI 配置动态注入，不持久化到外部服务
type DescribeModelCfg struct {
	BaseURL        string `json:"base_url"`
	APIKey         string `json:"api_key"`
	ModelName      string `json:"model_name"`
	MaxConcurrency int    `json:"max_concurrency"`
}

type DescribeJobRequest struct {
	StructureJobID string            `json:"structure_job_id"`
	Force          bool              `json:"force"`
	ModelCfg       *DescribeModelCfg `json:"model_cfg,omitempty"`
}

type ExternalJobRef struct {
	JobID   string `json:"job_id"`
	Status  string `json:"status"`
	PollURL string `json:"poll_url"`
	// BaseURL 是实际接受该 job 的节点地址，由客户端在提交后回填（不来自响应体）。
	// 多节点时后续轮询、产物下载、释放都必须带回去。
	BaseURL string `json:"-"`
}

type ExternalJobError struct {
	Code    string          `json:"code"`
	Message string          `json:"message"`
	Detail  json.RawMessage `json:"detail"`
}

type ExternalJob struct {
	JobID      string `json:"job_id"`
	Type       string `json:"type"`
	Status     string `json:"status"`
	CreatedAt  int64  `json:"created_at"`
	StartedAt  int64  `json:"started_at"`
	FinishedAt int64  `json:"finished_at"`
	Attempt    int    `json:"attempt"`
	// Progress 任务执行中非空，格式 "已完成/总数"（如 "12/73"）；尽力而为字段。
	Progress string            `json:"progress,omitempty"`
	Result   json.RawMessage   `json:"result"`
	Error    *ExternalJobError `json:"error"`
	// Artifact 为 structure job 可下载产物清单；服务端未实现或无产物时为 nil。
	Artifact *VideoAnalysisArtifact `json:"artifact"`
}

type VideoAnalysisHealth struct {
	Status  string `json:"status"`
	Service string `json:"service"`
}

type VideoAnalysisAPIError struct {
	HTTPStatus int
	Code       int
	Message    string
}

func (e *VideoAnalysisAPIError) Error() string {
	if e.HTTPStatus != 0 {
		return fmt.Sprintf("video analysis API error: http=%d code=%d message=%s", e.HTTPStatus, e.Code, e.Message)
	}
	return fmt.Sprintf("video analysis API error: code=%d message=%s", e.Code, e.Message)
}

type VideoAnalysisClient struct {
	sceneBases     atomic.Pointer[[]*url.URL]
	structureBases atomic.Pointer[[]*url.URL]
	// next 轮转起点计数器：让连续提交分摊到不同节点。
	next atomic.Uint64
	// mediaURL 按目标节点改写媒体源地址；nil 表示沿用请求里的原地址。
	mediaURL   func(targetBase, original string) string
	httpClient *http.Client
}

// SetMediaURLResolver 注入媒体源地址解析：远端节点要自己回源拉流，
// 地址必须从它那个方向看本机可达。nil 表示不改写。
func (c *VideoAnalysisClient) SetMediaURLResolver(fn func(targetBase, original string) string) {
	c.mediaURL = fn
}

// resolveMediaURL 让目标节点拿到对应的媒体源地址；未注入时保持原样。
func (c *VideoAnalysisClient) resolveMediaURL(targetBase, original string) string {
	if c.mediaURL == nil {
		return original
	}
	return c.mediaURL(targetBase, original)
}

// NewVideoAnalysisClient 构造客户端。数组里第一个地址是主节点，后面是附加节点。
// 空列表会在首次调用时返回明确错误，不会 panic。
func NewVideoAnalysisClient(sceneBaseURLs, structureBaseURLs []string, client *http.Client) (*VideoAnalysisClient, error) {
	sceneBases, err := normalizeAnalysisBaseURLs(sceneBaseURLs)
	if err != nil {
		return nil, fmt.Errorf("invalid scene base URL: %w", err)
	}
	structureBases, err := normalizeAnalysisBaseURLs(structureBaseURLs)
	if err != nil {
		return nil, fmt.Errorf("invalid structure base URL: %w", err)
	}
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	c := &VideoAnalysisClient{httpClient: client}
	c.sceneBases.Store(&sceneBases)
	c.structureBases.Store(&structureBases)
	return c, nil
}

// SetBaseURLs 热更新 Scene / Structure 候选地址，后续请求立即使用新地址。
// 校验失败时不改动现有列表。
func (c *VideoAnalysisClient) SetBaseURLs(sceneBaseURLs, structureBaseURLs []string) error {
	sceneBases, err := normalizeAnalysisBaseURLs(sceneBaseURLs)
	if err != nil {
		return fmt.Errorf("invalid scene base URL: %w", err)
	}
	structureBases, err := normalizeAnalysisBaseURLs(structureBaseURLs)
	if err != nil {
		return fmt.Errorf("invalid structure base URL: %w", err)
	}
	c.sceneBases.Store(&sceneBases)
	c.structureBases.Store(&structureBases)
	return nil
}

// SceneBaseURLs / StructureBaseURLs 返回当前候选地址（主节点在前），供配置展示与回写。
func (c *VideoAnalysisClient) SceneBaseURLs() []string { return baseURLStrings(c.sceneBases.Load()) }
func (c *VideoAnalysisClient) StructureBaseURLs() []string {
	return baseURLStrings(c.structureBases.Load())
}

func (c *VideoAnalysisClient) SubmitDetectJob(ctx context.Context, request DetectJobRequest) (*ExternalJobRef, error) {
	if strings.TrimSpace(request.VideoPath) == "" {
		return nil, errors.New("video_path is required")
	}
	return c.submitJob(ctx, c.sceneBases.Load(), "", "/api/v2/scenes/detect/jobs", func(target string) any {
		next := request
		next.VideoPath = c.resolveMediaURL(target, request.VideoPath)
		return next
	})
}

func (c *VideoAnalysisClient) GetDetectJob(ctx context.Context, base, jobID string) (*ExternalJob, error) {
	return c.getJob(ctx, c.sceneBases.Load(), base, "/api/v2/scenes/detect/jobs/", jobID)
}

// SubmitStructureJob 提交结构化 job。detectBase 是 detect 实际执行的节点：
// 带 detect_job_id 时该 id 只在那个节点有效，所以优先选回同一台机器。
func (c *VideoAnalysisClient) SubmitStructureJob(ctx context.Context, detectBase string, request StructureJobRequest) (*ExternalJobRef, error) {
	if strings.TrimSpace(request.VideoPath) == "" {
		return nil, errors.New("video_path is required")
	}
	if strings.TrimSpace(request.DetectJobID) == "" && len(request.Scenes) == 0 {
		return nil, errors.New("detect_job_id or scenes is required")
	}
	return c.submitJob(ctx, c.structureBases.Load(), detectBase, "/api/v2/video/structure/jobs", func(target string) any {
		next := request
		next.VideoPath = c.resolveMediaURL(target, request.VideoPath)
		return next
	})
}

func (c *VideoAnalysisClient) GetStructureJob(ctx context.Context, base, jobID string) (*ExternalJob, error) {
	return c.getJob(ctx, c.structureBases.Load(), base, "/api/v2/video/structure/jobs/", jobID)
}

// DownloadStructureArtifact 下载 structure job 的 tar 产物（v2 Pull 交付）到 dstDir。
// 下载后按 artifact.Files 校验每个文件存在且 size 一致（服务端未提供 sha256）。
func (c *VideoAnalysisClient) DownloadStructureArtifact(ctx context.Context, base, jobID, dstDir string, artifact *VideoAnalysisArtifact) error {
	if strings.TrimSpace(jobID) == "" {
		return errors.New("job ID is required")
	}
	if artifact == nil || len(artifact.Files) == 0 {
		return errors.New("artifact file list is empty")
	}
	resolved, err := c.baseFor(c.structureBases.Load(), base)
	if err != nil {
		return err
	}
	requestURL := analysisRequestURL(resolved, "/api/v2/video/structure/jobs/"+url.PathEscape(jobID)+"/artifact")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, requestURL.String(), nil)
	if err != nil {
		return fmt.Errorf("create artifact download request: %w", err)
	}
	req.Header.Set("Accept", "application/x-tar")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("download structure artifact: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return decodeAnalysisErrorResponse(resp)
	}
	if err := extractArtifactTar(resp.Body, dstDir, artifact); err != nil {
		return err
	}
	return nil
}

// ReleaseStructureJob 释放 structure job 的 staging 产物所有权（v2 Pull 交付）。
// 幂等：job/产物已不存在（404）视为已释放。
func (c *VideoAnalysisClient) ReleaseStructureJob(ctx context.Context, base, jobID string) error {
	if strings.TrimSpace(jobID) == "" {
		return errors.New("job ID is required")
	}
	resolved, err := c.baseFor(c.structureBases.Load(), base)
	if err != nil {
		return err
	}
	// 响应结构同时作为接口契约说明；当前只关心请求成功，不读取字段。
	var result struct {
		JobID    string `json:"job_id"`
		Released bool   `json:"released"`
	}
	if err := c.doJSON(ctx, http.MethodDelete, resolved, "/api/v2/video/structure/jobs/"+url.PathEscape(jobID), nil, &result); err != nil {
		var apiErr *VideoAnalysisAPIError
		if errors.As(err, &apiErr) && apiErr.HTTPStatus == http.StatusNotFound {
			return nil
		}
		return err
	}
	return nil
}

// SubmitDescribeJob 提交场景描述 job。描述依赖 structure job 的服务端状态，
// 所以必须发往与 structure job 相同的节点（base 传 task.StructureJobBase）。
func (c *VideoAnalysisClient) SubmitDescribeJob(ctx context.Context, base string, request DescribeJobRequest) (*ExternalJobRef, error) {
	if strings.TrimSpace(request.StructureJobID) == "" {
		return nil, errors.New("structure_job_id is required")
	}
	resolved, err := c.baseFor(c.structureBases.Load(), base)
	if err != nil {
		return nil, err
	}
	var result ExternalJobRef
	if err := c.doJSON(ctx, http.MethodPost, resolved, "/api/v2/video/describe/jobs", request, &result); err != nil {
		return nil, err
	}
	if err := c.validateJobRef(resolved, &result); err != nil {
		return nil, err
	}
	result.BaseURL = resolved.String()
	return &result, nil
}

func (c *VideoAnalysisClient) GetDescribeJob(ctx context.Context, base, jobID string) (*ExternalJob, error) {
	return c.getJob(ctx, c.structureBases.Load(), base, "/api/v2/video/describe/jobs/", jobID)
}

// CheckSceneHealth / CheckStructureHealth 任一候选节点应答即视为可用；全失败时返回第一个错误。
func (c *VideoAnalysisClient) CheckSceneHealth(ctx context.Context) (*VideoAnalysisHealth, error) {
	return c.checkHealth(ctx, c.sceneBases.Load())
}

func (c *VideoAnalysisClient) CheckStructureHealth(ctx context.Context) (*VideoAnalysisHealth, error) {
	return c.checkHealth(ctx, c.structureBases.Load())
}

func (c *VideoAnalysisClient) checkHealth(ctx context.Context, bases *[]*url.URL) (*VideoAnalysisHealth, error) {
	var firstErr error
	for _, base := range stringsOrEmpty(bases) {
		var result VideoAnalysisHealth
		if err := c.doJSON(ctx, http.MethodGet, base, "/api/health", nil, &result); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if result.Status == "" || result.Service == "" {
			if firstErr == nil {
				firstErr = errors.New("health response is missing required fields")
			}
			continue
		}
		return &result, nil
	}
	if firstErr == nil {
		firstErr = errors.New("no base URL configured")
	}
	return nil, firstErr
}

// submitJob 按候选地址顺序依次尝试，第一个接受请求的节点生效。
// preferredBase 非空时优先选同一主机的节点（见 tryOrder）。
// shortcut: 请求已执行但响应丢失时会多创建一个外部 job；服务端 TTL 会清理，故不补偿。
func (c *VideoAnalysisClient) submitJob(ctx context.Context, bases *[]*url.URL, preferredBase, endpoint string, build func(targetBase string) any) (*ExternalJobRef, error) {
	var lastErr error
	for _, base := range tryOrder(c.next.Add(1)-1, bases, preferredBase) {
		var result ExternalJobRef
		if err := c.doJSON(ctx, http.MethodPost, base, endpoint, build(base.String()), &result); err != nil {
			lastErr = err
			continue
		}
		if err := c.validateJobRef(base, &result); err != nil {
			lastErr = err
			continue
		}
		result.BaseURL = base.String()
		return &result, nil
	}
	if lastErr == nil {
		lastErr = errors.New("no base URL configured")
	}
	return nil, lastErr
}

func (c *VideoAnalysisClient) getJob(ctx context.Context, bases *[]*url.URL, base, endpointPrefix, jobID string) (*ExternalJob, error) {
	if strings.TrimSpace(jobID) == "" {
		return nil, errors.New("job ID is required")
	}
	resolved, err := c.baseFor(bases, base)
	if err != nil {
		return nil, err
	}
	var result ExternalJob
	if err := c.doJSON(ctx, http.MethodGet, resolved, endpointPrefix+url.PathEscape(jobID), nil, &result); err != nil {
		return nil, err
	}
	if result.JobID == "" || !isExternalJobStatus(result.Status) {
		return nil, errors.New("video analysis API returned an invalid job")
	}
	return &result, nil
}

// baseFor 解析任务记录的节点地址；为空（历史任务或单节点配置）时回退到第一个候选。
func (c *VideoAnalysisClient) baseFor(bases *[]*url.URL, raw string) (*url.URL, error) {
	if trimmed := strings.TrimSpace(raw); trimmed != "" {
		return normalizeAnalysisBaseURL(trimmed)
	}
	list := stringsOrEmpty(bases)
	if len(list) == 0 {
		return nil, errors.New("no base URL configured")
	}
	return list[0], nil
}

// tryOrder 返回候选地址的尝试顺序。
// preferredBase 非空时，同主机的候选排在最前，因为 structure 要靠 detect 所在节点
// 复用 detect_job_id；没有同主机候选时退回轮转顺序。
func tryOrder(n uint64, bases *[]*url.URL, preferredBase string) []*url.URL {
	list := stringsOrEmpty(bases)
	if len(list) == 0 {
		return nil
	}
	if host := preferredHost(preferredBase); host != "" {
		ordered := make([]*url.URL, 0, len(list))
		for _, base := range list {
			if strings.EqualFold(base.Hostname(), host) {
				ordered = append(ordered, base)
			}
		}
		if len(ordered) > 0 {
			for _, base := range list {
				if !strings.EqualFold(base.Hostname(), host) {
					ordered = append(ordered, base)
				}
			}
			return ordered
		}
	}
	start := int(n % uint64(len(list)))
	ordered := make([]*url.URL, 0, len(list))
	ordered = append(ordered, list[start:]...)
	return append(ordered, list[:start]...)
}

// preferredHost 取地址里的主机名；空值或无法解析时返回空字符串（不限制）。
func preferredHost(raw string) string {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	return parsed.Hostname()
}

func stringsOrEmpty(bases *[]*url.URL) []*url.URL {
	if bases == nil {
		return nil
	}
	return *bases
}

// normalizeAnalysisBaseURLs 标准化候选地址列表，丢弃空项并去重。
func normalizeAnalysisBaseURLs(raw []string) ([]*url.URL, error) {
	out := make([]*url.URL, 0, len(raw))
	seen := make(map[string]bool, len(raw))
	for _, item := range raw {
		if strings.TrimSpace(item) == "" {
			continue
		}
		base, err := normalizeAnalysisBaseURL(item)
		if err != nil {
			return nil, err
		}
		if seen[base.String()] {
			continue
		}
		seen[base.String()] = true
		out = append(out, base)
	}
	return out, nil
}

func baseURLStrings(bases *[]*url.URL) []string {
	list := stringsOrEmpty(bases)
	out := make([]string, 0, len(list))
	for _, base := range list {
		out = append(out, base.String())
	}
	return out
}

// primaryBaseURL 返回候选中的第一个地址（无候选时为空字符串），用于展示。
func primaryBaseURL(bases []*url.URL) string {
	if len(bases) == 0 {
		return ""
	}
	return bases[0].String()
}

type analysisEnvelope struct {
	Code int             `json:"code"`
	Msg  string          `json:"msg"`
	Data json.RawMessage `json:"data"`
}

func decodeAnalysisEnvelope(payload []byte) (analysisEnvelope, error) {
	var envelope analysisEnvelope
	if err := json.Unmarshal(payload, &envelope); err != nil {
		return envelope, err
	}
	return envelope, nil
}

func (c *VideoAnalysisClient) doJSON(ctx context.Context, method string, base *url.URL, endpoint string, requestBody, result any) error {
	var body io.Reader
	if requestBody != nil {
		encoded, err := json.Marshal(requestBody)
		if err != nil {
			return fmt.Errorf("encode video analysis request: %w", err)
		}
		body = bytes.NewReader(encoded)
	}

	requestURL := analysisRequestURL(base, endpoint)
	req, err := http.NewRequestWithContext(ctx, method, requestURL.String(), body)
	if err != nil {
		return fmt.Errorf("create video analysis request: %w", err)
	}
	if requestBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("call video analysis API: %w", err)
	}
	defer resp.Body.Close()

	limited := io.LimitReader(resp.Body, maxVideoAnalysisResponseBytes+1)
	payload, err := io.ReadAll(limited)
	if err != nil {
		return fmt.Errorf("read video analysis response: %w", err)
	}
	if len(payload) > maxVideoAnalysisResponseBytes {
		return errors.New("video analysis response exceeds size limit")
	}

	envelope, err := decodeAnalysisEnvelope(payload)
	if err != nil {
		return fmt.Errorf("decode video analysis response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || envelope.Code != 0 {
		return &VideoAnalysisAPIError{HTTPStatus: resp.StatusCode, Code: envelope.Code, Message: envelope.Msg}
	}
	if len(envelope.Data) == 0 || string(envelope.Data) == "null" {
		return errors.New("video analysis API returned empty data")
	}
	if err := json.Unmarshal(envelope.Data, result); err != nil {
		return fmt.Errorf("decode video analysis data: %w", err)
	}
	return nil
}

func decodeAnalysisErrorResponse(resp *http.Response) error {
	payload, _ := io.ReadAll(io.LimitReader(resp.Body, maxVideoAnalysisResponseBytes+1))
	envelope, _ := decodeAnalysisEnvelope(payload)
	return &VideoAnalysisAPIError{HTTPStatus: resp.StatusCode, Code: envelope.Code, Message: envelope.Msg}
}

// extractArtifactTar 解包 tar 流到 dstDir，并校验 artifact.Files 全部存在且大小一致。
// 路径穿越防护：拒绝绝对路径、.. 以及逃出 dstDir 的条目；跳过符号链接/设备等非普通文件。
func extractArtifactTar(r io.Reader, dstDir string, artifact *VideoAnalysisArtifact) error {
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		return fmt.Errorf("create artifact dst dir: %w", err)
	}
	cleanDst := filepath.Clean(dstDir)
	expected := make(map[string]int64, len(artifact.Files))
	for _, f := range artifact.Files {
		expected[filepath.Clean(f.Path)] = f.Size
	}
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read artifact tar: %w", err)
		}
		name := filepath.Clean(hdr.Name)
		if name == "." || name == ".." || filepath.IsAbs(name) || strings.HasPrefix(name, ".."+string(filepath.Separator)) {
			return fmt.Errorf("artifact tar contains unsafe path: %s", hdr.Name)
		}
		target := filepath.Join(cleanDst, name)
		if target != cleanDst && !strings.HasPrefix(target, cleanDst+string(filepath.Separator)) {
			return fmt.Errorf("artifact tar path escapes dst dir: %s", hdr.Name)
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return fmt.Errorf("create artifact dir %s: %w", hdr.Name, err)
			}
		case tar.TypeReg:
			// 清单外的文件（如 descriptions.json）也要正常落盘；
			// 仅对清单内文件做大小预校验，防止异常声明写满磁盘。
			if want, ok := expected[name]; ok && hdr.Size != want {
				return fmt.Errorf("artifact file size mismatch: %s got %d want %d", hdr.Name, hdr.Size, want)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return fmt.Errorf("create artifact parent %s: %w", hdr.Name, err)
			}
			if err := writeArtifactFile(target, tr); err != nil {
				return err
			}
		default:
			// 跳过符号链接/设备等，与服务端“只下发普通文件”的语义一致。
		}
	}
	for _, f := range artifact.Files {
		path := filepath.Join(cleanDst, filepath.Clean(f.Path))
		if _, err := os.Stat(path); err != nil {
			return fmt.Errorf("artifact file missing after download: %s", f.Path)
		}
	}
	return nil
}

func writeArtifactFile(target string, r io.Reader) error {
	out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("create artifact file %s: %w", target, err)
	}
	if _, err := io.Copy(out, r); err != nil {
		out.Close()
		return fmt.Errorf("write artifact file %s: %w", target, err)
	}
	if err := out.Close(); err != nil {
		return fmt.Errorf("close artifact file %s: %w", target, err)
	}
	return nil
}

func (c *VideoAnalysisClient) validateJobRef(base *url.URL, job *ExternalJobRef) error {
	if job.JobID == "" || (job.Status != "queued" && job.Status != "running") {
		return errors.New("video analysis API returned an invalid job reference")
	}
	if job.PollURL == "" {
		return errors.New("video analysis API returned an empty poll_url")
	}
	pollURL, err := url.Parse(job.PollURL)
	if err != nil {
		return errors.New("video analysis API returned an invalid poll_url")
	}
	if pollURL.Host != "" && !sameOrigin(base, pollURL) {
		return errors.New("video analysis API returned a cross-origin poll_url")
	}
	return nil
}

func analysisRequestURL(base *url.URL, endpoint string) url.URL {
	u := *base
	u.Path = path.Join(strings.TrimSuffix(base.Path, "/"), endpoint)
	return u
}

func normalizeAnalysisBaseURL(raw string) (*url.URL, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return nil, errors.New("absolute URL is required")
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return nil, errors.New("only http and https URLs are supported")
	}
	if parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, errors.New("credentials, query, and fragment are not allowed")
	}
	parsed.Path = strings.TrimSuffix(parsed.Path, "/")
	return parsed, nil
}

func sameOrigin(left, right *url.URL) bool {
	return strings.EqualFold(left.Scheme, right.Scheme) && strings.EqualFold(left.Host, right.Host)
}

func isExternalJobStatus(status string) bool {
	switch status {
	case "queued", "running", "succeeded", "failed":
		return true
	default:
		return false
	}
}
