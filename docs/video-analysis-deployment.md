# 视频分析部署指南

## 概述

视频分析功能依赖两个外部服务：
- **Scene Detection (场景检测)**：端口 8910，负责视频场景边界检测
- **Structure (结构分析)**：端口 8911，负责视频结构化分析、九宫格图片生成和场景描述

## 配置

### 1. 基础配置

在 `config.yaml` 或环境变量中添加：

```yaml
video_analysis:
  enabled: true
  scene_base_url: "http://scene-detection:8910"
  structure_base_url: "http://structure:8911"
  # asset_dir: ""   # 默认 <cache_dir>/structure，一般无需配置
  max_concurrent: 2
  poll_interval_seconds: 2
  job_timeout_minutes: 120
  describe_enabled: false  # 场景描述功能，默认关闭
```

**`asset_dir`（结构化产物数据目录）**：结构服务通过 HTTP artifact 交付产物（v2 Pull），Nowen 下载后存到 `asset_dir/<hash>/`（下载即归 Nowen 持久持有）。`asset_dir` 默认跟随 `cache_dir`，即 `<cache_dir>/structure`，一般无需显式配置。

### 2. 路径映射

如果 Nowen 和外部服务看到的视频路径**不同**，需要配置路径映射：

```yaml
video_analysis:
  path_mappings:
    - source: "/media"      # Nowen 看到的视频路径前缀
      target: "/photos"     # 外部服务看到的视频路径前缀
```

如果两者看到的路径**完全相同**（最常见），可以不配置，直接按原路径透传。

**注意：**
- `path_mappings` 可选；不配置时按原路径透传（identity）
- 支持多个映射规则，按最长前缀优先匹配
- 源路径和目标路径必须是绝对路径
- 路径映射后不允许跳出目标根目录（防止路径穿越攻击）

### 3. 结构化产物交付（v2 Pull）与 asset_dir 数据目录

结构服务采用无状态化契约，产物由 Nowen 通过 **HTTP artifact 拉取**（`GET /api/v2/video/structure/jobs/{id}/artifact`）下载到自己的 `asset_dir/<hash>/`，下载完成后调用 `DELETE /api/v2/video/structure/jobs/{id}` 释放服务端 staging。Nowen 不再需要知道服务端 staging 目录路径，也不需要共享卷。

`asset_dir` 默认跟随 `cache_dir`，即 `<cache_dir>/structure`，一般无需单独配置；Nowen 容器无需挂载宿主 staging 目录。

VOS 构建时通过 `VITE_BASE` 注入前端子路径前缀（如 `/app/com.ictrek.v-cine/`），与 VAI 其他 app 一致；后端只负责静态文件与反向代理层剥离前缀，不再向 `index.html` 注入 `<base href>`。

```yaml
# docker-compose.yml 示例（v2 Pull，Nowen 无需 staging 卷）
services:
  nowen:
    volumes:
      # 原生视频只读（Nowen 读取并传给结构化）
      - /media:/media:ro
      # cache 目录（asset_dir 默认落在 <cache_dir>/structure）
      - cache:/cache

  video-structure:
    volumes:
      # 结构服务本地 staging 缓存（仅结构服务使用，Nowen 不挂载）
      - video-structure-cache:/data/video-structure-cache

volumes:
  video-structure-cache:
```

**重要：**
- Nowen 通过 HTTP 下载产物后即归 Nowen 所有；服务端 staging 由 `DELETE` 显式释放，未释放的由 TTL（默认 6h）兜底清理
- `asset_dir` 默认 `<cache_dir>/structure`，已在 cache 卷内，无需单独挂载
- 路径映射中的 `target` 必须与 Structure 服务看到的视频路径一致

### 4. 配置验证

启动后，可以通过以下 API 验证配置：

```bash
# 检查视频分析服务状态
curl http://localhost:38080/api/admin/video-analysis/statistics

# 详细统计（包含成功率、平均耗时）
curl http://localhost:38080/api/admin/video-analysis/statistics/detailed
```

如果返回 503，表示服务未启用或配置无效。

## Docker Compose 完整示例

