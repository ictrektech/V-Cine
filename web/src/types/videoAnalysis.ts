export type VideoAnalysisStatus = 'queued' | 'running' | 'succeeded' | 'partial' | 'failed' | 'skipped'
export type VideoAnalysisStage = 'detect' | 'structure' | 'describe' | 'done'
export type VideoAnalysisStageStatus = '' | 'running' | 'succeeded' | 'failed' | 'skipped'

export interface VideoAnalysisTask {
  id: string
  media_id: string
  library_id: string
  media_title: string
  file_size: number
  file_mtime: number
  trigger: 'manual' | 'auto'
  status: VideoAnalysisStatus
  stage: VideoAnalysisStage
  progress: number
  detect_job_id: string
  structure_job_id: string
  /** 提交 detect / structure job 的节点地址；空表示历史任务 */
  detect_job_base?: string
  structure_job_base?: string
  describe_job_id: string
  video_hash: string
  error_code: string
  error_message: string
  /** 场景描述阶段缺少的模型名（上游 error.detail.model，旧版为 model-hub/xxx），供“一键下载”入口使用 */
  missing_model?: string
  attempt: number
  /** 媒体级执行序号（按创建时间升序，最新一次最大），由后端查询侧计算 */
  seq?: number
  include_descriptions: boolean
  force: boolean
  fallback_used: boolean
  detect_status: VideoAnalysisStageStatus
  structure_status: VideoAnalysisStageStatus
  describe_status: VideoAnalysisStageStatus
  started_at: string | null
  finished_at: string | null
  created_at: string
  updated_at: string
}

export interface VideoAnalysisWorkflow {
  task_id: string
  media_id: string
  media_title: string
  status: VideoAnalysisStatus
  stage: VideoAnalysisStage
  progress: number
  detect_status: VideoAnalysisStageStatus
  structure_status: VideoAnalysisStageStatus
  describe_status: VideoAnalysisStageStatus
  /** 各阶段实际耗时（秒） */
  stage_timings?: Record<string, number>
  error_code?: string
  error_message?: string
  /** 场景描述阶段缺少的模型名（上游 error.detail.model，旧版为 model-hub/xxx） */
  missing_model?: string
  /** 该阶段实际执行的节点地址（多节点时用于展示） */
  detect_job_base?: string
  structure_job_base?: string
  started_at?: string | null
  finished_at?: string | null
  created_at: string
}

export interface VideoAnalysisTaskPage {
  tasks: VideoAnalysisTask[]
  total: number
  page: number
  page_size: number
}

export interface VideoAnalysisBatchIssue {
  media_id: string
  kind?: string
  message: string
}

export interface VideoAnalysisBatchResult {
  created: number
  reused: number
  skipped: number
  skipped_errors?: VideoAnalysisBatchIssue[]
  errors: VideoAnalysisBatchIssue[]
  task_ids: string[]
  tasks: VideoAnalysisTask[]
}

export type VideoAnalysisStatistics = Partial<Record<VideoAnalysisStatus, number>>

export interface VideoAnalysisDetailedStats {
  status_counts: Record<string, number>
  total_tasks: number
  queued_count: number
  running_count: number
  success_rate: number
  error_rate: number
  partial_rate: number
  avg_elapsed_seconds: number
}

export interface VideoAnalysisHealth {
  status: string
  service: string
}

export interface VideoAnalysisSettings {
  enabled: boolean
  scene_base_url: string
  structure_base_url: string
  /** 本地节点地址：选远端节点后主地址会被覆盖，靠它保留本地选项。 */
  scene_local_url?: string
  structure_local_url?: string
  /** 额外节点（不含主节点）。顺序轮转时按此顺序分摊。 */
  scene_base_urls?: string[]
  structure_base_urls?: string[]
  remote_video_enabled: boolean
  asset_dir: string
  describe_enabled: boolean
}

/** /available-nodes 的返回：节点探测结果 + 媒体源可达性提示。 */
export interface VideoAnalysisAvailableNodes {
  items: VideoAnalysisCandidateNode[]
  /** 远端节点访问不到媒体源时的人类可读说明，空表示没问题 */
  media_problem?: string
}

/** V-Scheduler 节点上的视频分析服务探测结果。 */
export interface VideoAnalysisCandidateNode {
  node_id: string
  name: string
  address: string
  status: string
  profile: string
  scene_url: string
  scene_ok: boolean
  scene_error?: string
  scene_selected: boolean
  scene_primary: boolean
  structure_url: string
  structure_ok: boolean
  structure_error?: string
  structure_selected: boolean
  structure_primary: boolean
}

