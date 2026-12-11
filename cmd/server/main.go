package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/nowen-video/nowen-video/internal/config"
	"github.com/nowen-video/nowen-video/internal/database"
	"github.com/nowen-video/nowen-video/internal/handler"
	embyh "github.com/nowen-video/nowen-video/internal/handler/emby"
	"github.com/nowen-video/nowen-video/internal/middleware"
	"github.com/nowen-video/nowen-video/internal/model"
	"github.com/nowen-video/nowen-video/internal/observability"
	"github.com/nowen-video/nowen-video/internal/repository"
	"github.com/nowen-video/nowen-video/internal/service"
	"github.com/nowen-video/nowen-video/internal/version"
	"github.com/nowen-video/nowen-video/internal/worker"

	"github.com/gin-gonic/gin"
	"github.com/nowen-video/nowen-video/internal/safego"
)

func main() {
	appVer := version.Current()

	// 初始化日志（bootstrap：配置加载前先建 logger，配置加载后按 Debug 切换）
	logger := config.BootstrapZap() // safego/config_store 等基础设施通过 zap 全局 logger 记录
	sugar := logger.Sugar()

	// Worker 模式：镜像内的第二入口。由 V-Scheduler 部署时注入的配置触发，
	// 只监听一个端口，不连接数据库、不加载 Web。
	if workerCfg, ok, workerErr := worker.ConfigFromEnv(); workerErr != nil {
		sugar.Fatalf("Worker 配置无效: %v", workerErr)
	} else if ok {
		if runErr := worker.NewServer(workerCfg, os.Getenv(worker.ChannelTokenEnv), sugar).Run(context.Background()); runErr != nil {
			sugar.Fatalf("Worker 运行失败: %v", runErr)
		}
		return
	}

	// 加载配置
	cfg, err := config.Load()
	if err != nil {
		sugar.Fatalf("加载配置失败: %v", err)
	}

	// 按配置重建 logger（级别/格式/输出文件/轮转），覆盖 bootstrap logger
	logger = cfg.BuildZap()
	sugar = logger.Sugar()
	defer logger.Sync()

	// 初始化数据库
	db, err := database.Open(&cfg.Database, logger)
	if err != nil {
		sugar.Fatalf("连接数据库失败: %v", err)
	}

	// 自动迁移
	if err := model.AutoMigrate(db); err != nil {
		sugar.Fatalf("数据库迁移失败: %v", err)
	}
	sugar.Info("数据库迁移完成")

	// 初始化各层
	repos := repository.NewRepositories(db)

	// 确保 pgvector HNSW 索引存在（仅 PostgreSQL）
	if repos.Scene != nil {
		if err := repos.Scene.EnsureHNSWIndexes(); err != nil {
			sugar.Warnf("创建 HNSW 索引失败: %v", err)
		}
	}
	services := service.NewServices(repos, cfg, sugar)
	handlers := handler.NewHandlers(services, repos, cfg, sugar)

	// 确保首次运行时创建管理员账号
	if err := services.User.EnsureAdminExists(); err != nil {
		sugar.Warnf("创建默认管理员失败: %v", err)
	}

	// 启动时清理孤立数据（处理历史遗留的数据不一致问题）
	services.Library.CleanOrphanedData()

	// 若配置开启，随主服务拉起 Python 番号刮削微服务（子进程）
	pythonLauncher := service.NewAdultPythonLauncher(cfg, sugar)
	if err := pythonLauncher.Start(); err != nil {
		sugar.Warnf("[adult-python] 启动 Python 微服务失败（不影响主服务）: %v", err)
	}
	// 将启动器注入到 handler，用户在前端保存配置时可按需拉起 / 回收子进程
	if handlers.AdultScraper != nil {
		handlers.AdultScraper.SetPythonLauncher(pythonLauncher)
	}

	// 设置路由
	if !cfg.App.Debug {
		gin.SetMode(gin.ReleaseMode)
	}
	r := gin.Default()

	webBasePath := cfg.App.WebBasePath

	// 全局中间件
	// 默认放行 Tauri 桌面端的两种 webview origin：
	// - Windows WebView2：http://tauri.localhost
	// - macOS/Linux：tauri://localhost
	// 用户配置的 CORSOrigins 会叠加生效
	corsOrigins := append([]string{
		"tauri://localhost",
		"http://tauri.localhost",
		"https://tauri.localhost",
	}, cfg.App.CORSOrigins...)

	// 记录外部访问用的主机：容器内看不到宿主地址，远端节点回源拉流时要用它。
	// 必须最先注册：Gin 的 r.Use 只对之后注册的路由生效。
	// 容器/网关后面时 Host 常被改写成上游地址，优先用 X-Forwarded-Host。
	r.Use(func(c *gin.Context) {
		host := c.Request.Header.Get("X-Forwarded-Host")
		if host == "" {
			host = c.Request.Host
		}
		// 多级代理用逗号分隔，取最左边那个（最接近浏览器）。
		if first, _, found := strings.Cut(host, ","); found {
			host = first
		}
		service.SetObservedMediaHost(host)
		c.Next()
	})

	// RED 指标中间件：请求计数、延迟直方图、在途请求（/metrics 由内部端口暴露，不挂主路由）
	r.Use(middleware.PrometheusMiddleware())
	r.Use(middleware.CORS(corsOrigins...))
	r.Use(middleware.Security())
	r.Use(middleware.RateLimitWithConfig(middleware.RateLimitConfig{
		MaxRequests:  600, // 每分钟600次请求
		Window:       time.Minute,
		ExcludePaths: []string{"/api/ws"}, // WebSocket 不受速率限制
	}))

	// 日志脱敏中间件：脱敏敏感参数，避免 token、密码等出现在日志中
	r.Use(middleware.LogSanitizer())

	// 请求日志中间件：记录所有 API 请求到系统日志
	r.Use(middleware.RequestLogger(repos.SystemLog))

	// JWT Secret 安全检查
	if cfg.Secrets.JWTSecret == "" {
		sugar.Fatal("JWT Secret 未配置或自动生成失败，无法启动")
	}
	if cfg.IsDefaultJWTSecret() {
		sugar.Infof("ℹ️  使用自动生成的 JWT Secret，已持久化到 %s/.jwt_secret（重启不会导致登录失效）。如需自定义请在配置文件中设置 secrets.jwt_secret。", cfg.App.DataDir)
	}

	// 带服务端校验的 JWT 中间件（支持 API Key 兜底）：
	// 先尝试 JWT（TokenVersion 校验 + 封禁拦截），失败后若 token 以 nk_ 开头则走 API Key
	jwtMiddleware := middleware.JWTAuthWithAPIKeyFallback(
		cfg.Secrets.JWTSecret,
		services.Auth.ValidateTokenVersion,
		services.ApiKey.Validate,
		sugar,
	)

	// Refresh 专用中间件：允许"签名合法但已过期"的 token 进行一次续签，
	// 避免用户打开应用时正好 token 过期而被直接踢回登录页。
	// 仍会校验 TokenVersion / 禁用状态，因此密码变更/封号后旧 token 仍无法续签。
	jwtRefreshMiddleware := middleware.JWTAuthAllowExpired(
		cfg.Secrets.JWTSecret,
		services.Auth.ValidateTokenVersion,
	)

	// 登录日志清理定时任务：保留90天
	go safego.Run(func() {
		ticker := time.NewTicker(24 * time.Hour)
		defer ticker.Stop()
		_ = repos.LoginLog.CleanOlderThan(90)
		for range ticker.C {
			_ = repos.LoginLog.CleanOlderThan(90)
		}
	})

	// 系统日志清理定时任务：保留30天
	go safego.Run(func() {
		ticker := time.NewTicker(24 * time.Hour)
		defer ticker.Stop()
		repos.SystemLog.CleanOlderThan(30)
		for range ticker.C {
			repos.SystemLog.CleanOlderThan(30)
		}
	})

	// 转码孤儿缓存清理：只删已无媒体记录的目录，每天执行
	go safego.Run(func() {
		for {
			if err := services.Transcode.CleanupOrphanTranscodeCaches(); err != nil {
				sugar.Warnf("转码孤儿缓存清理失败: %v", err)
			}
			time.Sleep(24 * time.Hour)
		}
	})

	// 图片类缓存孤儿清理：回收 cache/images（含 series / persons 命名空间）、covers、thumbnails
	// 下已无数据库引用的目录，每天执行（首次循环即启动时执行一次）。策略与安全阀见 image_cache_cleaner.go。
	go safego.Run(func() {
		for {
			if services.ImageCacheCleaner != nil {
				if _, err := services.ImageCacheCleaner.CleanOrphanImageCaches(); err != nil {
					sugar.Warnf("图片缓存孤儿清理失败: %v", err)
				}
			}
			time.Sleep(24 * time.Hour)
		}
	})

	// 记录服务启动事件
	go safego.Run(func() {
		_ = repos.SystemLog.Create(&model.SystemLog{
			Type:    model.LogTypeSystem,
			Level:   model.LogLevelInfo,
			Message: "服务启动",
			Source:  "startup",
			Detail:  fmt.Sprintf("版本: %s, Go: %s, OS: %s/%s", appVer, runtime.Version(), runtime.GOOS, runtime.GOARCH),
		})
	})

	// 公开路由（无需认证）
	auth := r.Group("/api/auth")
	{
		auth.POST("/login", handlers.Auth.Login)
		auth.GET("/status", handlers.Auth.Status)                                // 系统初始化状态（公开）
		auth.POST("/register", middleware.RateLimit(10), handlers.Auth.Register) // 注册接口额外限制：每分钟10次
	}

	// 桌面端健康检查（公开，供 Tauri 壳健康探测）
	r.GET("/api/health", func(c *gin.Context) {
		features := gin.H{
			"emby_compat":      true,
			"emby_discovery":   cfg.Emby.EnableAutoDiscovery,
			"ai_enabled":       cfg.AI.Enabled,
			"smart_search":     cfg.AI.EnableSmartSearch,
			"recommend_reason": cfg.AI.EnableRecommendReason,
			"metadata_enhance": cfg.AI.EnableMetadataEnhance,
			"webdav":           cfg.Storage.WebDAV.Enabled,
			"alist":            cfg.Storage.Alist.Enabled,
			"s3":               cfg.Storage.S3.Enabled,
			"strm_hls_rewrite": cfg.STRM.RewriteHLS,
		}
		health := gin.H{
			"status":      "ok",
			"version":     appVer,
			"server_name": cfg.Emby.ServerName,
			"go":          runtime.Version(),
			"os":          runtime.GOOS,
			"arch":        runtime.GOARCH,
			"port":        cfg.App.Port,
			"listen_addr": fmt.Sprintf(":%d", cfg.App.Port),
			"lan_ips":     getLocalIPv4Addresses(),
			"features":    features,
		}
		c.JSON(200, gin.H{
			"status":      health["status"],
			"version":     health["version"],
			"server_name": health["server_name"],
			"go":          health["go"],
			"os":          health["os"],
			"arch":        health["arch"],
			"port":        health["port"],
			"listen_addr": health["listen_addr"],
			"lan_ips":     health["lan_ips"],
			"features":    health["features"],
			"data":        health,
		})
	})

	// 能力发现（公开，只读）：功能三态清单，供前端决定渲染 / 隐藏 / 提示去配置
	r.GET("/api/capabilities", handlers.Capability.List)

	// 需要认证的auth路由
	r.POST("/api/auth/vos-oidc", handlers.Auth.LoginWithVOSOIDC)
	authProtected := r.Group("/api/auth")
	{
		// refresh 用宽松中间件：允许过期 token 续签
		authProtected.POST("/refresh", jwtRefreshMiddleware, handlers.Auth.RefreshToken)
		// 改密要求严格校验
		authProtected.PUT("/password", jwtMiddleware, handlers.Auth.ChangePassword)
	}

	// PWA 资源文件（公开访问）
	r.GET("/manifest.json", func(c *gin.Context) {
		c.File(cfg.App.WebDir + "/manifest.json")
	})
	r.GET("/sw.js", func(c *gin.Context) {
		c.Header("Service-Worker-Allowed", "/")
		c.File(cfg.App.WebDir + "/sw.js")
	})

	// WebSocket路由（需要认证）
	r.GET("/api/ws", jwtMiddleware, handlers.WS.HandleWebSocket)

	// 需要认证的路由
	api := r.Group("/api")
	api.Use(jwtMiddleware)
	{
		// 媒体库
		api.GET("/libraries", handlers.Library.List)
		api.GET("/libraries/scan-status", middleware.AdminOnly(), handlers.Library.ScanStatus)
		api.POST("/libraries", middleware.AdminOnly(), handlers.Library.Create)
		api.PUT("/libraries/:id", middleware.AdminOnly(), handlers.Library.Update)
		api.POST("/libraries/:id/scan", middleware.AdminOnly(), handlers.Library.Scan)
		api.POST("/libraries/:id/reindex", middleware.AdminOnly(), handlers.Library.Reindex)
		api.DELETE("/libraries/:id", middleware.AdminOnly(), handlers.Library.Delete)

		// 媒体守卫：非管理员访问媒体时校验媒体库权限 + 内容分级 + 每日时长
		guardByMediaID := handler.MediaPermissionGuard(services.Permission, repos.Media, "id")
		guardByMediaIDParam := handler.MediaPermissionGuard(services.Permission, repos.Media, "mediaId")
		guardByLibraryQuery := handler.LibraryPermissionGuard(services.Permission, "")

		// 媒体内容
		api.GET("/media", guardByLibraryQuery, handlers.Media.List)
		api.GET("/media/:id", guardByMediaID, handlers.Media.Detail)
		api.GET("/media/:id/enhanced", guardByMediaID, handlers.Media.DetailEnhanced)
		api.GET("/media/:id/versions", guardByMediaID, handlers.Media.Versions)
		api.GET("/media/recent", handlers.Media.Recent)
		api.GET("/media/recent/aggregated", handlers.Media.RecentAggregated)
		api.GET("/media/recent/mixed", handlers.Media.RecentMixed)
		api.GET("/media/aggregated", guardByLibraryQuery, handlers.Media.ListAggregated)
		api.GET("/media/mixed", guardByLibraryQuery, handlers.Media.ListMixed)
		api.GET("/media/continue", handlers.Media.Continue)

		// 剧集合集
		api.GET("/series", handlers.Series.List)
		api.GET("/series/:id", handlers.Series.Detail)
		api.GET("/series/:id/seasons", handlers.Series.Seasons)
		api.GET("/series/:id/seasons/:season", handlers.Series.SeasonEpisodes)
		api.GET("/series/:id/next", handlers.Series.NextEpisode)

		// 流媒体（全部挂载媒体权限守卫）
		api.GET("/stream/:id/info", guardByMediaID, handlers.Stream.MediaInfo)
		api.GET("/stream/:id/direct", guardByMediaID, handlers.Stream.Direct)
		api.GET("/stream/:id/remux", guardByMediaID, handlers.Stream.Remux)
		api.GET("/stream/:id/master.m3u8", guardByMediaID, handlers.Stream.Master)
		api.GET("/stream/:id/:quality/:segment", guardByMediaID, handlers.Stream.Segment)
		// 播放进度上报（驱动 Throttling 节流）
		api.POST("/stream/:id/playback", guardByMediaID, handlers.Stream.Playback)
		// 客户端带宽上报（驱动 ABR 档位过滤建议）
		api.POST("/stream/:id/bandwidth", guardByMediaID, handlers.Stream.Bandwidth)
		// 节流/转码状态快照（供前端播放器 Settings 菜单可视化）
		api.GET("/stream/:id/throttle", guardByMediaID, handlers.Stream.ThrottleStatus)

		// STRM 远程流专用端点
		api.GET("/stream/:id/strm-seg", guardByMediaID, handlers.Stream.STRMSegment) // HLS 分片/子 playlist/key 代理
		api.GET("/stream/:id/strm-check", guardByMediaID, handlers.Stream.STRMCheck) // 链路健康检查

		// 多音轨 HLS 路由（独立于 /stream/:id/:quality/... 避免参数冲突）
		// /api/audio-track/:id/:trackIdx.m3u8       按需音轨 playlist
		// /api/audio-track/:id/:trackIdx/:seg        按需音轨分片
		api.GET("/audio-track/:id/:trackIdx", guardByMediaID, handlers.Stream.AudioPlaylist)
		api.GET("/audio-track/:id/:trackIdx/:seg", guardByMediaID, handlers.Stream.AudioSegment)

		// 海报/缩略图（不做权限校验：海报属于媒体元信息，不可播放）
		api.GET("/media/:id/poster", handlers.Stream.Poster)
		// 横版背景图（首页"继续观看"、分集卡、Pulse 等横版槽位，Android 端亦请求此路由）
		api.GET("/media/:id/backdrop", handlers.Stream.Backdrop)

		_ = guardByMediaIDParam // 单保留变量供下文使用

		api.GET("/series/:id/poster", handlers.Series.Poster)
		api.GET("/series/:id/backdrop", handlers.Series.Backdrop)
		api.GET("/series/:id/persons", handlers.Series.GetPersons)
		api.GET("/media/:id/persons", handlers.Media.GetPersons)

		// 演员作品
		api.GET("/persons/:id", handlers.Media.GetPersonDetail)
		api.GET("/persons/:id/media", handlers.Media.GetPersonMedia)
		api.GET("/persons/:id/profile", handlers.Media.PersonProfile)

		// 字幕
		api.GET("/subtitle/:id/tracks", handlers.Subtitle.ListTracks)
		api.GET("/subtitle/:id/extract/:index", handlers.Subtitle.ExtractTrack)
		api.GET("/subtitle/external", handlers.Subtitle.ServeExternal)
		// P0: 批量字幕提取导出
		api.POST("/subtitle/:id/extract-all", handlers.Subtitle.ExtractAll)
		// P2: 异步字幕提取（大文件）
		api.POST("/subtitle/:id/extract-all/async", handlers.Subtitle.ExtractAllAsync)
		// 下载已提取的字幕文件
		api.GET("/subtitle/download", handlers.Subtitle.DownloadExtracted)

		// 字幕在线搜索与下载
		api.GET("/subtitle/:id/search", handlers.SubtitleSearch.SearchSubtitles)
		api.POST("/subtitle/:id/download", handlers.SubtitleSearch.DownloadSubtitle)

		// AI 字幕生成（语音识别）
		api.POST("/subtitle/:id/ai/generate", handlers.Subtitle.GenerateAISubtitle)
		api.GET("/subtitle/:id/ai/status", handlers.Subtitle.GetAISubtitleStatus)
		api.GET("/subtitle/:id/ai/serve", handlers.Subtitle.ServeAISubtitle)
		api.DELETE("/subtitle/:id/ai", handlers.Subtitle.DeleteAISubtitle)

		// 字幕翻译（AI 翻译）
		api.POST("/subtitle/:id/translate", handlers.Subtitle.TranslateSubtitle)
		api.GET("/subtitle/:id/translate/status", handlers.Subtitle.GetTranslateStatus)
		api.GET("/subtitle/:id/translate/:lang/serve", handlers.Subtitle.ServeTranslatedSubtitle)

		// ASR 服务状态
		api.GET("/asr/status", handlers.Subtitle.GetASRStatus)

		// 字幕预处理状态（用户可查询）
		api.GET("/subtitle-preprocess/media/:id/status", handlers.SubtitlePreprocess.GetMediaStatus)

		// 视频预处理（用户可查询状态和播放预处理内容）
		api.GET("/preprocess/media/:id/status", handlers.Preprocess.GetMediaTask)
		api.GET("/preprocess/media/:id/master.m3u8", handlers.Preprocess.ServePreprocessedMaster)
		api.GET("/preprocess/media/:id/:quality/:segment", handlers.Preprocess.ServePreprocessedSegment)
		api.GET("/preprocess/media/:id/thumbnail", handlers.Preprocess.ServeThumbnail)
		api.GET("/preprocess/media/:id/keyframe/:index", handlers.Preprocess.ServeKeyframe)
		api.GET("/preprocess/media/:id/sprite.jpg", handlers.Preprocess.ServeSprite)
		api.GET("/preprocess/media/:id/sprite.vtt", handlers.Preprocess.ServeSpriteVTT)

		// 元数据刮削（管理员）
		api.POST("/media/:id/scrape", middleware.AdminOnly(), handlers.Metadata.ScrapeMedia)

		// 视频分析结果（媒体权限守卫）
		api.GET("/media/:id/video-analysis", guardByMediaID, handlers.VideoAnalysis.GetMediaResult)
		api.GET("/media/:id/video-analysis/scenes/:sceneIndex/grid", guardByMediaID, handlers.VideoAnalysis.ServeSceneGrid)
		api.GET("/video-analysis/scenes/search", handlers.VideoAnalysis.SearchScenes)
		api.GET("/video-analysis/tasks/:id/scenes", handlers.VideoAnalysis.ListScenesByTask)
		api.GET("/video-analysis/tasks/:id/workflow", handlers.VideoAnalysis.GetWorkflow)
		api.POST("/video-analysis/tasks/:id/run-stage", handlers.VideoAnalysis.RunStage)
		api.POST("/video-analysis/tasks/:id/run-all", handlers.VideoAnalysis.RunAll)
		api.POST("/video-analysis/tasks/:id/run-missing", handlers.VideoAnalysis.RunMissing)
		// describe 阶段缺模型时的 Model Hub 下载状态查询（只读，登录用户可用）
		api.GET("/video-analysis/models/status", handlers.VideoAnalysis.ModelHubStatus)

		// 用户
		api.GET("/users/me", handlers.User.Profile)
		api.PUT("/users/me", handlers.User.UpdateProfile)
		api.GET("/users/me/login-logs", handlers.User.LoginLogs)
		api.PUT("/users/me/progress/:mediaId", handlers.User.UpdateProgress)
		api.GET("/users/me/favorites", handlers.User.Favorites)
		api.POST("/users/me/favorites/:mediaId", handlers.User.AddFavorite)
		api.DELETE("/users/me/favorites/:mediaId", handlers.User.RemoveFavorite)
		api.GET("/users/me/favorites/:mediaId/check", handlers.User.CheckFavorite)
		api.GET("/users/me/progress/:mediaId", handlers.User.GetProgress)

		// 观看历史
		api.GET("/users/me/history", handlers.User.History)
		api.DELETE("/users/me/history/:mediaId", handlers.User.DeleteHistory)
		api.DELETE("/users/me/history", handlers.User.ClearHistory)

		// API Key 管理
		api.GET("/users/me/api-keys", handlers.ApiKey.List)
		api.POST("/users/me/api-keys", handlers.ApiKey.Create)
		api.DELETE("/users/me/api-keys/:id", handlers.ApiKey.Revoke)
		api.DELETE("/users/me/api-keys/:id/hard", handlers.ApiKey.Delete)

		// 播放列表
		api.GET("/playlists", handlers.Playlist.List)
		api.POST("/playlists", handlers.Playlist.Create)
		api.GET("/playlists/:id", handlers.Playlist.Detail)
		api.DELETE("/playlists/:id", handlers.Playlist.Delete)
		api.POST("/playlists/:id/items/:mediaId", handlers.Playlist.AddItem)
		api.DELETE("/playlists/:id/items/:mediaId", handlers.Playlist.RemoveItem)

		// 搜索
		api.GET("/search", handlers.Media.Search)
		api.GET("/search/advanced", handlers.Media.SearchAdvanced)
		api.GET("/search/mixed", handlers.Media.SearchMixed)

		// 智能推荐
		api.GET("/recommend", handlers.Recommend.GetRecommendations)
		api.GET("/recommend/similar/:mediaId", handlers.Recommend.GetSimilarMedia)

		// AI 智能搜索
		api.GET("/ai/search", handlers.AI.SmartSearch)

		// 投屏
		api.GET("/cast/devices", handlers.Cast.ListDevices)
		api.POST("/cast/devices/refresh", handlers.Cast.RefreshDevices)
		api.POST("/cast/start", handlers.Cast.CastMedia)
		api.GET("/cast/sessions", handlers.Cast.ListSessions)
		api.GET("/cast/sessions/:sessionId", handlers.Cast.GetSession)
		api.POST("/cast/sessions/:sessionId/control", handlers.Cast.ControlCast)
		api.DELETE("/cast/sessions/:sessionId", handlers.Cast.StopSession)

		// 视频书签
		api.POST("/bookmarks", handlers.Bookmark.Create)
		api.GET("/bookmarks", handlers.Bookmark.ListByUser)
		api.GET("/bookmarks/media/:mediaId", handlers.Bookmark.ListByMedia)
		api.PUT("/bookmarks/:id", handlers.Bookmark.Update)
		api.DELETE("/bookmarks/:id", handlers.Bookmark.Delete)

		// 评论与评分
		api.GET("/media/:id/comments", handlers.Comment.ListByMedia)
		api.POST("/media/:id/comments", handlers.Comment.Create)
		api.DELETE("/comments/:id", handlers.Comment.Delete)
		api.GET("/media/:id/danmaku", handlers.Danmaku.ListByMedia)

		// 播放统计
		api.POST("/stats/playback", handlers.Stats.RecordPlayback)
		api.GET("/stats/me", handlers.Stats.GetUserStats)

		// 播放错误上报（前端视频播放器错误日志）
		api.POST("/logs/playback-error", handlers.SystemLog.ReportPlaybackError)

		// ==================== V2: 音乐库 ====================
		api.GET("/music/tracks", handlers.Music.ListTracks)
		api.GET("/music/albums", handlers.Music.ListAlbums)
		api.GET("/music/albums/:id", handlers.Music.GetAlbum)
		api.GET("/music/search", handlers.Music.SearchMusic)
		api.GET("/music/tracks/:id/lyrics", handlers.Music.GetLyrics)
		api.POST("/music/tracks/:id/love", handlers.Music.ToggleLove)
		api.GET("/music/playlists", handlers.Music.ListPlaylists)
		api.POST("/music/playlists", handlers.Music.CreatePlaylist)
		api.GET("/music/playlists/:id", handlers.Music.GetPlaylist)
		api.POST("/music/playlists/:id/tracks", handlers.Music.AddToPlaylist)

		// ==================== V2: 图片库 ====================
		api.GET("/photos", handlers.Photo.ListPhotos)
		api.GET("/photos/:id", handlers.Photo.GetPhoto)
		api.GET("/photos/albums", handlers.Photo.ListAlbums)
		api.POST("/photos/albums", handlers.Photo.CreateAlbum)
		api.POST("/photos/albums/:id/photos", handlers.Photo.AddPhotosToAlbum)
		api.POST("/photos/:id/favorite", handlers.Photo.ToggleFavorite)
		api.POST("/photos/:id/rating", handlers.Photo.SetRating)
		api.GET("/photos/search", handlers.Photo.SearchPhotos)
		api.GET("/photos/stats", handlers.Photo.GetStats)

		// ==================== V2: 联邦架构（共享媒体搜索） ====================
		api.GET("/federation/search", handlers.Federation.SearchSharedMedia)
		api.GET("/federation/stream/:id", handlers.Federation.GetSharedMediaStream)

		// ==================== V3: AI 场景识别与内容理解 ====================
		api.POST("/media/:id/ai/chapters", handlers.AIScene.GenerateChapters)

		// ==================== 电影系列合集 ====================
		api.GET("/media/:id/collection", handlers.Collection.GetMediaCollection)
		api.GET("/collections", handlers.Collection.ListCollections)
		api.GET("/collections/search", handlers.Collection.SearchCollections) // search 必须在 :id 之前注册
		api.GET("/collections/:id", handlers.Collection.GetCollectionDetail)
		api.GET("/collections/:id/poster", handlers.Collection.Poster)
		api.GET("/media/:id/chapters", handlers.AIScene.GetChapters)
		api.POST("/media/:id/ai/highlights", handlers.AIScene.ExtractHighlights)
		api.GET("/media/:id/highlights", handlers.AIScene.GetHighlights)
		api.POST("/media/:id/ai/covers", handlers.AIScene.GenerateCoverCandidates)
		api.GET("/media/:id/covers", handlers.AIScene.GetCoverCandidates)
		api.POST("/media/:id/covers/:candidateId/select", handlers.AIScene.SelectCover)
		api.POST("/media/:id/covers/apply", handlers.AIScene.ApplyCover)
		api.GET("/media/:id/ai/tasks", handlers.AIScene.GetAnalysisTasks)
		api.GET("/ai/tasks/:taskId", handlers.AIScene.GetAnalysisTask)

	}

	// 内部媒体源：供 detect/structure 视频分析服务按 mediaId 拉流，不走用户 JWT。
	// 令牌由 video_analysis.source_token 配置；为空时仅依赖内网隔离。
	internal := r.Group("/internal")
	internal.Use(middleware.AnalysisSourceToken(cfg.VideoAnalysis.SourceToken))
	{
		internal.GET("/video-analysis/source/:id", handlers.Stream.AnalysisSource)
	}

	// 豆瓣 Cookie 懒人版一键导入（公开路由，通过一次性 token 鉴权，专供 douban.com 页面 Bookmarklet 跨域调用）
	// 自带跨域放行：仅放行 douban.com / www.douban.com / *.douban.com
	r.OPTIONS("/api/admin/settings/douban/import", handler.DoubanImportCORS(), func(c *gin.Context) { c.Status(http.StatusNoContent) })
	r.POST("/api/admin/settings/douban/import", handler.DoubanImportCORS(), handlers.Admin.ImportDoubanCookie)

	// 管理路由
	admin := r.Group("/api/admin")
	admin.Use(jwtMiddleware, middleware.AdminOnly())
	{
		admin.GET("/users", handlers.Admin.ListUsers)
		admin.POST("/users", handlers.Admin.CreateUser)
		admin.PUT("/users/:id", handlers.Admin.UpdateUser)
		admin.POST("/users/:id/disabled", handlers.Admin.SetUserDisabled)
		admin.DELETE("/users/:id", handlers.Admin.DeleteUser)
		admin.PUT("/users/:id/password", handlers.Admin.ResetUserPassword)

		// 登录日志 / 审计日志
		admin.GET("/login-logs", handlers.Admin.ListLoginLogs)
		admin.GET("/audit-logs", handlers.Admin.ListAuditLogs)

		// 邀请码管理
		admin.GET("/invite-codes", handlers.Admin.ListInviteCodes)
		admin.POST("/invite-codes", handlers.Admin.CreateInviteCode)
		admin.DELETE("/invite-codes/:id", handlers.Admin.DeleteInviteCode)
		admin.GET("/system", handlers.Admin.SystemInfo)
		admin.GET("/transcode/status", handlers.Admin.TranscodeStatus)
		admin.GET("/transcode/throttle", handlers.Admin.TranscodeThrottleStats)
		admin.POST("/transcode/:taskId/cancel", handlers.Admin.CancelTranscode)
		// 转码任务管理面板（与预处理交互对齐）
		// 注意：使用 /transcode-tasks 前缀，避免与上面 /transcode/:taskId/cancel 的通配段产生 Gin 路由冲突
		admin.GET("/transcode-tasks", handlers.Admin.ListTranscodeTasks)
		admin.GET("/transcode-tasks/statistics", handlers.Admin.GetTranscodeStatistics)
		admin.POST("/transcode-tasks/batch-cancel", handlers.Admin.BatchCancelTranscodeTasks)
		admin.POST("/transcode-tasks/batch-delete", handlers.Admin.BatchDeleteTranscodeTasks)
		admin.POST("/transcode-tasks/batch-retry", handlers.Admin.BatchRetryTranscodeTasks)
		admin.POST("/transcode-tasks/batch-submit", handlers.Admin.BatchSubmitTranscodeTasks)
		admin.POST("/transcode-tasks/:id/cancel", handlers.Admin.CancelTranscodeTask)
		admin.POST("/transcode-tasks/:id/retry", handlers.Admin.RetryTranscodeTask)
		admin.DELETE("/transcode-tasks/:id", handlers.Admin.DeleteTranscodeTask)

		// TMDb 配置管理
		admin.GET("/settings/tmdb", handlers.Admin.GetTMDbConfig)
		admin.PUT("/settings/tmdb", handlers.Admin.UpdateTMDbConfig)
		admin.DELETE("/settings/tmdb", handlers.Admin.ClearTMDbConfig)
		admin.GET("/settings/tmdb/validate", handlers.Admin.ValidateTMDbConfig)
		admin.POST("/settings/tmdb/test", handlers.Admin.TestTMDbAPIKey)
		// TMDb 代理配置（API / 图片镜像，国内直连超时时使用）
		admin.PUT("/settings/tmdb/proxy", handlers.Admin.UpdateTMDbProxy)
		admin.DELETE("/settings/tmdb/proxy", handlers.Admin.ClearTMDbProxy)
		admin.POST("/settings/tmdb/proxy/test", handlers.Admin.TestTMDbProxy)

		// 系统全局设置
		admin.GET("/settings/system", handlers.Admin.GetSystemSettings)
		admin.PUT("/settings/system", handlers.Admin.UpdateSystemSettings)

		// 可观测性：pprof 运行时开关（无需重启）
		admin.PUT("/settings/observability/pprof", handlers.Admin.SetPprofEnabled)

		// STRM 远程流全局配置
		admin.GET("/strm/config", handlers.Admin.GetSTRMConfig)
		admin.PUT("/strm/config", handlers.Admin.UpdateSTRMConfig)

		// 系统日志
		admin.GET("/system-logs", handlers.SystemLog.ListSystemLogs)
		admin.GET("/system-logs/stats", handlers.SystemLog.GetSystemLogStats)
		admin.GET("/system-logs/export", handlers.SystemLog.ExportSystemLogs)
		admin.POST("/system-logs/clean", handlers.SystemLog.CleanSystemLogs)

		// 批量操作
		admin.POST("/batch/scan", handlers.Admin.BatchScan)
		admin.POST("/batch/scrape", handlers.Admin.BatchScrape)

		// 权限管理
		admin.GET("/permissions/:userId", handlers.Admin.GetUserPermission)
		admin.PUT("/permissions/:userId", handlers.Admin.UpdateUserPermission)

		// 内容分级
		admin.GET("/rating/:mediaId", handlers.Admin.GetContentRating)
		admin.PUT("/rating/:mediaId", handlers.Admin.SetContentRating)

		// 手动元数据匹配
		admin.GET("/metadata/search", handlers.Admin.SearchMetadata)
		admin.POST("/media/:mediaId/match", handlers.Admin.MatchMetadata)
		admin.POST("/media/:mediaId/unmatch", handlers.Admin.UnmatchMetadata)
		admin.PUT("/media/:mediaId/metadata", handlers.Admin.UpdateMediaMetadata)
		admin.DELETE("/media/:mediaId", handlers.Admin.DeleteMedia)

		// STRM 单条覆写（UA/Referer/Cookie/Headers，应急修复鉴权）
		admin.GET("/media/:mediaId/strm", handlers.Admin.GetMediaSTRM)
		admin.PUT("/media/:mediaId/strm", handlers.Admin.UpdateMediaSTRM)

		// 剧集合集管理
		admin.POST("/series/:seriesId/match", handlers.Admin.MatchSeriesMetadata)
		admin.POST("/series/:seriesId/unmatch", handlers.Admin.UnmatchSeriesMetadata)
		admin.POST("/series/:seriesId/scrape", handlers.Admin.ScrapeSeriesMetadata)
		admin.PUT("/series/:seriesId/metadata", handlers.Admin.UpdateSeriesMetadata)
		admin.DELETE("/series/:seriesId", handlers.Admin.DeleteSeries)

		// 剧集合并（多季自动合并为一个整体）
		admin.POST("/series/merge", handlers.Admin.MergeSeries)
		admin.POST("/series/auto-merge", handlers.Admin.AutoMergeSeries)
		admin.GET("/series/merge-candidates", handlers.Admin.MergeCandidates)

		// 图片管理
		admin.GET("/images/tmdb", handlers.Admin.SearchTMDbImages)
		admin.POST("/media/:mediaId/image/upload", handlers.Admin.UploadMediaImage)
		admin.POST("/media/:mediaId/image/url", handlers.Admin.SetMediaImageByURL)
		admin.POST("/media/:mediaId/image/tmdb", handlers.Admin.SetMediaImageFromTMDb)
		admin.POST("/series/:seriesId/image/upload", handlers.Admin.UploadSeriesImage)
		admin.POST("/series/:seriesId/image/url", handlers.Admin.SetSeriesImageByURL)
		admin.POST("/series/:seriesId/image/tmdb", handlers.Admin.SetSeriesImageFromTMDb)

		// 文件系统浏览
		admin.GET("/fs/browse", handlers.Admin.BrowseFS)

		// ==================== V2.1: WebDAV 存储管理 ====================
		admin.GET("/storage/webdav", handlers.Storage.GetWebDAVConfig)
		admin.PUT("/storage/webdav", handlers.Storage.UpdateWebDAVConfig)
		admin.POST("/storage/webdav/test", handlers.Storage.TestWebDAVConnection)
		admin.GET("/storage/webdav/status", handlers.Storage.GetWebDAVStatus)
		admin.GET("/storage/browse", handlers.Storage.BrowseRemoteDir)

		// ==================== V2.3: Alist 聚合网盘管理 ====================
		admin.GET("/storage/alist", handlers.Storage.GetAlistConfig)
		admin.PUT("/storage/alist", handlers.Storage.UpdateAlistConfig)
		admin.POST("/storage/alist/test", handlers.Storage.TestAlistConnection)
		admin.GET("/storage/alist/status", handlers.Storage.GetAlistStatus)

		// ==================== V2.3: S3 兼容对象存储管理 ====================
		admin.GET("/storage/s3", handlers.Storage.GetS3Config)
		admin.PUT("/storage/s3", handlers.Storage.UpdateS3Config)
		admin.POST("/storage/s3/test", handlers.Storage.TestS3Connection)
		admin.GET("/storage/s3/status", handlers.Storage.GetS3Status)

		// 一键清空数据（保留影视文件）
		admin.POST("/system/clear-data", handlers.Admin.ClearAllData)

		// Bangumi 数据源
		admin.GET("/metadata/bangumi/search", handlers.Admin.SearchBangumi)
		admin.GET("/metadata/bangumi/subject/:subjectId", handlers.Admin.GetBangumiSubject)
		admin.POST("/media/:mediaId/match/bangumi", handlers.Admin.MatchMediaBangumi)
		admin.POST("/series/:seriesId/match/bangumi", handlers.Admin.MatchSeriesBangumi)
		admin.GET("/settings/bangumi", handlers.Admin.GetBangumiConfig)
		admin.PUT("/settings/bangumi", handlers.Admin.UpdateBangumiConfig)
		admin.DELETE("/settings/bangumi", handlers.Admin.ClearBangumiConfig)

		// 豆瓣数据源
		admin.GET("/metadata/douban/search", handlers.Admin.SearchDouban)
		admin.POST("/media/:mediaId/match/douban", handlers.Admin.MatchMediaDouban)
		admin.POST("/series/:seriesId/match/douban", handlers.Admin.MatchSeriesDouban)
		// 豆瓣 Cookie 配置
		admin.GET("/settings/douban", handlers.Admin.GetDoubanConfig)
		admin.PUT("/settings/douban", handlers.Admin.UpdateDoubanConfig)
		admin.DELETE("/settings/douban", handlers.Admin.ClearDoubanConfig)
		admin.POST("/settings/douban/validate", handlers.Admin.ValidateDoubanConfig)
		// 豆瓣 Cookie 懒人版一键导入：生成 token / 查询 token 状态（均需管理员登录）
		admin.POST("/settings/douban/import-token", handlers.Admin.CreateDoubanImportToken)
		admin.GET("/settings/douban/import-token", handlers.Admin.GetDoubanImportTokenStatus)

		// TheTVDB 数据源
		admin.GET("/metadata/thetvdb/search", handlers.Admin.SearchTheTVDB)
		admin.POST("/series/:seriesId/match/thetvdb", handlers.Admin.MatchSeriesTheTVDB)

		// AI 管理
		admin.GET("/ai/status", handlers.AI.GetAIStatus)
		admin.PUT("/ai/config", handlers.AI.UpdateAIConfig)
		admin.POST("/ai/auto-pilot", handlers.AI.EnableAutoPilot)
		admin.POST("/ai/test", handlers.AI.TestAIConnection)
		admin.POST("/ai/desensitize/test", handlers.AI.TestDesensitizeConnection)
		admin.DELETE("/ai/cache", handlers.AI.ClearAICache)
		admin.GET("/ai/cache", handlers.AI.GetAICacheStats)
		admin.GET("/ai/errors", handlers.AI.GetAIErrorLogs)
		admin.POST("/ai/test/search", handlers.AI.TestSmartSearch)
		admin.POST("/ai/test/recommend", handlers.AI.TestRecommendReason)
		// AI 模型选择 / 成本估算（懒人入库 & 配置面板使用）
		admin.GET("/ai/models", handlers.AICost.ListModels)
		admin.GET("/ai/cost/estimate", handlers.AICost.Estimate)
		admin.GET("/ai/cost/summary", handlers.AICost.Summary)

		// V7：AI 智能调度器 / 用量监控 / 故障转移
		admin.GET("/ai/router", handlers.AI.GetRouterSnapshot)
		admin.POST("/ai/router/switch", handlers.AI.ForceSwitchProvider)
		admin.POST("/ai/router/restore", handlers.AI.RestoreProvider)
		admin.GET("/ai/router/logs", handlers.AI.ListFailoverLogs)
		admin.GET("/ai/usage", handlers.AI.GetUsageBuckets)

		// V11：多供应商管理（列表模式）
		admin.GET("/ai/providers", handlers.AI.ListProviders)
		admin.POST("/ai/providers", handlers.AI.AddProvider)
		admin.PUT("/ai/providers/:id", handlers.AI.UpdateProvider)
		admin.DELETE("/ai/providers/:id", handlers.AI.DeleteProvider)
		admin.POST("/ai/set-active", handlers.AI.SetActive)
		admin.POST("/ai/providers/fetch-models", handlers.AI.FetchModels)

		// 用户观影统计（管理员）
		admin.GET("/stats/:userId", handlers.Stats.GetUserStatsAdmin)

		// ==================== 智能扫描重命名 ====================
		// 默认 dry-run；落盘需 confirm=true。完整 plan + journal，可回滚。
		admin.POST("/smart-rename/scan", handlers.SmartRename.Scan)
		admin.POST("/smart-rename/execute", handlers.SmartRename.Execute)
		admin.POST("/smart-rename/rollback/:planId", handlers.SmartRename.Rollback)
		admin.POST("/smart-rename/cancel/:planId", handlers.SmartRename.Cancel)
		admin.GET("/smart-rename/plans", handlers.SmartRename.ListPlans)
		admin.GET("/smart-rename/plans/:planId", handlers.SmartRename.GetPlan)
		admin.DELETE("/smart-rename/plans/:planId", handlers.SmartRename.DeletePlan)
		admin.PUT("/smart-rename/items/:itemId", handlers.SmartRename.UpdateItem)

		// ==================== 扫描后处理：虚拟归类与命名映射（仅 DB 层） ====================
		// 影视库扫描入库后自动执行：AI 智能识别 + 虚拟归类 + Jellyfin/Emby 风格命名映射。
		// 安全约束：全部接口仅写入 media_classifications 表，绝不修改任何磁盘文件。
		admin.GET("/scan-classify", handlers.ScanPostProcess.List)
		admin.GET("/scan-classify/stats", handlers.ScanPostProcess.Stats)
		admin.GET("/scan-classify/:mediaId", handlers.ScanPostProcess.Get)
		admin.POST("/scan-classify/reprocess", handlers.ScanPostProcess.Reprocess)
		admin.POST("/scan-classify/cancel", handlers.ScanPostProcess.Cancel)
		admin.POST("/scan-classify/correct", handlers.ScanPostProcess.Correct)
		admin.DELETE("/scan-classify", handlers.ScanPostProcess.Clear)

		// ==================== 懒人入库（一键入库） ====================
		// 用户只给 source_path，系统自动完成：扫描 → AI 分类 → 命名 → 落盘 → 建库 → 扫描。
		// 默认 hardlink 优先（同卷瞬时、跨卷自动 copy）；不删除源文件；目标已存在则跳过。
		admin.POST("/ingest/submit", handlers.LazyIngest.Submit)
		admin.GET("/ingest/jobs", handlers.LazyIngest.ListJobs)
		admin.GET("/ingest/jobs/:id", handlers.LazyIngest.GetJob)
		admin.GET("/ingest/jobs/:id/items", handlers.LazyIngest.GetJobItems)
		admin.POST("/ingest/jobs/:id/cancel", handlers.LazyIngest.CancelJob)
		admin.POST("/ingest/jobs/:id/rollback", handlers.LazyIngest.RollbackJob)

		// ==================== 番号刮削管理 ====================
		admin.GET("/adult-scraper/config", handlers.AdultScraper.GetConfig)
		admin.PUT("/adult-scraper/config", handlers.AdultScraper.UpdateConfig)
		admin.POST("/adult-scraper/scrape", handlers.AdultScraper.ScrapeByCode)
		admin.GET("/adult-scraper/browser/status", handlers.AdultScraper.BrowserMediaStatus)
		admin.POST("/adult-scraper/browser/import", handlers.AdultScraper.ImportBrowserMetadata)
		admin.GET("/adult-scraper/parse", handlers.AdultScraper.ParseCode)
		admin.GET("/adult-scraper/python-health", handlers.AdultScraper.PythonServiceHealth)

		// P2：聚合刮削 / 多源测试 / 映射表管理 / 扩展配置
		admin.POST("/adult-scraper/aggregate", handlers.AdultScraper.ScrapeAggregated)
		admin.GET("/adult-scraper/test-sources", handlers.AdultScraper.TestAllSources)
		admin.GET("/adult-scraper/mappings", handlers.AdultScraper.GetMappings)
		admin.POST("/adult-scraper/mappings", handlers.AdultScraper.AddMappings)
		admin.POST("/adult-scraper/normalize-test", handlers.AdultScraper.TestNormalize)
		admin.PUT("/adult-scraper/config-ext", handlers.AdultScraper.UpdateConfigExtended)

		// P3~P5：批量刮削 / 镜像管理 / 缓存 / 调度 / 报表
		admin.GET("/adult-scraper/lazy/status", handlers.AdultScraper.GetLazyStatus)
		admin.POST("/adult-scraper/lazy/start", handlers.AdultScraper.StartLazyScrape)
		admin.POST("/adult-scraper/lazy/retry-failed", handlers.AdultScraper.RetryLazyFailed)
		admin.POST("/adult-scraper/batch/start", handlers.AdultScraper.StartBatch)
		admin.POST("/adult-scraper/batch/:id/pause", handlers.AdultScraper.PauseBatch)
		admin.POST("/adult-scraper/batch/:id/resume", handlers.AdultScraper.ResumeBatch)
		admin.POST("/adult-scraper/batch/:id/cancel", handlers.AdultScraper.CancelBatch)
		admin.GET("/adult-scraper/batch/:id", handlers.AdultScraper.GetBatchStatus)
		admin.GET("/adult-scraper/batch", handlers.AdultScraper.ListBatchTasks)

		admin.GET("/adult-scraper/mirrors", handlers.AdultScraper.ListMirrors)
		admin.POST("/adult-scraper/mirrors/health-check", handlers.AdultScraper.HealthCheckMirrors)
		admin.POST("/adult-scraper/mirrors/:source", handlers.AdultScraper.SetMirrors)

		admin.GET("/adult-scraper/cache", handlers.AdultScraper.GetCacheStats)
		admin.DELETE("/adult-scraper/cache", handlers.AdultScraper.ClearCache)
		admin.DELETE("/adult-scraper/cache/:code", handlers.AdultScraper.InvalidateCache)

		admin.GET("/adult-scraper/scheduler", handlers.AdultScraper.GetSchedulerConfig)
		admin.PUT("/adult-scraper/scheduler", handlers.AdultScraper.UpdateSchedulerConfig)
		admin.POST("/adult-scraper/scheduler/run", handlers.AdultScraper.TriggerScheduler)

		admin.GET("/adult-scraper/report", handlers.AdultScraper.GetReport)
		admin.GET("/adult-scraper/failed-items", handlers.AdultScraper.GetFailedItems)
		admin.POST("/adult-scraper/retry-failed", handlers.AdultScraper.RetryFailed)

		// 文件夹扫描 + 自定义文件夹批量刮削（参考 mdcx 项目）
		admin.GET("/adult-scraper/folder/scan", handlers.AdultScraper.ScanFolder)
		admin.POST("/adult-scraper/folder/batch/start", handlers.AdultScraper.StartFolderBatch)
		admin.GET("/adult-scraper/folder/batch", handlers.AdultScraper.ListFolderBatch)
		admin.GET("/adult-scraper/folder/batch/:id", handlers.AdultScraper.GetFolderBatch)
		admin.POST("/adult-scraper/folder/batch/:id/cancel", handlers.AdultScraper.CancelFolderBatch)

		// Cookie 连通性测试
		admin.GET("/adult-scraper/cookie/test", handlers.AdultScraper.TestCookie)

		// 影视文件管理
		admin.GET("/files", handlers.FileManager.ListFiles)
		admin.GET("/files/folders", handlers.FileManager.GetFolderTree)
		admin.GET("/files/by-folder", handlers.FileManager.ListFilesByFolder)
		admin.POST("/files/folders/create", handlers.FileManager.CreateFolder)
		admin.POST("/files/folders/rename", handlers.FileManager.RenameFolder)
		admin.POST("/files/folders/delete", handlers.FileManager.DeleteFolder)
		admin.GET("/files/:id", handlers.FileManager.GetFileDetail)
		admin.POST("/files/import", handlers.FileManager.ImportFile)
		admin.PUT("/files/:id", handlers.FileManager.UpdateFile)
		admin.DELETE("/files/:id", handlers.FileManager.DeleteFile)
		admin.POST("/files/batch/delete", handlers.FileManager.BatchDeleteFiles)
		admin.POST("/files/:id/scrape", handlers.FileManager.ScrapeFile)
		admin.POST("/files/batch/scrape", handlers.FileManager.BatchScrapeFiles)
		admin.POST("/files/rename/preview", handlers.FileManager.PreviewRename)
		admin.POST("/files/rename/execute", handlers.FileManager.ExecuteRename)
		admin.POST("/files/rename/ai", handlers.FileManager.AIGenerateRenames)
		admin.GET("/files/rename/templates", handlers.FileManager.GetRenameTemplates)
		admin.GET("/files/stats", handlers.FileManager.GetStats)
		admin.GET("/files/logs", handlers.FileManager.GetOperationLogs)

		// AI助手
		admin.POST("/assistant/chat", handlers.AIAssistant.Chat)
		admin.POST("/assistant/execute", handlers.AIAssistant.ExecuteAction)
		admin.POST("/assistant/undo/:opId", handlers.AIAssistant.UndoOperation)
		admin.GET("/assistant/session/:sessionId", handlers.AIAssistant.GetSession)
		admin.DELETE("/assistant/session/:sessionId", handlers.AIAssistant.DeleteSession)
		admin.GET("/assistant/history", handlers.AIAssistant.GetOperationHistory)
		admin.GET("/assistant/misclassification", handlers.AIAssistant.AnalyzeMisclassification)
		admin.POST("/assistant/reclassify", handlers.AIAssistant.ReclassifyFiles)

		// 智能通知系统
		admin.GET("/notification/config", handlers.Notification.GetConfig)
		admin.PUT("/notification/config", handlers.Notification.UpdateConfig)
		admin.POST("/notification/test", handlers.Notification.TestNotification)

		// 批量元数据编辑
		admin.POST("/batch/metadata/media", handlers.BatchMetadata.BatchUpdateMedia)
		admin.POST("/batch/metadata/series", handlers.BatchMetadata.BatchUpdateSeries)

		// 媒体库导入/导出
		admin.POST("/import/test", handlers.BatchMetadata.TestImportConnection)
		admin.POST("/import/libraries", handlers.BatchMetadata.FetchImportLibraries)
		admin.POST("/import/external", handlers.BatchMetadata.ImportFromExternal)
		admin.GET("/export/library", handlers.BatchMetadata.ExportLibrary)
		admin.POST("/import/data", handlers.BatchMetadata.ImportFromExportData)

		// 「添加视频」上传落点（本地推导，不访问平台 API）
		admin.GET("/import/targets", handlers.ImportTarget.List)
		// 按位置幂等建库（零库冷启动：上传完成后自动建 mixed 库再扫描）
		admin.POST("/import/ensure-library", handlers.ImportTarget.EnsureLibrary)

		// ==================== EMBY 格式兼容导入 ====================
		admin.GET("/emby/detect", handlers.EmbyCompat.DetectEmbyFormat)
		admin.POST("/emby/import", handlers.EmbyCompat.ImportEmbyLibrary)
		admin.GET("/emby/info", handlers.EmbyCompat.GetEmbyCompatInfo)
		admin.GET("/emby/nfo/:mediaId", handlers.EmbyCompat.GenerateEmbyNFO)

		// ==================== V2: 多用户配置文件 ====================
		admin.GET("/profiles", handlers.UserProfile.ListProfiles)
		admin.POST("/profiles", handlers.UserProfile.CreateProfile)
		admin.GET("/profiles/:id", handlers.UserProfile.GetProfile)
		admin.PUT("/profiles/:id", handlers.UserProfile.UpdateProfile)
		admin.DELETE("/profiles/:id", handlers.UserProfile.DeleteProfile)
		admin.POST("/profiles/:id/switch", handlers.UserProfile.SwitchProfile)
		admin.GET("/profiles/:id/watch-logs", handlers.UserProfile.GetWatchLogs)
		admin.GET("/profiles/:id/usage", handlers.UserProfile.GetDailyUsage)
		admin.GET("/profiles/:id/stats", handlers.UserProfile.GetProfileStats)

		// ==================== V2: 离线下载 ====================
		admin.POST("/downloads", handlers.OfflineDownload.CreateDownload)
		admin.POST("/downloads/batch", handlers.OfflineDownload.BatchDownload)
		admin.GET("/downloads", handlers.OfflineDownload.ListDownloads)
		admin.GET("/downloads/queue", handlers.OfflineDownload.GetQueueInfo)
		admin.POST("/downloads/:id/cancel", handlers.OfflineDownload.CancelDownload)
		admin.POST("/downloads/:id/pause", handlers.OfflineDownload.PauseDownload)
		admin.POST("/downloads/:id/resume", handlers.OfflineDownload.ResumeDownload)
		admin.DELETE("/downloads/:id", handlers.OfflineDownload.DeleteDownload)

		// ==================== V2: ABR 自适应码率 ====================
		admin.GET("/abr/status", handlers.ABR.GetStatus)
		admin.GET("/abr/gpu", handlers.ABR.GetGPUInfo)
		admin.DELETE("/abr/cache", handlers.ABR.CleanCache)

		// ==================== V2: 插件系统 ====================
		admin.GET("/plugins", handlers.Plugin.ListPlugins)
		admin.GET("/plugins/:id", handlers.Plugin.GetPlugin)
		admin.POST("/plugins/:id/enable", handlers.Plugin.EnablePlugin)
		admin.POST("/plugins/:id/disable", handlers.Plugin.DisablePlugin)
		admin.DELETE("/plugins/:id", handlers.Plugin.UninstallPlugin)
		admin.PUT("/plugins/:id/config", handlers.Plugin.UpdatePluginConfig)
		admin.POST("/plugins/scan", handlers.Plugin.ScanPlugins)

		// ==================== V2: 音乐库管理 ====================
		admin.POST("/music/scan", handlers.Music.ScanLibrary)

		// ==================== V2: 图片库管理 ====================
		admin.POST("/photos/scan", handlers.Photo.ScanLibrary)

		// ==================== V2: 多服务器联邦架构 ====================
		admin.GET("/federation/nodes", handlers.Federation.ListNodes)
		admin.POST("/federation/nodes", handlers.Federation.RegisterNode)
		admin.DELETE("/federation/nodes/:id", handlers.Federation.RemoveNode)
		admin.POST("/federation/nodes/:id/sync", handlers.Federation.SyncNode)
		admin.GET("/federation/stats", handlers.Federation.GetStats)
		admin.GET("/federation/sync-tasks", handlers.Federation.GetSyncTasks)

		// ==================== P1: 批量移动媒体 ====================
		admin.POST("/media/batch-move", handlers.Library.BatchMoveMedia)

		// ==================== 重复媒体检测 ====================
		admin.GET("/duplicates", handlers.Library.DetectAllDuplicates)
		admin.GET("/libraries/:id/duplicates", handlers.Library.DetectDuplicates)
		admin.POST("/libraries/:id/mark-duplicates", handlers.Library.MarkDuplicates)

		// ==================== V5: Pulse 数据中心（管理员） ====================
		admin.GET("/pulse/dashboard", handlers.Pulse.GetDashboard)
		admin.GET("/pulse/dashboard/trends", handlers.Pulse.GetPlayTrends)
		admin.GET("/pulse/dashboard/top-content", handlers.Pulse.GetTopContent)
		admin.GET("/pulse/dashboard/top-users", handlers.Pulse.GetTopUsers)
		admin.GET("/pulse/dashboard/recent", handlers.Pulse.GetRecentPlays)
		admin.GET("/pulse/analytics", handlers.Pulse.GetAnalytics)
		admin.GET("/pulse/analytics/hourly", handlers.Pulse.GetHourlyDistribution)
		admin.GET("/pulse/analytics/libraries", handlers.Pulse.GetLibraryStats)
		admin.GET("/pulse/analytics/growth", handlers.Pulse.GetMediaGrowth)

		// ==================== 视频预处理管理 ====================
		admin.POST("/preprocess/submit", handlers.Preprocess.SubmitMedia)
		admin.POST("/preprocess/batch", handlers.Preprocess.BatchSubmit)
		admin.POST("/preprocess/library/:id", handlers.Preprocess.SubmitLibrary)
		admin.GET("/preprocess/tasks", handlers.Preprocess.ListTasks)
		admin.GET("/preprocess/tasks/:id", handlers.Preprocess.GetTask)
		admin.POST("/preprocess/tasks/:id/pause", handlers.Preprocess.PauseTask)
		admin.POST("/preprocess/tasks/:id/resume", handlers.Preprocess.ResumeTask)
		admin.POST("/preprocess/tasks/:id/cancel", handlers.Preprocess.CancelTask)
		admin.POST("/preprocess/tasks/:id/retry", handlers.Preprocess.RetryTask)
		admin.DELETE("/preprocess/tasks/:id", handlers.Preprocess.DeleteTask)
		admin.GET("/preprocess/statistics", handlers.Preprocess.GetStatistics)
		admin.GET("/preprocess/system-load", handlers.Preprocess.GetSystemLoad)
		admin.POST("/preprocess/tasks/batch-delete", handlers.Preprocess.BatchDeleteTasks)
		admin.POST("/preprocess/tasks/batch-cancel", handlers.Preprocess.BatchCancelTasks)
		admin.POST("/preprocess/tasks/batch-retry", handlers.Preprocess.BatchRetryTasks)
		admin.DELETE("/preprocess/cache/:id", handlers.Preprocess.CleanCache)
		// 预处理产物磁盘占用统计 & 一键清理孤儿目录
		admin.GET("/preprocess/storage-usage", handlers.Preprocess.GetStorageUsage)
		admin.POST("/preprocess/clean-orphan", handlers.Preprocess.CleanOrphanCache)
		// cache/ 整盘分类占用统计（preprocess + transcode + thumbnails + ...）
		admin.GET("/cache/usage", handlers.Preprocess.GetCacheUsage)
		// 分类清理：手动清单个分类 / 一键清所有可清分类
		admin.POST("/cache/clean", handlers.Preprocess.CleanCacheCategory)
		admin.POST("/cache/clean-all", handlers.Preprocess.CleanAllCache)
		// 自定义筛选预处理：先预览，再批量提交
		admin.POST("/preprocess/filter-preview", handlers.Preprocess.PreviewByFilter)
		admin.POST("/preprocess/submit-by-filter", handlers.Preprocess.SubmitByFilter)
		// 候选影视列表（供用户手动勾选预处理）
		admin.GET("/preprocess/candidates", handlers.Preprocess.ListCandidateMedia)

		// ==================== 视频分析（场景检测与结构化）====================
		admin.POST("/video-analysis/tasks", handlers.VideoAnalysis.SubmitMedia)
		admin.POST("/video-analysis/tasks/batch", handlers.VideoAnalysis.BatchSubmit)
		admin.GET("/video-analysis/tasks", handlers.VideoAnalysis.ListTasks)
		admin.GET("/video-analysis/tasks/latest", handlers.VideoAnalysis.GetLatestTaskByMedia)
		admin.GET("/video-analysis/tasks/:id", handlers.VideoAnalysis.GetTask)
		admin.POST("/video-analysis/tasks/:id/retry", handlers.VideoAnalysis.RetryTask)
		admin.DELETE("/video-analysis/tasks/:id", handlers.VideoAnalysis.DeleteTask)
		admin.GET("/video-analysis/statistics", handlers.VideoAnalysis.Statistics)
		admin.GET("/video-analysis/statistics/detailed", handlers.VideoAnalysis.DetailedStatistics)
		admin.GET("/video-analysis/config", handlers.VideoAnalysis.GetConfig)
		admin.GET("/video-analysis/health", handlers.VideoAnalysis.GetHealth)
		admin.GET("/video-analysis/settings", handlers.VideoAnalysis.GetSettings)
		admin.PUT("/video-analysis/settings", handlers.VideoAnalysis.UpdateSettings)
		admin.GET("/video-analysis/available-nodes", handlers.VideoAnalysis.AvailableNodes)
		// 远程算力（V-Scheduler /tasks）：配置、连通性测试
		admin.GET("/video-analysis/compute-scheduler", handlers.VideoAnalysis.GetComputeSchedulerSettings)
		admin.PUT("/video-analysis/compute-scheduler", handlers.VideoAnalysis.UpdateComputeSchedulerSettings)
		admin.POST("/video-analysis/compute-scheduler/workers/:id/start", handlers.VideoAnalysis.StartComputeWorker)
		admin.POST("/video-analysis/compute-scheduler/workers/:id/stop", handlers.VideoAnalysis.StopComputeWorker)
		// 节点管理面板：节点/部署清单、部署、检查、删除
		admin.GET("/video-analysis/compute-scheduler/nodes", handlers.VideoAnalysis.ComputeNodes)
		admin.POST("/video-analysis/compute-scheduler/nodes/deploy", handlers.VideoAnalysis.DeployComputeWorker)
		admin.POST("/video-analysis/compute-scheduler/nodes/:id/check", handlers.VideoAnalysis.CheckComputeWorker)
		admin.DELETE("/video-analysis/compute-scheduler/nodes/:id", handlers.VideoAnalysis.DeleteComputeWorker)
		admin.POST("/video-analysis/cleanup", handlers.VideoAnalysis.Cleanup)
		admin.GET("/video-analysis/scenes/search", handlers.VideoAnalysis.SearchScenes)
		admin.GET("/video-analysis/tasks/:id/scenes", handlers.VideoAnalysis.ListScenesByTask)
		admin.GET("/video-analysis/tasks/:id/workflow", handlers.VideoAnalysis.GetWorkflow)
		admin.POST("/video-analysis/tasks/:id/run-stage", handlers.VideoAnalysis.RunStage)
		admin.POST("/video-analysis/tasks/:id/run-all", handlers.VideoAnalysis.RunAll)
		admin.POST("/video-analysis/tasks/:id/run-missing", handlers.VideoAnalysis.RunMissing)
		// 触发 Model Hub 下载缺失模型（管理员：占用共享存储与带宽）
		admin.POST("/video-analysis/models/pull", handlers.VideoAnalysis.PullModelHubModel)

		// ==================== 字幕预处理管理 ====================
		admin.POST("/subtitle-preprocess/submit", handlers.SubtitlePreprocess.SubmitMedia)
		admin.POST("/subtitle-preprocess/batch", handlers.SubtitlePreprocess.BatchSubmit)
		admin.POST("/subtitle-preprocess/library/:id", handlers.SubtitlePreprocess.SubmitLibrary)
		admin.GET("/subtitle-preprocess/tasks", handlers.SubtitlePreprocess.ListTasks)
		admin.GET("/subtitle-preprocess/tasks/:id", handlers.SubtitlePreprocess.GetTask)
		admin.POST("/subtitle-preprocess/tasks/:id/cancel", handlers.SubtitlePreprocess.CancelTask)
		admin.POST("/subtitle-preprocess/tasks/:id/retry", handlers.SubtitlePreprocess.RetryTask)
		admin.DELETE("/subtitle-preprocess/tasks/:id", handlers.SubtitlePreprocess.DeleteTask)
		admin.GET("/subtitle-preprocess/statistics", handlers.SubtitlePreprocess.GetStatistics)
		admin.POST("/subtitle-preprocess/tasks/batch-delete", handlers.SubtitlePreprocess.BatchDeleteTasks)
		admin.POST("/subtitle-preprocess/tasks/batch-cancel", handlers.SubtitlePreprocess.BatchCancelTasks)
		admin.POST("/subtitle-preprocess/tasks/batch-retry", handlers.SubtitlePreprocess.BatchRetryTasks)
		admin.POST("/subtitle-preprocess/retry-all-failed", handlers.SubtitlePreprocess.RetryAllFailed)
		admin.DELETE("/subtitle-preprocess/tasks/by-status/:status", handlers.SubtitlePreprocess.DeleteByStatus)
		admin.GET("/subtitle-preprocess/asr-health", handlers.SubtitlePreprocess.CheckASRHealth)

		// ==================== 电影系列合集管理 ====================
		admin.POST("/collections", handlers.Collection.CreateCollection)
		admin.POST("/collections/auto-match", handlers.Collection.AutoMatch)             // auto-match 必须在 :id 之前注册
		admin.POST("/collections/rematch", handlers.Collection.Rematch)                  // 重新匹配（清除自动匹配后重跑）
		admin.POST("/collections/merge-duplicates", handlers.Collection.MergeDuplicates) // 合并同名重复合集
		admin.POST("/collections/cleanup-empty", handlers.Collection.CleanupEmpty)       // 清理空壳合集
		admin.GET("/collections/duplicate-stats", handlers.Collection.DuplicateStats)    // 重复合集统计
		admin.PUT("/collections/:id", handlers.Collection.UpdateCollection)
		admin.DELETE("/collections/:id", handlers.Collection.DeleteCollection)
		admin.POST("/collections/:id/media", handlers.Collection.AddMedia)
		admin.DELETE("/collections/:id/media/:mediaId", handlers.Collection.RemoveMedia)

	}

	// ==================== V2: 联邦 API（供其他节点调用） ====================
	federation := r.Group("/api/federation")
	{
		federation.GET("/health", handlers.Federation.Health)
		federation.GET("/media", handlers.Federation.MediaList)
	}

	// ==================== Emby / Infuse 兼容层 ====================
	// 独立挂载到 /emby/* 与根路径的 Emby 标准路径（/System /Users /Items /Videos 等）。
	// 复用现有的 AuthService / StreamService / Repositories，不做侵入式改动。
	embyHandler := embyh.NewHandler(cfg, sugar, services.Auth, services.Stream, services.Transcode, repos)
	embyh.RegisterRoutes(r, embyHandler, cfg.Secrets.JWTSecret)
	sugar.Info("Emby 兼容层已启用：/emby/* 与根路径 Emby 端点（供 Infuse 等客户端使用）")

	// 预热 Emby ID 映射（启动时注册所有 Library/Media/Series 的 ID 映射）
	// 避免客户端拿旧缓存 ID 请求时 resolve 失败
	go safego.Run(func() {
		sugar.Info("开始预热 Emby ID 映射...")
		libraries, err := repos.Library.List()
		if err != nil {
			sugar.Warnf("预热 Emby Library ID 失败: %v", err)
		}
		// 使用分页查询获取所有 Media（每页 1000 条）
		var allMedia []model.Media
		page := 1
		for {
			media, _, err := repos.Media.List(page, 1000, "")
			if err != nil {
				sugar.Warnf("预热 Emby Media ID 失败: %v", err)
				break
			}
			if len(media) == 0 {
				break
			}
			allMedia = append(allMedia, media...)
			page++
		}
		// 使用分页查询获取所有 Series（如果有的话）
		// Series 暂时跳过，因为没有通用的 List 方法

		libIDs := make([]string, len(libraries))
		for i, lib := range libraries {
			libIDs[i] = lib.ID
		}
		mediaIDs := make([]string, len(allMedia))
		for i, m := range allMedia {
			mediaIDs[i] = m.ID
		}

		embyHandler.IDMapper().WarmupAll(libIDs, mediaIDs, nil)
		sugar.Infof("Emby ID 映射预热完成: Library=%d, Media=%d",
			len(libIDs), len(mediaIDs))
	})

	// ==================== UDP 7359 服务器自动发现 ====================
	// 让同网段的移动端 Emby/Jellyfin 客户端在"添加服务器"时自动发现本机，
	// 省去用户手动输入 IP 的步骤。启动失败不影响主服务（常见于端口被占或防火墙）。
	var discovery *embyh.DiscoveryService
	if cfg.Emby.EnableAutoDiscovery {
		discovery = embyh.NewDiscoveryService(
			cfg.Emby.AutoDiscoveryPort,
			embyHandler.ServerID(),
			cfg.Emby.ServerName,
			cfg.App.Port,
			sugar,
		)
		if err := discovery.Start(); err != nil {
			sugar.Warnf("Emby 自动发现启动失败（可忽略）: %v", err)
			discovery = nil
		}
	}

	// ==================== mDNS 服务发现广播 ====================
	// 让安卓 NowenVideo 客户端通过 mDNS/DNS-SD 自动发现本机服务器，
	// 服务类型: _nowen-video._tcp，TXT 记录携带版本号和服务器名称。
	mdnsService := service.NewMdnsService(cfg.Emby.ServerName, cfg.App.Port, "0.1.0", sugar)
	if err := mdnsService.Start(); err != nil {
		sugar.Warnf("mDNS 服务发现启动失败（可忽略）: %v", err)
	}

	// 静态文件（前端构建产物）。VOS 子路径前缀由 VITE_BASE 在构建期写入，
	// 后端只负责静态文件；子路径剥离开关见下方 http.Server 中间件。
	r.Static("/assets", cfg.App.WebDir+"/assets")

	webDir := cfg.App.WebDir
	indexPath := filepath.Join(webDir, "index.html")
	// 启动时校验：dist 缺失直接 fatal，避免部署缺前端时静默空页
	if _, err := os.Stat(indexPath); err != nil {
		sugar.Fatalf("读取 index.html 失败: %s", indexPath)
	}

	// SPA 兜底：非 /api/ 的未知路径，先按 webDir 内真实文件返回
	// （深层路由下相对引用的 favicon/manifest 等，如 /play/vite.svg），
	// 再回退到前端入口；/api/ 与不存在的静态资源返回 404，
	// 避免浏览器把 HTML 当模块加载触发 MIME 报错（如 dist 重建后旧哈希失效）。
	r.NoRoute(func(c *gin.Context) {
		if strings.HasPrefix(c.Request.URL.Path, "/api/") {
			c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
			return
		}
		rel := strings.TrimPrefix(path.Clean(c.Request.URL.Path), "/")
		if rel != "" && rel != "." {
			filePath := filepath.Join(webDir, filepath.FromSlash(rel))
			if fi, err := os.Stat(filePath); err == nil && fi.Mode().IsRegular() {
				c.File(filePath)
				return
			}
			if filepath.Ext(rel) != "" {
				c.String(http.StatusNotFound, "not found")
				return
			}
		}
		// index.html 不缓存：dist 重建后浏览器立即拿到新哈希引用
		c.Header("Cache-Control", "no-cache")
		c.File(indexPath)
	})

	addr := fmt.Sprintf(":%d", cfg.App.Port)
	sugar.Infof("nowen-video 启动于 %s", addr)

	// ── 子路径剥离（仅接入子路径时生效）──
	// gin 的路由匹配发生在全局中间件之前，因此中间件改写路径无效；
	// 这里在 http.Server 层先剥掉 basePath 前缀，再交给 gin，保证
	// /app/<app-id>/api/... 与 /app/<app-id>/assets/... 能命中真实路由。
	// 独立部署（webBasePath 为空）时 handler 即为 gin 引擎，零开销。
	var handler http.Handler = r
	if webBasePath != "" {
		base := webBasePath
		handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			p := req.URL.Path
			if p == base {
				req.URL.Path = "/"
			} else if strings.HasPrefix(p, base+"/") {
				req.URL.Path = strings.TrimPrefix(p, base)
			}
			r.ServeHTTP(w, req)
		})
	}

	// 使用 http.Server 实现优雅关闭
	srv := &http.Server{
		Addr:    addr,
		Handler: handler,
	}

	// pprof 启动默认值走 config/env；运行期经 admin 端点切换
	observability.SetPprofEnabled(cfg.Observability.PprofEnabled)

	// 在 goroutine 中启动服务器
	go safego.Run(func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			sugar.Fatalf("服务器启动失败: %v", err)
		}
	})

	// 内部可观测性服务器：/metrics + /debug/pprof（独立端口，默认仅绑定 localhost）
	obsSrv := observability.New(cfg.Observability.MetricsAddr)
	go safego.Run(func() {
		// 启动失败不中止主服务，仅记录
		sugar.Infof("内部可观测性服务器启动中: http://%s/metrics (pprof: %v)", cfg.Observability.MetricsAddr, cfg.Observability.PprofEnabled)
		if err := obsSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			sugar.Warnf("内部可观测性服务器启动失败: %v", err)
		}
	})

	// 等待中断信号以优雅关闭服务器
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit
	sugar.Info("正在关闭服务器...")

	// 停止 UDP 服务发现
	if discovery != nil {
		discovery.Stop()
	}

	// 停止 mDNS 服务发现
	mdnsService.Stop()

	// 停止扫描后处理 worker（避免正在 AI 识别 / DB 写入时被中断造成数据不一致）
	if services != nil && services.ScanPostProcess != nil {
		services.ScanPostProcess.Stop()
	}
	if services != nil && services.VideoAnalysisWorker != nil {
		services.VideoAnalysisWorker.Stop()
	}

	// 停止 Python 番号刮削微服务子进程
	pythonLauncher.Stop()

	// 设置 30 秒超时用于优雅关闭
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := srv.Shutdown(ctx); err != nil {
		sugar.Fatalf("服务器强制关闭: %v", err)
	}

	// 内部可观测性服务器随主服务器一并优雅关闭
	obsCtx, obsCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer obsCancel()
	if err := obsSrv.Shutdown(obsCtx); err != nil {
		sugar.Warnf("内部可观测性服务器强制关闭: %v", err)
	}

	sugar.Info("服务器已优雅关闭")
}

func getLocalIPv4Addresses() []string {
	ips := make([]string, 0, 4)
	interfaces, err := net.Interfaces()
	if err != nil {
		return ips
	}
	for _, iface := range interfaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			var ip net.IP
			switch v := addr.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			if ip == nil || ip.IsLoopback() {
				continue
			}
			ipv4 := ip.To4()
			if ipv4 == nil {
				continue
			}
			ips = append(ips, ipv4.String())
		}
	}
	return ips
}
