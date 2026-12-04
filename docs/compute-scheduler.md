# 远程算力与节点管理（V-Scheduler）

## 1. 范围

**已实现**

- 在 v-cine 里部署、检查、启动、停止、删除分节点上的 Worker 容器。
- 记录默认 Worker 镜像（按硬件 Profile）。
- 读取 V-Scheduler 的节点清单、部署授权、本应用部署与已登记 executor。
- 调度器客户端只覆盖这些管理接口：`/managed-nodes`、`/backend-deployment-access`、
  `/backend-deployments`（含 start / stop / 删除 / models）。

**不在范围**

- 场景检测与视频结构化归外部服务，v-cine 只调它的接口，不登记它们的 executor。
  多节点的做法是 `video_analysis.scene_base_urls` / `structure_base_urls` 直连，
  不经过 V-Scheduler，见[视频分析部署指南](video-analysis-deployment.md#多节点可选)。
- Worker 模式已实现骨架：`/healthz`、`/scheduler/capabilities`、
  `/scheduler/executions/{attempt}/{start,inspect,cancel}`。
  执行请求返回 `501 NO_TASK_TYPES_REGISTERED`，因为还没有自有任务类型。

## 2. 镜像形态：一个镜像两种模式

与 Image Studio 一致：主服务与 Worker 共用同一个镜像，靠部署时注入的
`V_SCHEDULER_BACKEND_CONFIG_B64` 切换模式。

- 主模式：现有入口，启动完整服务。
- Worker 模式：只监听一个端口，暴露 `/healthz`、`/scheduler/capabilities`、
  `/scheduler/executions/{attempt}/{start,inspect,cancel}`。
- 镜像按硬件 Profile 出 tag：`jetson-orin`、`jetson-thor`、`arm64-cpu`、`amd64-cuda`。

## 3. 配置

```yaml
compute_scheduler:
  enabled: false
  base_url: http://v-scheduler:8080/scheduler/api/v1
  token: ""                       # 服务身份，落盘加密
  timeout_seconds: 15
  app_id: com.ictrek.v-cine       # 用于查询部署授权
  worker_container_port: 8911     # Worker 容器内端口
  worker_images: {}               # profile -> 镜像
```

也可以在「节点管理」卡片顶部直接填写调度器地址与 token，保存后立即生效。

token 会加密写入 `config/compute_scheduler.yaml`（`ENC:` 前缀），重启后自动读取。
不需要每次重新填写；输入框留空表示保持不变。

## 4. 界面入口

管理页 → 运行与维护 → **节点管理**（`/admin?drawer=compute-nodes`）。

卡片结构：

1. **调度器连接**：地址、token、保存并加载、刷新。
2. **告警条**：未配置默认镜像、部署授权读取失败。
3. **Worker 列表**：节点、配置、状态、已登记 executor、地址、操作。
4. **部署节点**：选节点与 Profile，镜像可手填，可勾选记为默认值。
5. **操作**：检查、启动、停止、删除。

部署后不需要再点「启动」：调度器对 `pending` 会自动拉起容器，v-cine 提交部署后
按短间隔读回状态（最多约 4 秒），所以界面直接看到 `running` 或带 `last_error` 的
`failed`；若落到 `failed` / `stopped`，部署请求会先自动重试一次启动。

`removed`（已删干净）与 `deleting`（正在删）的行都不在面板显示，
所以点一次「删除」行就消失，不需要重复点。

「检查」不只读状态，还给结论：重新读取部署状态，并探测该 Worker 的 `/healthz`
（3 秒超时），结果直接写在状态列下方。

| 结论 | 含义 |
|---|---|
| 有效：Worker 应答正常（mode） | 容器在运行，`/healthz` 返回 `status: ok` |
| 无效：容器未运行（state） | 调度器状态不是 `running`，附带 `last_error` |
| 无效：调度器还没有分配地址 | 部署没有 endpoint，容器还没起来 |
| 无效：连不上 Worker（detail） | 容器在跑但探测失败，多半是端口未监听或网络被挡 |

手工授权模式下没有通道凭据，但 `/healthz` 不需要凭据，所以「检查」照样有效。

节点清单与部署读取使用 v-cine 的 submitter 服务身份；写操作受 V-Scheduler 授权约束。

授权示例（管理员，V-Scheduler 侧）：

```bash
curl -X PUT "$SCHEDULER/scheduler/api/v1/backend-deployment-access/com.ictrek.v-cine" \
  -H "Authorization: Bearer $ADMIN_TOKEN" -H 'Content-Type: application/json' \
  -d '{"targets":[{"kind":"ssh","id":"<节点 ID>","profile":"jetson-orin"}],
       "repositories":["localhost/v-cine-worker"]}'
```

`repositories` 是不带标签的仓库名。节点 ID 用「节点管理」表格里的节点（与 `vrs_nodes.id` 一致）。
没有这条授权时，部署会返回 403 `BACKEND_DEPLOYMENT_FORBIDDEN`。

## 5. 部署字段

| 字段 | 值 |
|---|---|
| `request_key` | `v-cine-<节点 ID>-<Profile>-<8 位随机>`（每次部署新建记录；`removed` 是终态，复用旧键只会拿回旧记录） |
| `target.kind` | 默认 `ssh` |
| `target.id` / `target.profile` | 节点与硬件 Profile |
| `image` | 手填值 → 配置 `worker_images` → V-Scheduler 授权清单 |
| `container_port` | `worker_container_port` |
| `config.mode` | 自动访问 → `application-backend-v1`；手工授权 → `v-cine-worker-v1`（附 `profile`） |

部署接口不接受挂载、环境变量与多端口。媒体与产物都走网络。

### 两种访问模式

| 模式 | 触发条件 | 注入 `V_SCHEDULER_BACKEND_CHANNEL_TOKEN` | 调度器可探测能力 |
|---|---|---|---|
| 自动访问（通道模式） | 已安装的应用 Compose 声明 `x-v-scheduler-backend-images` | 是 | 是 |
| 手工授权 | 仅 `backend-deployment-access` 里有节点与仓库 | 否 | 否（`/scheduler/*` 返回 503） |

v-cine 按 `GET /backend-deployment-access/{app}` 的 `automatic` 选择模式。手工授权不能使用
`application-backend-v1`：调度器会返回 409 `BACKEND_IMAGE_NOT_PUBLISHED`。
要真正让 Worker 被调度（上报能力、登记 executor），必须先走自动访问，即发布镜像并在
Compose 里声明 `x-v-scheduler-backend-images`。

## 6. 故障与提示

| 现象 | 原因 | 处理 |
|---|---|---|
| 读取部署授权失败：调度器拒绝了服务身份 | token 未保存或已撤销 | 在卡片顶部重新填写并保存 |
| 尚无默认 worker 镜像 | `worker_images` 与授权清单都为空 | 部署时手填镜像，或配置默认镜像 |
| `BACKEND_STATE_CONFLICT`（409） | 对已 `removed` 的部署执行启动或停止 | 重新部署；`removed` / `deleting` 记录不在面板显示 |
| `BACKEND_TASKS_ACTIVE`（409） | 该部署还有运行中的任务 | 等任务结束再停止或删除 |
| `BACKEND_BUSY`（409） | 调度器正在处理同一条部署 | 等状态稳定后重试 |
| `BACKEND_DEPLOYMENT_FORBIDDEN`（403） | 应用没有该节点的部署授权，或 token 的 app_id 与配置不一致 | 管理员设置 backend-deployment-access：授权目标节点 + 镜像仓库 |
| `BACKEND_IMAGE_NOT_PUBLISHED` | 镜像不在已发布清单内 | 使用授权清单里的镜像，或让管理员授权 |
| `NODE_HAS_BACKEND_DEPLOYMENTS` | 节点还有未删除的部署 | 先删除部署 |

## 7. 镜像

生产镜像 `docker/Dockerfile` 同时包含主服务与 Worker 两种模式：容器里只要存在
`V_SCHEDULER_BACKEND_CONFIG_B64` 且 `mode=v-cine-worker-v1`，进程就按 Worker 启动
（`/healthz`、`/scheduler/capabilities`、`/scheduler/executions/*`）。

本地验证某个镜像可用：

```bash
docker build -f docker/Dockerfile -t localhost/v-cine-worker:dev .
docker run --rm -p 8911:8911 \
  -e V_SCHEDULER_BACKEND_CONFIG_B64=$(printf '%s' '{"mode":"v-cine-worker-v1","profile":"jetson-orin"}' | base64 -w0) \
  -e V_SCHEDULER_BACKEND_CHANNEL_TOKEN=dev-token \
  localhost/v-cine-worker:dev
curl -s http://127.0.0.1:8911/healthz
```

期望 `{"status":"ok","mode":"v-cine-worker-v1",...}`。镜像名字必须带仓库前缀，
规则见上表；目标节点上必须已有该镜像（调度器先 `docker image inspect`，失败才 `docker pull`）。

## 8. 手工联调（不需要真实 V-Scheduler）

```bash
python3 scripts/mock-compute-scheduler.py 18090
make dev
```

1. 打开 `/admin?drawer=compute-nodes`。
2. 调度器地址填 `http://172.17.0.1:18090/scheduler/api/v1`，token 随意，保存并加载。
3. 期望看到节点「书房 / 客厅」；Worker 列表初始为空。
4. 点「部署节点」，选节点与 Profile，镜像填 `localhost/v-cine-worker:dev`，点部署。
5. 点「检查 / 启动 / 停止 / 删除」，观察行内状态变化（删除一次即从列表消失）。
6. 模拟器终端会打印部署与启停记录。

`AUTOMATIC` 常量控制是否模拟「已声明发布镜像」：`True` 时部署走通道模式；
改成 `False` 可复现手工授权路径（自动镜像为空，部署允许 `v-cine-worker-v1`）。

## 9. 验证记录

- 已验证（自动化）：调度器客户端的执行位置、部署、授权、错误映射。
- 已验证（接口）：节点面板数据、部署时镜像来源与拒绝原因、Worker 启停、默认镜像持久化。
- 未验证：浏览器点击流程。
- 未验证：真实 Worker 镜像与真实 V-Scheduler 的部署联调。
- 已验证：Worker 模式启动、健康检查、能力声明、执行路由骨架（`internal/worker` 单测 + 本地镜像实跑）。
- 已验证：`config/compute_scheduler.yaml` 分片在重启后可被加载（token 不用重填）。
- 已验证：重复部署使用新 `request_key`，旧 `removed` 记录不出现在面板；新部署容器 running 且健康检查通过。
- 已验证：手工授权下部署 `localhost/v-cine-worker:dev` 到节点 `192`，容器进入 running 且健康检查通过；
  `/scheduler/capabilities` 因无通道凭据返回 503（符合手工模式的预期）。
- 未实现：具体的自有任务类型（场景检测与结构化不走这条链路）。
