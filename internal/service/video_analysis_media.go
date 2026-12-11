package service

import (
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
)

// dockerBridgeGateway Docker 默认网桥网关：容器里指向宿主，别的机器访问不到。
const dockerBridgeGateway = "172.17.0.1"

// MediaBasePlan 决定媒体源地址怎么交给目标节点。
//
//   - Manual 非空：原样使用这个地址（管理员给的是远端可达地址）。
//   - Port 非零：自动模式，按目标节点探测本机出口 IP，再用这个端口拼地址。
type MediaBasePlan struct {
	Manual string
	// Host 自动模式下用的主机：观测到的对外地址优先，其次按目标节点探测本机出口 IP。
	Host string
	Port int
}

// PlanMediaBase 选择媒体源地址策略。零配置：配的地址只有本机/网桥可达时，
// 沿用它的端口，主机部分换成按节点探测到的本机出口 IP。
func PlanMediaBase(mediaBaseURL string, mediaBasePort int, candidates []string) MediaBasePlan {
	base := strings.TrimRight(strings.TrimSpace(mediaBaseURL), "/")
	if !hasRemoteCandidate(candidates) {
		// 只有本机分析服务：保持原样，容器内用服务名互访。
		return MediaBasePlan{Manual: base}
	}
	if remoteUsableHost(base) {
		return MediaBasePlan{Manual: base}
	}
	port := mediaBasePort
	if port <= 0 || port > 65535 {
		port = portOf(base)
	}
	if port <= 0 || port > 65535 {
		return MediaBasePlan{}
	}
	return MediaBasePlan{Host: observedMediaHost(), Port: port}
}

// MediaSourceProblem 判断当前配置能否让远端节点拉到媒体源，返回给人看的说明。
func MediaSourceProblem(mediaBaseURL string, mediaBasePort int, candidates []string) string {
	if !hasRemoteCandidate(candidates) {
		return ""
	}
	plan := PlanMediaBase(mediaBaseURL, mediaBasePort, candidates)
	if plan.Manual != "" || plan.Port > 0 {
		return ""
	}
	base := strings.TrimRight(strings.TrimSpace(mediaBaseURL), "/")
	if base == "" {
		base = defaultAnalysisMediaBaseURL
	}
	return fmt.Sprintf("媒体源地址 %s 只在容器网络内可达，且没有可用端口做自动探测：把 video_analysis.media_base_port 设成这台机器对外暴露的端口，例如 38086", base)
}

// resolveMediaForNode 给出目标节点可访问的媒体源地址。
func resolveMediaForNode(original, targetBase string, plan MediaBasePlan) string {
	if plan.Manual != "" || plan.Port <= 0 {
		return original
	}
	host := plan.Host
	if host == "" {
		parsed, err := url.Parse(strings.TrimSpace(targetBase))
		if err != nil || parsed.Host == "" {
			return original
		}
		ip := localIPFor(parsed.Hostname())
		if ip == nil || ip.IsLoopback() || ip.IsUnspecified() {
			return original
		}
		host = ip.String()
	}
	return replaceMediaHost(original, host, plan.Port)
}

// observedHost 记录浏览器访问本服务时用的主机头：容器内看不到宿主地址，
// 但这个地址一定从外部可达，用它比容器自身的网卡地址更靠得住。
var observedHost atomic.Pointer[string]

// SetObservedMediaHost 记录一次对外访问用的主机（来自 HTTP Host 头）。
// 只接受 IP 字面量或主机名，丢弃回环与空值，避免把容器内部地址当成对外地址。
func SetObservedMediaHost(hostport string) {
	host := strings.TrimSpace(hostport)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if !usableObservedHost(host) {
		return
	}
	if prev := observedHost.Load(); prev == nil || *prev != host {
		// 只在新值时记录一次：这个地址会拼进远端节点回源拉的媒体 URL，排障时需要看到它。
		fmt.Printf("[media-source] observed external host: %s\n", host)
	}
	observedHost.Store(&host)
}

// usableObservedHost 判断一个主机能不能放进远端回源地址。
// 回环、未指定、docker 网桥网关与 localhost 都不行：那是容器自己的视角。
func usableObservedHost(host string) bool {
	host = strings.TrimSpace(host)
	if host == "" || strings.EqualFold(host, "localhost") {
		return false
	}
	ip := net.ParseIP(host)
	if ip == nil {
		// 域名：交给远端自己解析。
		return true
	}
	return !ip.IsLoopback() && !ip.IsUnspecified() && host != dockerBridgeGateway
}

// observedMediaHost 返回观测到的对外主机；没有则返回空字符串。
func observedMediaHost() string {
	if ptr := observedHost.Load(); ptr != nil {
		return *ptr
	}
	return ""
}

// localIPFor 是 LocalIPFor 的可替换入口，测试用它避开真实网络。
var localIPFor = LocalIPFor

// LocalIPFor 返回本机到达 targetHost 时使用的出口 IP。
// 向目标做一次 UDP connect：不发包，只让内核选路，因此多网卡时能选中正确的网卡。
func LocalIPFor(targetHost string) net.IP {
	host := strings.TrimSpace(targetHost)
	if host == "" {
		return nil
	}
	conn, err := net.Dial("udp", net.JoinHostPort(host, "1"))
	if err != nil {
		return nil
	}
	defer conn.Close()
	if addr, ok := conn.LocalAddr().(*net.UDPAddr); ok {
		return addr.IP
	}
	return nil
}

// replaceMediaHost 把媒体源 URL 的主机换成 ip:port，路径与查询串保持不变。
func replaceMediaHost(original, ip string, port int) string {
	parsed, err := url.Parse(strings.TrimSpace(original))
	if err != nil || parsed.Host == "" || ip == "" || port <= 0 || port > 65535 {
		return original
	}
	parsed.Host = net.JoinHostPort(ip, strconv.Itoa(port))
	parsed.Scheme = "http"
	return parsed.String()
}

// remoteUsableHost 判断地址的主机部分能否被同一局域网的其他机器访问。
// shortcut: 用「IP 字面量且不是回环/网桥网关」判定；跨 NAT 的公网可达地址要手填。
func remoteUsableHost(raw string) bool {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Host == "" {
		return false
	}
	host := parsed.Hostname()
	ip := net.ParseIP(host)
	if ip == nil {
		// compose 服务名之类，只在容器网络内可解析。
		return false
	}
	return !ip.IsLoopback() && !ip.IsUnspecified() && host != dockerBridgeGateway
}

func portOf(raw string) int {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return 0
	}
	port, err := strconv.Atoi(parsed.Port())
	if err != nil {
		return 0
	}
	return port
}

// hasRemoteCandidate 判断候选里是否含非本机地址（IP 字面量）。
// shortcut: 主机名候选当作本机（compose 服务名）；远端节点用 IP 登记时判断成立。
func hasRemoteCandidate(candidates []string) bool {
	for _, candidate := range candidates {
		parsed, err := url.Parse(strings.TrimSpace(candidate))
		if err != nil {
			continue
		}
		if ip := net.ParseIP(parsed.Hostname()); ip != nil && !ip.IsLoopback() {
			return true
		}
	}
	return false
}
