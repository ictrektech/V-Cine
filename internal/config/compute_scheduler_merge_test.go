package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/viper"
)

// TestMergeConfigDirLoadsComputeSchedulerShard 防止「保存成功但重启后丢失」：
// 分片文件必须出现在 mergeConfigDir 的加载清单里。
func TestMergeConfigDirLoadsComputeSchedulerShard(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	shard := `enabled: true
base_url: http://v-scheduler:8080/scheduler/api/v1
token: ENC:placeholder
app_id: com.ictrek.v-cine
worker_container_port: 8911
worker_images:
  jetson-orin: repo/v-cine-worker:orin
`
	if err := os.WriteFile(filepath.Join(dir, "config", "compute_scheduler.yaml"), []byte(shard), 0o600); err != nil {
		t.Fatal(err)
	}

	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })

	viper.Reset()
	t.Cleanup(viper.Reset)
	if err := mergeConfigDir(); err != nil {
		t.Fatal(err)
	}
	var cfg Config
	if err := viper.Unmarshal(&cfg); err != nil {
		t.Fatal(err)
	}
	if !cfg.ComputeScheduler.Enabled || cfg.ComputeScheduler.BaseURL != "http://v-scheduler:8080/scheduler/api/v1" {
		t.Fatalf("compute_scheduler shard was not merged: %+v", cfg.ComputeScheduler)
	}
	if cfg.ComputeScheduler.WorkerImages["jetson-orin"] != "repo/v-cine-worker:orin" {
		t.Fatalf("worker_images = %+v", cfg.ComputeScheduler.WorkerImages)
	}
	if cfg.ComputeScheduler.Token != "ENC:placeholder" {
		t.Fatalf("token = %q (encrypted value must survive the merge)", cfg.ComputeScheduler.Token)
	}
}