```yaml
version: '3.8'

services:
  nowen:
    image: nowen-video:latest
    ports:
      - "38080:38080"
    volumes:
      - ./config:/app/config
      - /media:/media:ro
      - cache:/cache                                            # asset_dir 默认落在 /cache/structure
    environment:
      - VIDEO_ANALYSIS_ENABLED=true
      - VIDEO_ANALYSIS_SCENE_BASE_URL=http://scene-detection:8910
      - VIDEO_ANALYSIS_STRUCTURE_BASE_URL=http://structure:8911

  scene-detection:
    image: scene-detection:latest
    ports:
      - "8910:8910"
    volumes:
      - /media:/media:ro

  video-structure:
    image: video-structure:latest
    ports:
      - "8911:8911"
    volumes:
      - /media:/photos  # 注意：这里映射为 /photos
      - video-structure-cache:/data/video-structure-cache  # 结构服务本地 staging 缓存

volumes:
  video-structure-cache:
  cache:
```

对应的 Nowen 配置：

```yaml
video_analysis:
  enabled: true
  scene_base_url: "http://scene-detection:8910"
  structure_base_url: "http://structure:8911"
  path_mappings:
    - source: "/media"
      target: "/photos"
  max_concurrent: 2
```

## 排障指南

### 1. 任务一直处于 "排队中"

**原因：** Worker 未启动或 max_concurrent 太小

**解决：**
- 检查日志中是否有 `VideoAnalysisWorker started` 消息
- 增大 `max_concurrent` 配置
- 检查是否有任务卡在 running 状态（可能服务重启导致）

### 2. 任务失败，错误信息包含 "submit detect job"

**原因：** Scene Detection 服务不可用

**解决：**
- 检查 `scene_base_url` 配置是否正确
- 确认 Scene Detection 服务正在运行
- 检查网络连通性

### 3. 任务失败，错误信息包含 "submit structure job"

**原因：** Structure 服务不可用或路径映射错误

**解决：**
- 检查 `structure_base_url` 配置
- 验证路径映射是否正确（Structure 看到的视频路径必须存在）
- 检查 Structure 服务日志

### 4. 任务失败，错误信息包含 "CLAIM_STAGING_FAILED"

**原因：** v2 Pull 下载 artifact 失败，结构化产物未落地。

**解决：**
- 确认结构服务已实现 `/api/v2/video/structure/jobs/{id}/artifact`，且 job 状态返回值含 `artifact` 清单
- 检查 `structure_base_url` 连通性
- 重试任务：RetryTask 会从 structure 阶段重新提交并再次下载

### 5. 任务失败，错误码为 DESCRIBE_ERROR / DESCRIBE_PARTIAL

**原因：** 场景描述阶段未全部成功。`DESCRIBE_ERROR` 表示全部场景描述失败（describe job 状态为 failed）；`DESCRIBE_PARTIAL` 表示部分场景失败，失败详情在任务 `error_message` 中（形如 `3/73 个场景描述失败（scene_index: 12,45,70）`）。

**扇出方不同，重试行为不同：**

| 配置 | 谁调视觉模型 | 重试粒度 |
|---|---|---|
| 未配置 `ai.scene_describe_ai.model` | structure 服务端（`DescribeModelCfg` 注入凭证） | 由服务端决定（按其 staging 缓存做增量） |
| 配置了 `ai.scene_describe_ai.model` | V-Cine 自己（`describe_concurrency` 并发） | **只补 DB 中 `description` 为空的场景**，已成功场景不重发 |

**解决：**
- 任务状态为 partial/failed 时可直接重试；配置了自定义描述模型时，重试只会为缺口场景调用视觉模型
- 描述服务的 staging 产物有 TTL（生产 6 小时 / dev 7 天），请在 TTL 内重试；V-Cine 已在描述失败时把九宫格 claim 到本地，不受 TTL 影响
- 检查 describe 使用的视觉模型配置（`scene_describe_ai`）与供应商连通性
- 鉴权失败（401/403）与模型缺失（网关 404 `unknown model or upstream`）属于不可重试错误：系统会立即中止本轮扇出，修好配置后重试即可，不会逐个场景白跑
- 模型缺失时，上游（structure/describe 服务）通过 `error.detail.model` 回传本次请求的模型名（形如 `v-scheduler/ollama-qa/minicpm-v4.6:latest`），任务据此给出 V-Scheduler 模型仓库的下载入口；旧版上游没有该字段时退回 `unknown model: model-hub/...` 文本解析
- 模型仓库里存的是 `ollama://minicpm-v4.6:latest` 这类 id，V-Cine 用"最后一段原生模型名"对齐网关命名；同名模型在多个来源下存在时不做猜测，直接提示"不在模型仓库中"，需人工确认

