package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mitchellh/mapstructure"
	"gopkg.in/yaml.v3"
)

func TestUpdateComputeSchedulerConfigPersistsAndEncryptsToken(t *testing.T) {
	dir := t.TempDir()
	cfg := &Config{}
	cfg.SetSaveDir(dir)

	if err := cfg.UpdateComputeSchedulerConfig(func(c *ComputeSchedulerConfig) {
		c.Enabled = true
		c.BaseURL = "http://v-scheduler:8080/scheduler/api/v1"
		c.Token = "svc-plain-token"
		c.WorkerImages = map[string]string{"jetson-orin": "localhost/v-cine-worker:dev"}
	}); err != nil {
		t.Fatal(err)
	}

	snapshot := cfg.ComputeSchedulerSnapshot()
	if !snapshot.Enabled || snapshot.WorkerImages["jetson-orin"] != "localhost/v-cine-worker:dev" {
		t.Fatalf("unexpected snapshot: %+v", snapshot)
	}
	// 内存保持明文，落盘必须加密。
	if snapshot.Token != "svc-plain-token" {
		t.Fatalf("in-memory token = %q, want plaintext", snapshot.Token)
	}

	data, err := os.ReadFile(filepath.Join(dir, "compute_scheduler.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	if !strings.Contains(text, "base_url: http://v-scheduler:8080/scheduler/api/v1") {
		t.Fatalf("shard missing base_url:\n%s", text)
	}
	if strings.Contains(text, "svc-plain-token") {
		t.Fatalf("token written in plaintext:\n%s", text)
	}
	if !strings.Contains(text, "ENC:") {
		t.Fatalf("token not encrypted with ENC prefix:\n%s", text)
	}
}

func TestUpdateComputeSchedulerConfigRollsBackOnSaveError(t *testing.T) {
	dir := t.TempDir()
	// 让目标文件位置是目录，触发写入失败。
	if err := os.MkdirAll(filepath.Join(dir, "compute_scheduler.yaml"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := &Config{}
	cfg.SetSaveDir(dir)
	cfg.ComputeScheduler.Enabled = false

	if err := cfg.UpdateComputeSchedulerConfig(func(c *ComputeSchedulerConfig) {
		c.Enabled = true
	}); err == nil {
		t.Fatal("expected save error")
	}
	if cfg.ComputeSchedulerSnapshot().Enabled {
		t.Fatal("in-memory config must roll back after save failure")
	}
}

func TestComputeSchedulerShardDecodesBack(t *testing.T) {
	dir := t.TempDir()
	cfg := &Config{}
	cfg.SetSaveDir(dir)
	if err := cfg.UpdateComputeSchedulerConfig(func(c *ComputeSchedulerConfig) {
		c.Enabled = true
		c.BaseURL = "http://v-scheduler:8080/scheduler/api/v1"
		c.TimeoutSeconds = 9
		c.WorkerImages = map[string]string{"jetson-orin": "localhost/v-cine-worker:dev"}
	}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "compute_scheduler.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := yaml.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	// viper 读取分片时用的就是 mapstructure tag，这里复现同一路径。
	var got ComputeSchedulerConfig
	decoder, err := mapstructure.NewDecoder(&mapstructure.DecoderConfig{Result: &got, TagName: "mapstructure"})
	if err != nil {
		t.Fatal(err)
	}
	if err := decoder.Decode(decoded); err != nil {
		t.Fatal(err)
	}
	if !got.Enabled || got.BaseURL != "http://v-scheduler:8080/scheduler/api/v1" || got.TimeoutSeconds != 9 {
		t.Fatalf("decoded = %+v", got)
	}
	if got.WorkerImages["jetson-orin"] != "localhost/v-cine-worker:dev" {
		t.Fatalf("worker images = %+v", got.WorkerImages)
	}
}