export interface VideoAnalysisWorker {
  id: string
  target_kind: string
  target_id: string
  host: string
  profile: string
  image: string
  state: string
  endpoint: string
  last_error: string
}

export interface VideoAnalysisComputeNode {
  id: string
  name: string
  hostname: string
  address: string
  status: string
  connection_error: string
  profile: string
  detected_profile: string
  compatible_profiles: string[]
  gpu_model: string
  arch: string
}

export interface VideoAnalysisWorkerExecutor {
  model_id: string
  executor_id: string
  node_id: string
  profile: string
  task_type: string
}

export interface VideoAnalysisWorkerRow {
  id: string
  target_id: string
  target_kind: string
  host: string
  profile: string
  image: string
  state: string
  endpoint: string
  last_error: string
  /** worker / scene-detect / structure，来自部署配置的 role */
  role?: string
  executors: VideoAnalysisWorkerExecutor[]
}

export interface VideoAnalysisWorkerCheck {
  ok: boolean
  /** ok / not_running / no_endpoint / unreachable */
  reason: string
  state: string
  endpoint: string
  mode?: string
  http_status?: number
  detail?: string
}

export interface VideoAnalysisComputeNodesPayload {
  app_id: string
  images: Record<string, string>
  /** role -> profile -> 默认镜像，供部署表单按角色预填 */
  role_images?: Record<string, Record<string, string>>
  /** 节点架构 -> 出厂默认镜像（场景检测与结构化预填用） */
  role_image_defaults?: Record<string, string>
  nodes: VideoAnalysisComputeNode[]
  nodes_error?: string
  workers: VideoAnalysisWorkerRow[]
  workers_error?: string
  access?: {
    automatic: boolean
    images: Record<string, string>
    repositories?: string[]
    targets?: unknown[]
  } | null
  access_error?: string
}

export interface VideoAnalysisComputeSchedulerSettings {
  enabled: boolean
  base_url: string
  /** token 只回报是否已设置，永不回传明文 */
  token_set: boolean
  timeout_seconds: number
  /** 按 Profile 的默认 Worker 镜像（旧字段） */
  worker_images: Record<string, string>
  /** role -> profile -> 默认镜像 */
  role_images: Record<string, Record<string, string>>
  /** 进程内是否已有可用客户端 */
  available: boolean
}

export interface VideoAnalysisHealthInfo {
  enabled: boolean
  available: boolean
  describe_enabled: boolean
  scene_base_url: string
  structure_base_url: string
  asset_dir: string
  scene?: VideoAnalysisHealth | null
  structure?: VideoAnalysisHealth | null
  scene_error?: string
  structure_error?: string
  /** 只探测主节点地址的结果；多节点时 scene/structure 是「任意节点可用」。 */
  scene_primary?: VideoAnalysisHealth | null
  structure_primary?: VideoAnalysisHealth | null
  scene_primary_error?: string
  structure_primary_error?: string
  embedding_mode?: string
  embedding_model?: string
  embedding_available?: boolean
  embedding_error?: string
}

export interface VideoAnalysisWarning {
  code?: string
  message: string
  /** 上游原始诊断（finish_reason/usage/响应体），面向排查；message 保持简短给用户看 */
  detail?: string
  scope?: string
  target_id?: string
}

export interface VideoAnalysisSceneResult {
  scene_id?: string
  scene_index: number
  start_time: number
  end_time: number
  start_frame: number
  end_frame: number
  grid_available: boolean
  grid_url?: string
  description?: string
  status?: string
  error?: string
}

export interface VideoAnalysisResult {
  task_id: string
  media_id: string
  library_id: string
  media_title: string
  status: VideoAnalysisStatus
  stage: VideoAnalysisStage
  trigger: 'manual' | 'auto'
  progress: number
  video_hash: string
  video_path: string
  mapped_video_path: string
  duration?: number
  fps?: number
  width?: number
  height?: number
  codec?: string
  bitrate?: number
  has_audio: boolean
  total_frames?: number
  scene_count: number
  warnings?: VideoAnalysisWarning[]
  stage_timings?: Record<string, number>
  elapsed_sec?: number
  fallback_used: boolean
  include_descriptions: boolean
  force: boolean
  attempt: number
  error_code?: string
  error_message?: string
  created_at: string
  started_at: string | null
  finished_at: string | null
  scenes: VideoAnalysisSceneResult[]
}
// SceneSearchResult 场景向量检索结果（文搜图，mode=image）
export interface SceneSearchResult {
  id: string
  video_analysis_task_id: string
  scene_index: number
  start_time: number
  end_time: number
  image_path: string
  description: string
  /** 余弦距离（0 = 完全一致），相似度 = 1 - distance */
  distance: number
  media_id: string
  media_title: string
}