### 6. 九宫格图片无法显示

**原因：** asset_dir 挂载配置错误或产物未下载

**解决：**
- 确认 `asset_dir` 与容器挂载点一致
- 检查 `asset_dir/<hash>/grids/` 下图片文件是否存在，确认 artifact 下载成功

### 7. STRM 文件无法分析

**原因：** 远程流媒体文件不支持视频分析

**说明：** 视频分析需要直接读取视频文件进行帧采样，STRM 等远程流媒体格式暂不支持。

### 8. 任务一直卡在 "running" 状态

**原因：** 服务重启导致任务状态丢失

**解决：**
- 系统会在启动时自动恢复 running 状态的任务
- 如果仍未恢复，可以手动重试任务

## 回滚方案

如果视频分析功能出现问题，可以快速禁用：

```yaml
video_analysis:
  enabled: false
```

禁用后：
- 已排队的任务不会被处理
- 已完成的任务结果保留
- 前端显示 "视频分析服务未启用" 提示
- 不影响其他功能

## 监控指标

通过 `/api/admin/video-analysis/statistics/detailed` 获取：

- `total_tasks`：总任务数
- `queued_count`：排队中任务数
- `running_count`：正在执行任务数
- `success_rate`：成功率 (%)
- `error_rate`：失败率 (%)
- `partial_rate`：部分完成率 (%)
- `avg_elapsed_seconds`：平均耗时 (秒)

## 日志查看

视频分析相关日志关键词：

- `Video analysis task created`：任务创建
- `Video analysis task started`：任务开始执行
- `Video analysis detect stage completed`：场景检测完成
- `Video analysis structure stage completed`：结构分析完成
- `Video analysis describe stage completed`：场景描述完成
- `Video analysis task completed successfully`：任务成功完成
- `Video analysis task failed`：任务失败

## 多节点（可选）

把场景检测和结构化分摊到多台机器：在 `scene_base_urls` / `structure_base_urls` 里列出额外节点。

```yaml
video_analysis:
  enabled: true
  scene_base_url: "http://192.168.1.20:8910"     # 第一个节点
  scene_base_urls:
    - "http://192.168.1.21:8910"                 # 额外节点
  structure_base_url: "http://192.168.1.20:8911"
  structure_base_urls:
    - "http://192.168.1.22:8911"
  max_concurrent: 6                              # 多节点时调大，否则只有 2 个任务在跑
```

规则：
- 单值地址始终是第一个节点。只配单值即为原来的单节点行为。
- 提交按轮转分摊到各候选地址；某个地址提交失败时自动换下一个。
- 实际接受 job 的节点地址记录在任务行（`detect_job_base` / `structure_job_base`），后续轮询、产物下载、释放都回到该节点。
- 场景描述（describe）跟随 structure job 所在节点，不会另选节点。
- `max_concurrent` 是 V-Cine 侧同时在跑的整个任务数，与节点数量无关。多节点不调大它不会提速。

**跨机前提**：每个节点都必须能访问媒体源地址。默认零配置，地址自动判定。

媒体源主机按下面的顺序取，端口统一沿用 `media_base_url` 里的端口（或 `media_base_port`）：

1. `media_base_url` 本身已是远端可达的地址时原样使用，不替换。
2. 取最近一次请求的 `X-Forwarded-Host`，没有就取 `Host`，也就是浏览器访问 V-Cine
   用的那个地址。多级代理时取最左边一个。回环、`localhost`、`172.17.0.1` 不采纳，
   它们是容器自己的视角，远端到不了。
3. 都拿不到时退回「向目标节点做一次 UDP 选路得到的本机出口 IP」。容器里这个值是
   容器自己的网桥地址，远端通常到不了。
4. 只有本机分析服务时不替换，仍用 compose 服务名互访。

第 3 步的结果远端拉不到时会报 `ffprobe 失败 … Connection timed out`。这时才需要手动
指定 `media_base_url`：写成节点能访问到的宿主地址，例如 `http://<宿主地址>:38086`。

