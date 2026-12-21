# V-Cine 用户使用说明

## 离线启动

安装完成且镜像已在本机后，断网开机或重启应用会复用本地镜像，平台不再向外部镜像仓库发起拉取（三个 profile 的服务都固定 `pull_policy: missing`）。

应用是否启动仍由平台的外部资源就绪门控决定：应用存储、媒体库路径等必需资源就绪、平台创建 `/var/run/vos/apps/com.ictrek.v-cine` 运行时目录之后，容器才会启动。应用包不自行创建该目录，也不关闭这项门控，避免应用早于存储挂载启动、把数据写入系统盘。PGV、V-Scheduler、视频场景检测与结构化服务等本地依赖仍需就绪；首次安装和升级须先准备目标版本镜像。

此启动行为不改变 V-Cine API 的路径、鉴权和请求响应。

升级时沿用原应用存储，并为旧 `amd` 和 `arm` 分别选择 `amd-cpu` 和 `arm-cpu`。旧 `l4t` 选择 `jetson-orin`。通过 VOS API 升级时显式传入新 `profiles`。回退时选择旧版本对应选项。应用 API 保持一致。

在 VOS 的「应用管理 → 应用抽屉 → V-Cine」分组中打开「API 文档」。

V-Cine 是用于整理和播放家庭影音库的自托管媒体服务。

## 安装与访问

安装时按 VOS 主机平台选择 profile：`AMD64` / 通用 `ARM64` / Jetson 设备使用 `jetson-orin`。安装完成后，在 VOS 左侧导航进入：

```text
V-Cine
```

## 数据目录

默认宿主机持久化根目录为：

```text
/data/vos_workspace/nowen
```

目录布局如下：

```text
/data/vos_workspace/nowen/
├── data/   # 配置和登录密钥（数据库为 VOS 共享 PGV，不落本目录）
├── cache/  # 转码缓存
└── media/  # 可由 VOS 托管的媒体目录，容器内为 /media
```

首次进入应用后注册的第一个用户会成为管理员。媒体库可选择容器内 `/media`，或在应用中配置已支持的远程存储。



## VOS 用户认证

在 VOS 内打开时，V-Cine 使用平台注入的 OIDC Fastpath 完成登录。应用后端通过 VOS JWKS 验签 RS256 access token，以 `sub` 绑定本地账号；首次登录会自动创建同名用户。`roles` 含 `system_admin` 的用户映射为 V-Cine 管理员，其余映射为普通用户，角色变更会在下次登录同步。

为避免同名账户接管，已有但尚未绑定 VOS `sub` 的本地账号不会被自动关联，需要管理员完成迁移后再登录。

在使用 Traefik v3 的 VOS 上，从浏览器直接打开应用根地址会跳转到 VOS 应用页面。嵌入页面和 API 请求沿用原有路由。
