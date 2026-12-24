# V-Cine VOS 应用打包说明

本目录包含 VOS app `com.ictrek.v-cine` 的安装包模板。

VOS OIDC 登录会以已验签的 VOS `sub` 绑定 V-Cine 账号；同名的既有本地账号会在首次 VOS 登录时自动绑定，并按 VOS 管理员身份同步为 V-Cine 管理员。
发布流程以 `update_version` 推送 tag 触发的 GitHub Actions 为准；镜像构建与发布解耦（先构建后发布）。

## 镜像准备（发布前必做）

镜像**从源码构建**：
- 通用平台用 `docker/Dockerfile`（AMD64 / 通用 ARM64）；
- Jetson / L4T 用 `docker/Dockerfile.l4t`（arm64 + nvmpi）。

镜像构建完成后写入飞书发布表。`package.sh` 从飞书 `v-cine` 列读取各 profile 的最新镜像 tag；目标 sheet 缺少记录或 tag 前缀与架构不符时直接停止打包。

```text
amd  -> AMD_with_cuda   -> swr.cn-southwest-2.myhuaweicloud.com/ictrek/v-cine:amd_*
arm  -> ARM_without_cuda -> swr.cn-southwest-2.myhuaweicloud.com/ictrek/v-cine:arm_*
l4t  -> l4t             -> swr.cn-southwest-2.myhuaweicloud.com/ictrek/v-cine:l4t_*
```

**一次性 / 基镜像版本变动时**：把基镜像（`oven/bun:1-alpine` / `golang:1.25-alpine` / `nvidia/cuda:12.8.1-runtime-ubuntu22.04` / `ubuntu:22.04`）同步到 SWR。华为 SWR 不接受 OCI 多架构索引，所以**按架构各跑一次**，产出 `<base>-amd64` / `<base>-arm64` 分架构 tag（基镜像不进飞书）：

```bash
ssh tc232  'cd nowen-video && ./scripts/mirror_base_images.sh'   # amd64 基镜像
ssh tc192  'cd nowen-video && ./scripts/mirror_base_images.sh'   # arm64 基镜像
```

**每次发布**：**先构建、后发布**——镜像 tag 为 `<平台>_<日期>_<githash>`（如 `amd_20260909_1a2b3c4`），每次构建唯一、互不覆盖；构建失败直接重跑 `build_image.sh`，不会产生悬空的版本号提交。所有 profile 镜像就绪后再 bump 版本并推 tag 触发 CI。

```bash
cd apps/nowen-video
# ① 构建机上原生构建（基镜像从 SWR 拉，构建走 --pull=false），推 SWR + 写飞书
#    default profile：飞书记录写入该架构的全部 sheet（与 motrix 同一套：
#    amd → AMD_with_cuda、AMD_with_mxn100；
#    arm → ARM_without_cuda、ARM_with_cuda、thor_spark（l4t 只由 --profile l4t 写入，避免同名覆盖），组件列头 v-cine
ssh tc232  'cd nowen-video && git pull && ./build_image.sh'                    # AMD64: amd_<日期>_<sha> + 推送 + 写飞书
ssh tc192  'cd nowen-video && git pull && ./build_image.sh'                    # ARM64: arm_<日期>_<sha> + 推送 + 写飞书
ssh <jetson>'cd nowen-video && git pull && ./build_image.sh --profile l4t'     # Jetson/L4T: l4t_<日期>_<sha> + 推送 + 只写 l4t sheet

# ② 本地：镜像全部就绪后发布——bump VERSION + commit + 推分支和 tag（触发 CI 打包上架）
./update_version
```

`build_image.sh` 的 `VERSION` 默认取 `ictrek.app/VERSION`（`--version` 覆盖，仅作为 build-arg 写入应用，不进镜像 tag）；`--profile default|l4t` 选择构建变体（默认 `default` 即 `docker/Dockerfile`，`l4t` 即 `docker/Dockerfile.l4t`）；`--no-push` / `--no-feishu` 用于调试。
镜像必须先于发布完成构建、推送并登记飞书；打包时从飞书读取各架构最新 tag。SWR 镜像从 0.1.2 起接入；更早的 0.1.1 历史包仍指向 Docker Hub。

## 打包

发布入口是 `update_version`（薄壳委托 `ictrek.app/scripts/update_version.sh`）：bump `VERSION`、提交 release commit、推分支并推送 `vos-v-cine-v${VERSION}` tag；GitHub Actions 收到 tag 后生成 pull 包并更新 GitHub release / VOS App Store。**前置**：所有 profile 镜像已构建、推送并登记飞书。

本地 `package.sh` 只用于调试或手动验证，不会递增或写回 `VERSION`：

```bash
cd apps/nowen-video
PACKAGE_VERSION=0.1.2 ./ictrek.app/scripts/package.sh
```

产出：

```text
ictrek.app/dist/nowen-video_${VERSION}_pull.tar
```

包内为 pull 模式：只有一个 `docker-compose.yml`，含 `amd-cpu`、`arm-cpu`、`jetson-orin` 三个 profile，镜像名写入包内 `.env`，不内嵌镜像归档。`jetson-orin` profile 使用 `runtime: nvidia` + `privileged: true`（Jetson nvmpi 需要）。

## Profiles

| profile | 适用平台 |
| --- | --- |
| `amd` | x86_64 / AMD64 |
| `arm` | 通用 ARM64 |
| `l4t` | Jetson / L4T（Jetson Orin 等，nvmpi 硬解/硬编） |

安装时由 VOS 指定其中一个 profile。手动验证 Compose 时也只启用一个：

```bash
docker compose --profile amd config
docker compose --profile arm config
docker compose --profile l4t config
```

## 通过 Console 发布到应用商店

GitHub Release 完成后，独立的 `appstore` 任务在受限环境 `vos-appstore` 中调用 V-Scheduler 的共享发布工具。在环境中配置直连地址 `VOS_APPSTORE_URL`（只含协议、主机和端口）、`VOS_CONSOLE_USERNAME` 和 `VOS_CONSOLE_PASSWORD`。只允许可信发布分支和本应用的触发标签使用该环境。

任务核对 GitHub 安装包摘要和清单中的 `com.ictrek.v-cine`，通过 OIDC 发布到 `apps-prod` 的 `stable` 渠道，回查版本并比对下载内容。若仅商店步骤失败，先检查该版本是否已入库。确认未入库后只重跑失败任务，不覆盖已有版本。

## Immediate VOS publication

The release workflow submits the release digest to the central publisher and waits for the stable download to match the packaged bytes. Check the appstore job for the delivery link. If it fails, retry the failed job for the same release. Developers need no local dispatch credentials or central repository access.