需要换端口时才填：

```yaml
video_analysis:
  media_base_port: 38086   # 留 0 表示沿用 media_base_url 里的端口
```

只有既没有可用端口、地址又只在容器网络内可达时才会拦截提交，并提示设置 `media_base_port`。

原先的说明保留如下：

```bash
VCINE_VIDEO_ANALYSIS_MEDIA_BASE_URL=http://192.168.1.10:8080
```

媒体源地址必须是远端节点能访问的地址。以下情况提交时会被直接拒绝，不会等到对端 ffprobe 才报错：

- `127.0.0.1` 等回环地址
- `172.17.0.1`（Docker 默认网桥网关，容器映射到宿主的端口）
- `nowen-video:8080` 这类 compose 服务名（只在容器网络内可解析）
- 留空（回落到 compose 服务名）

设置抽屉的「节点」卡片也会显示这条提示。

每个地址都要能跑对应角色的服务。场景检测服务监听 8910、结构化服务监听 8911（宿主端口默认 48910 / 48911，可在安装时修改）。节点是否存活按提交时是否成功判断，V-Cine 不额外做周期性健康探测。

### 界面里选节点

「视频分析」设置抽屉的「节点」卡片有两个下拉框，各自指定场景检测与视频结构化的执行位置：

- **场景检测节点** → `scene_base_url`（+ 轮转时的 `scene_base_urls`）
- **视频结构化节点** → `structure_base_url`（+ 轮转时的 `structure_base_urls`）

每个下拉框的第一项是 **顺序轮转**，其余是具体节点：

| 选项 | 写入的配置 | 效果 |
|---|---|---|
| 顺序轮转 | 主地址=本地节点，附加节点=全部可用节点 | 按「本地 → 节点 A → 节点 B」依次分摊，某个节点提交失败自动换下一个 |
| 本地节点 | 主地址=本地节点，附加节点清空 | 只用本机容器 |
| 某节点 | 主地址=该节点，附加节点清空 | 只用该节点 |

规则：

- 选项来自两处：V-Scheduler 节点清单（按安装默认端口探测）与本应用自管的部署（直接用部署端点）。
- 点「发现节点」逐项探测 `/api/health`。**只列可用的**：该角色地址存在且探测通过。
  当前已保存的地址即使不可用也保留一项，否则下拉框会为空。
- 本地节点地址存在 `scene_local_url` / `structure_local_url`。旧配置没有这两个键时默认取主地址，所以选远端节点后本地选项不会消失。
- 已保存但不在清单里的地址（节点已下线）也会作为一项列出，避免被静默替换。
- 地址改过还没保存时徽标显示「待保存」，不沿用它之前的探测结果。
- `scene_base_urls` / `structure_base_urls` 里手写的附加节点不会被清掉：选「顺序轮转」时与探测到的节点合并。

### 在节点管理里部署场景检测与结构化

节点已在 V-Scheduler 里时用这条路线，不用登录节点。V-Cine 会调
`POST /backend-deployments` 起容器，端口由 Scheduler 分配。

节点管理（`/admin?drawer=compute-nodes`）→ 部署节点 → 角色。角色决定容器端口与
`config.role`。

| 角色 | 容器端口 |
|---|---|
| `v-cine Worker` | `worker_container_port`（默认 8911） |
| `场景检测` | 8910 |
| `视频结构化` | 8911 |

镜像按下面的顺序取，选中角色后表单会预填，一般可以直接部署：

1. 表单手填值。
2. `compute_scheduler.role_images[角色][Profile]`。在表单勾选「记为默认值」就写到这里。
3. `worker_images[Profile]`（只对 Worker 角色）。
4. V-Scheduler 授权清单里的该 Profile 镜像。
5. 架构默认镜像 `compute_scheduler.role_image_defaults[架构]`（只对视频分析角色）。
   出厂值指向 video-structure 的发布镜像。

video-structure 镜像的默认 `CMD` 读 `V_SCHEDULER_BACKEND_CONFIG_B64` 的 `role` 字段，
据此启动 `scene-detect` 或 `structure`。镜像没有该变量时以退出码 1 结束并打印原因。

