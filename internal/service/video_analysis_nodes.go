package service

import (
	"context"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nowen-video/nowen-video/internal/safego"
)

// video-structure 应用在宿主机上默认发布的端口（容器内分别是 8910 / 8911）。
const (
	DefaultSceneHostPort     = 48910
	DefaultStructureHostPort = 48911
)

// VideoAnalysisNodeCandidate 一台算力节点上的视频分析服务探测结果。
// 节点清单来自 V-Scheduler；是否装了 video-structure 只由 /api/health 应答判定。
type VideoAnalysisNodeCandidate struct {
	NodeID       string `json:"node_id"`
	Name         string `json:"name"`
	Address      string `json:"address"`
	Status       string `json:"status"`
	Profile      string `json:"profile"`
	SceneURL     string `json:"scene_url"`
	SceneOK      bool   `json:"scene_ok"`
	SceneError   string `json:"scene_error,omitempty"`
	StructureURL string `json:"structure_url"`
	StructureOK  bool   `json:"structure_ok"`
	StructureErr string `json:"structure_error,omitempty"`
}

// ProbeVideoAnalysisNodes 逐节点探测场景检测与结构化服务。
//
// 判定依据是 video-structure 自己的 /api/health（返回 status + service）。
// shortcut: 地址按安装默认端口 scenePort / structurePort 拼接；安装时改过端口的节点
// 探测不到，需要手工在配置里填地址。
func ProbeVideoAnalysisNodes(ctx context.Context, nodes []ComputeNode, scenePort, structurePort int, timeout time.Duration) []VideoAnalysisNodeCandidate {
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	out := make([]VideoAnalysisNodeCandidate, len(nodes))
	var wg sync.WaitGroup
	for i := range nodes {
		out[i] = VideoAnalysisNodeCandidate{
			NodeID: nodes[i].ID, Name: nodes[i].Name, Address: nodes[i].Address,
			Status: nodes[i].Status, Profile: nodes[i].Profile,
		}
		address := strings.TrimSpace(nodes[i].Address)
		if address == "" {
			continue
		}
		out[i].SceneURL = "http://" + net.JoinHostPort(address, strconv.Itoa(scenePort))
		out[i].StructureURL = "http://" + net.JoinHostPort(address, strconv.Itoa(structurePort))
		wg.Add(1)
		idx := i
		go safego.Run(func() {
			defer wg.Done()
			probeNode(ctx, &out[idx], timeout)
		})
	}
	wg.Wait()
	return out
}

// probeNode 探测单台节点；两个角色各自独立，一个失败不影响另一个。
func probeNode(ctx context.Context, candidate *VideoAnalysisNodeCandidate, timeout time.Duration) {
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	client, err := NewVideoAnalysisClient(
		[]string{candidate.SceneURL},
		[]string{candidate.StructureURL},
		&http.Client{Timeout: timeout},
	)
	if err != nil {
		candidate.SceneError = err.Error()
		candidate.StructureErr = err.Error()
		return
	}
	if _, err := client.CheckSceneHealth(probeCtx); err != nil {
		candidate.SceneError = err.Error()
	} else {
		candidate.SceneOK = true
	}
	if _, err := client.CheckStructureHealth(probeCtx); err != nil {
		candidate.StructureErr = err.Error()
	} else {
		candidate.StructureOK = true
	}
}

// analysisPrimaryHealthTimeout 主节点单独探测的超时。
const analysisPrimaryHealthTimeout = 3 * time.Second

// CheckAnalysisHealth 只探测一个地址的一个角色。scene=true 探场景检测，否则探结构化。
// 用于区分「任意节点可用」与「主节点可用」。
func CheckAnalysisHealth(ctx context.Context, baseURL string, scene bool, timeout time.Duration) (*VideoAnalysisHealth, error) {
	if timeout <= 0 {
		timeout = analysisPrimaryHealthTimeout
	}
	var (
		client *VideoAnalysisClient
		err    error
	)
	if scene {
		client, err = NewVideoAnalysisClient([]string{baseURL}, nil, &http.Client{Timeout: timeout})
	} else {
		client, err = NewVideoAnalysisClient(nil, []string{baseURL}, &http.Client{Timeout: timeout})
	}
	if err != nil {
		return nil, err
	}
	if scene {
		return client.CheckSceneHealth(ctx)
	}
	return client.CheckStructureHealth(ctx)
}

// DeploymentEndpoint 是 v-cine 自己部署出来的一个服务端点。
type DeploymentEndpoint struct {
	ID       string
	NodeID   string
	Name     string
	Address  string
	Profile  string
	Role     string
	Endpoint string
}

// ProbeDeploymentCandidates 把自管部署当成候选节点。
//
// Scheduler 分配的宿主端口不是安装默认的 48910 / 48911，所以不能按「节点地址 + 默认端口」
// 拼地址；这里直接用部署端点，一个部署只探自己那个角色。
func ProbeDeploymentCandidates(ctx context.Context, deployments []DeploymentEndpoint, timeout time.Duration) []VideoAnalysisNodeCandidate {
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	out := make([]VideoAnalysisNodeCandidate, 0, len(deployments))
	var wg sync.WaitGroup
	for _, deployment := range deployments {
		deployment := deployment
		endpoint := strings.TrimRight(strings.TrimSpace(deployment.Endpoint), "/")
		if endpoint == "" || (deployment.Role != DeploymentRoleScene && deployment.Role != DeploymentRoleStructure) {
			continue
		}
		candidate := VideoAnalysisNodeCandidate{
			NodeID: deployment.ID, Name: deployment.Name, Address: deployment.Address,
			Status: "deployed", Profile: deployment.Profile,
		}
		if deployment.Role == DeploymentRoleScene {
			candidate.SceneURL = endpoint
		} else {
			candidate.StructureURL = endpoint
		}
		out = append(out, candidate)
		wg.Add(1)
		idx := len(out) - 1
		go safego.Run(func() {
			defer wg.Done()
			probeCtx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			var err error
			if deployment.Role == DeploymentRoleScene {
				_, err = CheckAnalysisHealth(probeCtx, endpoint, true, timeout)
				if err != nil {
					out[idx].SceneError = err.Error()
				} else {
					out[idx].SceneOK = true
				}
			} else {
				_, err = CheckAnalysisHealth(probeCtx, endpoint, false, timeout)
				if err != nil {
					out[idx].StructureErr = err.Error()
				} else {
					out[idx].StructureOK = true
				}
			}
		})
	}
	wg.Wait()
	return out
}
