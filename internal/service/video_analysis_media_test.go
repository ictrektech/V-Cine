package service

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/nowen-video/nowen-video/internal/config"
)

// 零配置：配置里是网桥地址时，沿用它的端口，主机换成本机出口 IP。
func TestPlanMediaBase(t *testing.T) {
	remote := []string{"http://10.144.144.192:48910"}
	localOnly := []string{"http://scene-detection:8910", "http://structure:8911"}

	cases := []struct {
		name    string
		base    string
		port    int
		cands   []string
		wantMan string
		wantPrt int
	}{
		{"local only keeps config", "http://nowen-video:8080", 0, localOnly, "http://nowen-video:8080", 0},
		{"bridge address auto-uses its port", "http://172.17.0.1:38086", 0, remote, "", 38086},
		{"explicit port wins", "http://172.17.0.1:38086", 9000, remote, "", 9000},
		{"loopback auto", "http://127.0.0.1:8080", 0, remote, "", 8080},
		{"compose name auto", "http://nowen-video:8080", 0, remote, "", 8080},
		{"lan address wins", "http://192.168.1.10:8080", 0, remote, "http://192.168.1.10:8080", 0},
		{"no port anywhere", "http://nowen-video", 0, remote, "", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan := PlanMediaBase(tc.base, tc.port, tc.cands)
			if plan.Manual != tc.wantMan || plan.Port != tc.wantPrt {
				t.Fatalf("plan = %+v, want manual=%q port=%d", plan, tc.wantMan, tc.wantPrt)
			}
		})
	}
}

func TestMediaSourceProblem(t *testing.T) {
	remote := []string{"http://10.144.144.192:48910"}
	localOnly := []string{"http://scene-detection:8910", "http://structure:8911"}

	if got := MediaSourceProblem("", 0, localOnly); got != "" {
		t.Fatalf("local-only setup must not complain, got %q", got)
	}
	if got := MediaSourceProblem("http://172.17.0.1:38086", 0, remote); got != "" {
		t.Fatalf("bridge address is auto-corrected, got %q", got)
	}
	if got := MediaSourceProblem("http://nowen-video", 0, remote); got == "" {
		t.Fatal("no usable port must be reported")
	}
}

func TestLocalIPFor(t *testing.T) {
	if ip := LocalIPFor("127.0.0.1"); ip == nil || !ip.IsLoopback() {
		t.Fatalf("loopback target should resolve to a loopback address, got %v", ip)
	}
	if ip := LocalIPFor(""); ip != nil {
		t.Fatalf("empty host must return nil, got %v", ip)
	}
}

func TestReplaceMediaHost(t *testing.T) {
	original := "http://nowen-video:8080/internal/video-analysis/source/abc%2F1?token=t1"
	want := "http://192.168.1.10:38086/internal/video-analysis/source/abc%2F1?token=t1"
	if got := replaceMediaHost(original, "192.168.1.10", 38086); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if got := replaceMediaHost(original, "192.168.1.10", 0); got != original {
		t.Fatalf("invalid port must keep the original URL, got %q", got)
	}
	if got := replaceMediaHost(original, "", 8080); got != original {
		t.Fatalf("empty IP must keep the original URL, got %q", got)
	}
}

// 自动模式：主机换成本机出口 IP；查不到出口 IP 时保留原地址。
func TestResolveMediaForNode(t *testing.T) {
	original := "http://nowen-video:8080/internal/video-analysis/source/x"

	if got := resolveMediaForNode(original, "not a url", MediaBasePlan{Port: 8080}); got != original {
		t.Fatalf("invalid target must keep the original URL, got %q", got)
	}
	if got := resolveMediaForNode(original, "http://10.0.0.1:8910", MediaBasePlan{Manual: "http://192.168.1.10:8080"}); got != original {
		t.Fatalf("manual plan must keep the original URL, got %q", got)
	}

	restore := localIPFor
	localIPFor = func(string) net.IP { return net.ParseIP("192.168.1.10") }
	defer func() { localIPFor = restore }()
	if got := resolveMediaForNode(original, "http://10.0.0.1:8910", MediaBasePlan{Port: 38086}); got != replaceMediaHost(original, "192.168.1.10", 38086) {
		t.Fatalf("auto plan rewrite = %q", got)
	}
}

// 观测到的对外主机优先于容器网卡地址：容器里本机出口 IP 常是 172/192.168 内网段。
func TestObservedHostWinsInAutoPlan(t *testing.T) {
	SetObservedMediaHost("10.144.144.5:38086")
	defer SetObservedMediaHost("127.0.0.1:1")

	remote := []string{"http://10.144.144.192:48910"}
	plan := PlanMediaBase("http://172.17.0.1:38086", 0, remote)
	if plan.Host != "10.144.144.5" || plan.Port != 38086 {
		t.Fatalf("plan = %+v", plan)
	}

	original := "http://nowen-video:8080/internal/video-analysis/source/x"
	got := resolveMediaForNode(original, "http://10.144.144.192:8910", plan)
	if got != "http://10.144.144.5:38086/internal/video-analysis/source/x" {
		t.Fatalf("media URL = %q", got)
	}
}