**地址不用手抄**：「视频分析」的「发现节点」会把本应用自管的部署列成候选，
地址就是部署端点。端口由 V-Scheduler 从 42000–42999 分配，不是 48910 / 48911。
不可用的候选不显示；当前已保存的地址即使不可用也留着，便于看出来在用什么。

**detect 与 structure 不共享数据库**

两个部署各自一个容器、各自一个卷，所以 structure 查不到 detect 的 `detect_job_id`。
它返回 `70201 JOB_NOT_FOUND`，V-Cine 随即改成「带 scenes 提交」并重试一次。
功能正常，代价是每个任务多一次失败提交。

**已知限制**

- 手工授权模式下 Scheduler 不挂 `/data` 卷：容器重建后 jobs 表丢失，正在轮询的任务会 404。
- 「检查」按角色选健康接口：视频分析角色探 `/api/health`，Worker 探 `/healthz`。
  video-structure 把 status 放在统一响应信封的 `data` 里，探测同时认两种形状。

### 在无 VOS 的机器上部署（手工 compose）

节点不在 V-Scheduler 里、或不想给它装 Scheduler 时，用这条路线。仓库里有现成的
[`docker/compute-node.yml`](../docker/compute-node.yml)，两个服务跑在同一个 `data` 卷上
（jobs 表与 Huey 队列是同一个 SQLite，structure 靠 `detect_job_id` 读 detect 写的行）。
有 VOS 的机器也可以装 `com.ictrek.video-structure` 应用包。

**1. 取镜像引用**

用该架构安装包 `.env` 里的 `VIDEO_STRUCTURE_ARM_IMAGE` / `VIDEO_STRUCTURE_AMD_IMAGE`。
打包脚本从飞书表按架构解析（`ARM_without_cuda` / `AMD_with_mxn100`，组件列
`video-structure`），tag 形如 `arm_20260908_1a2b3c4`，不要自己拼。

**2. 在远端节点起容器**

```bash
mkdir -p logs/detect logs/structure
VIDEO_STRUCTURE_IMAGE=<上一步的镜像> docker compose -f compute-node.yml up -d
curl -s http://127.0.0.1:48910/api/health
curl -s http://127.0.0.1:48911/api/health
```

**3. 在 V-Cine 配地址**

```yaml
video_analysis:
  enabled: true
  scene_base_url: "http://192.168.1.21:48910"
  scene_base_urls: ["http://192.168.1.22:48910"]     # 可选，轮转
  structure_base_url: "http://192.168.1.21:48911"
  structure_base_urls: ["http://192.168.1.22:48911"]
  source_token: "<随机串>"
  max_concurrent: 6
```

远端节点的前提与不需要项：

| 需要 | 不需要 |
|---|---|
| docker + 能拉镜像仓库 | 不需要 VOS、不需要 V-Scheduler |
| 48910/48911 对 V-Cine 可达 | 不需要挂媒体目录（视频由 V-Cine 走 http 提供） |
| 能反连 V-Cine 的媒体端口（默认 38080） | 不需要共享文件系统 |
| describe 由服务端跑时：可达的 OpenAI 兼容端点 | — |

- `source_token` 留空时内部媒体源只靠内网隔离（`middleware.AnalysisSourceToken`），
  跨机部署建议填上。
- `media_base_port` 一般不用填：主机自动判定（顺序见上文「跨机前提」），端口沿用
  `media_base_url`。不用把宿主 IP 或端口写进配置。
- describe 谁来跑：远端没有 VOS 就没有 `v-scheduler` 网关。要么在 V-Cine 里配
  `ai.scene_describe_ai.model` 让 V-Cine 自己扇出（远端完全不需要模型），要么把
  `compute-node.yml` 的 `LLM_BASE_URL` 指到远端可达的端点。
- detect 与 structure 请装在同一台：structure 默认优先提交到 detect 所在节点
  （要读同一个 SQLite），切到别的节点时回退成「带 scenes 提交」，功能仍可用但多一次重试。

**4. 联调**

建一个分析任务，任务行的 `detect_job_base` / `structure_job_base` 应落在该节点。
没配 V-Scheduler 时设置抽屉的「节点」下拉框为空（`/available-nodes` 返回 503），
手写的地址会作为一项列出，但没有健康徽标。