// 回环地址不作为对外地址；坏输入不覆盖上一次有效值。
func TestObservedMediaHostRejectsLoopback(t *testing.T) {
	SetObservedMediaHost("10.144.144.5:38086")
	SetObservedMediaHost("127.0.0.1:38086")
	if got := observedMediaHost(); got != "10.144.144.5" {
		t.Fatalf("loopback must not replace a usable host, got %q", got)
	}
}

// recorderClient 记录构造函数是否把媒体源解析注入进来。
type recorderClient struct {
	fakeVideoAnalysisClient
	resolver func(targetBase, original string) string
}

func (r *recorderClient) SetMediaURLResolver(fn func(targetBase, original string) string) {
	r.resolver = fn
}

// 构造函数必须给客户端接上解析器，否则远端节点仍拿到容器内地址。
func TestNewVideoAnalysisServiceWiresMediaResolver(t *testing.T) {
	client := &recorderClient{}
	cfg := &config.Config{VideoAnalysis: config.VideoAnalysisConfig{
		MediaBaseURL:      "http://172.17.0.1:38086",
		SceneBaseURL:      "http://172.17.0.1:38086",
		StructureBaseURL:  "http://172.17.0.1:38086",
		SceneBaseURLs:     []string{"http://10.144.144.192:48910"},
		StructureBaseURLs: []string{"http://10.144.144.192:48911"},
	}}
	NewVideoAnalysisService(nil, nil, client, nil, nil, t.TempDir(), false, nil, nil, time.Second, time.Minute, cfg)
	if client.resolver == nil {
		t.Fatal("media URL resolver was not injected")
	}

	SetObservedMediaHost("10.144.144.20:38086")
	defer SetObservedMediaHost("127.0.0.1:1")
	got := client.resolver("http://10.144.144.192:48910", "http://nowen-video:8080/internal/video-analysis/source/m1")
	want := "http://10.144.144.20:38086/internal/video-analysis/source/m1"
	if got != want {
		t.Fatalf("resolved = %q, want %q", got, want)
	}
}

// 端到端（HTTP 边界）：走真实客户端提交，确认落到网络上的 video_path 已改成对外地址。
func TestSubmitDetectJobSendsReachableMediaURL(t *testing.T) {
	var received string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request DetectJobRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		received = request.VideoPath
		writeAnalysisResponse(t, w, http.StatusOK, 0, "ok", map[string]any{
			"job_id": "detect-1", "status": "queued", "poll_url": "/api/v2/scenes/detect/jobs/detect-1",
		})
	}))
	defer server.Close()

	client, err := NewVideoAnalysisClient([]string{server.URL}, nil, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{VideoAnalysis: config.VideoAnalysisConfig{
		MediaBaseURL:  "http://172.17.0.1:38086",
		SceneBaseURL:  "http://172.17.0.1:38086",
		SceneBaseURLs: []string{"http://10.144.144.192:48910"},
	}}
	NewVideoAnalysisService(nil, nil, client, nil, nil, t.TempDir(), false, nil, nil, time.Second, time.Minute, cfg)

	SetObservedMediaHost("10.144.144.20:38086")
	defer SetObservedMediaHost("127.0.0.1:1")

	if _, err := client.SubmitDetectJob(context.Background(), DetectJobRequest{
		VideoPath: "http://nowen-video:8080/internal/video-analysis/source/m1",
	}); err != nil {
		t.Fatal(err)
	}
	want := "http://10.144.144.20:38086/internal/video-analysis/source/m1"
	if received != want {
		t.Fatalf("node received %q, want %q", received, want)
	}
}

// 容器里看不到宿主地址：观测到的对外主机优先于按目标探测的出口 IP。
func TestPlanMediaBasePrefersObservedHost(t *testing.T) {
	SetObservedMediaHost("10.144.144.232:1182")
	t.Cleanup(func() { observedHost.Store(nil) })
	if got := observedMediaHost(); got != "10.144.144.232" {
		t.Fatalf("observed host = %q, want 10.144.144.232", got)
	}

	// 配的是网桥网关：判定不可远端使用，主机换成观测值，端口沿用。
	plan := PlanMediaBase("http://172.17.0.1:38086", 0, []string{"http://10.144.144.192:42368"})
	if plan.Manual != "" || plan.Port != 38086 || plan.Host != "10.144.144.232" {
		t.Fatalf("plan = %+v, want host=10.144.144.232 port=38086", plan)
	}
}

// 回环、网桥、localhost 都不进观测值。
func TestSetObservedMediaHostRejectsLocalAddresses(t *testing.T) {
	observedHost.Store(nil)
	t.Cleanup(func() { observedHost.Store(nil) })
	for _, raw := range []string{"127.0.0.1:8080", "172.17.0.1:38086", "localhost:38086", "", ":8080"} {
		SetObservedMediaHost("sl.example.com")
		SetObservedMediaHost(raw)
		if got := observedMediaHost(); got != "sl.example.com" {
			t.Fatalf("%q 被当成对外主机：%q", raw, got)
		}
	}
}
