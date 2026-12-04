package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/viper"
)

func TestLoadVideoAnalysisConfig(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)

	tempDir := t.TempDir()
	configBody := `
app:
  data_dir: ./app-data
cache:
  cache_dir: ./cache
video_analysis:
  enabled: true
  scene_base_url: "http://scene:8910/"
  structure_base_url: "http://structure:8911/"
  asset_dir: /custom/structure
  max_concurrent: 0
  poll_interval_seconds: 0
  job_timeout_minutes: 0
`
	if err := os.WriteFile(filepath.Join(tempDir, "config.yaml"), []byte(configBody), 0600); err != nil {
		t.Fatal(err)
	}
	oldWorkingDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(tempDir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWorkingDir) })

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.VideoAnalysis.Enabled || cfg.VideoAnalysis.SceneBaseURL != "http://scene:8910" || cfg.VideoAnalysis.StructureBaseURL != "http://structure:8911" {
		t.Fatalf("unexpected video analysis config: %+v", cfg.VideoAnalysis)
	}
	if cfg.VideoAnalysis.AssetDir != "/custom/structure" {
		t.Fatalf("unexpected asset_dir: %+v", cfg.VideoAnalysis.AssetDir)
	}
	if cfg.VideoAnalysis.MaxConcurrent != 2 || cfg.VideoAnalysis.PollIntervalSeconds != 2 || cfg.VideoAnalysis.JobTimeoutMinutes != 120 {
		t.Fatalf("defaults not applied: %+v", cfg.VideoAnalysis)
	}
}

func TestDefaultAssetDirFollowsCacheDir(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)

	tempDir := t.TempDir()
	configBody := `
app:
  data_dir: ./app-data
cache:
  cache_dir: ./cache
video_analysis:
  enabled: false
`
	if err := os.WriteFile(filepath.Join(tempDir, "config.yaml"), []byte(configBody), 0600); err != nil {
		t.Fatal(err)
	}
	oldWorkingDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(tempDir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWorkingDir) })

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join("cache", "structure")
	if cfg.VideoAnalysis.AssetDir != want {
		t.Fatalf("asset_dir = %q, want %q", cfg.VideoAnalysis.AssetDir, want)
	}
}

func TestUpdateVideoAnalysisConfigPersists(t *testing.T) {
	tempDir := t.TempDir()
	cfg := &Config{}
	cfg.SetSaveDir(tempDir)
	if err := cfg.UpdateVideoAnalysisConfig(func(v *VideoAnalysisConfig) {
		v.Enabled = true
		v.SceneBaseURL = "http://scene:8910"
		v.StructureBaseURL = "http://structure:8911"
		v.AssetDir = "/custom/structure"
		v.DescribeEnabled = true
	}); err != nil {
		t.Fatal(err)
	}

	if !cfg.VideoAnalysis.Enabled || cfg.VideoAnalysis.SceneBaseURL != "http://scene:8910" {
		t.Fatalf("unexpected updated config: %+v", cfg.VideoAnalysis)
	}

	data, err := os.ReadFile(filepath.Join(tempDir, "video_analysis.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "enabled: true") || !strings.Contains(string(data), "scene_base_url: http://scene:8910") {
		t.Fatalf("shard file missing expected values:\n%s", data)
	}
}

func TestUpdateVideoAnalysisConfigRollsBackOnSaveError(t *testing.T) {
	tempDir := t.TempDir()
	// 让目标“文件”是一个目录，使 WriteFile 失败，验证内存回滚。
	if err := os.MkdirAll(filepath.Join(tempDir, "video_analysis.yaml"), 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := &Config{}
	cfg.SetSaveDir(tempDir)
	if err := cfg.UpdateVideoAnalysisConfig(func(v *VideoAnalysisConfig) {
		v.Enabled = true
	}); err == nil {
		t.Fatal("expected save error")
	}
	if cfg.VideoAnalysis.Enabled {
		t.Fatal("expected in-memory config to roll back after save failure")
	}
}

// TestMigrateLegacyModelHubURL 验证：旧版独立 Model Hub 的默认地址迁移到 V-Scheduler 模型仓库，
// 自定义地址与空值不受影响。
func TestMigrateLegacyModelHubURL(t *testing.T) {
	cases := []struct{ name, input, want string }{
		{"legacy default", legacyModelHubAPIURL, modelHubAPIURLDefault},
		{"legacy default with slash", legacyModelHubAPIURL + "/", modelHubAPIURLDefault},
		{"custom address", "http://my-hub:6005", "http://my-hub:6005"},
		{"empty stays empty", "", ""},
		{"already new", modelHubAPIURLDefault, modelHubAPIURLDefault},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &Config{VideoAnalysis: VideoAnalysisConfig{ModelHubAPIURL: tc.input}}
			cfg.migrateLegacyModelHubURL()
			if cfg.VideoAnalysis.ModelHubAPIURL != tc.want {
				t.Fatalf("ModelHubAPIURL = %q, want %q", cfg.VideoAnalysis.ModelHubAPIURL, tc.want)
			}
		})
	}
}

// TestVideoAnalysisCandidates 验证候选地址列表：主地址在前、去空白、去重、去尾斜杠。
func TestVideoAnalysisCandidates(t *testing.T) {
	cfg := &Config{VideoAnalysis: VideoAnalysisConfig{
		SceneBaseURL:        "http://scene-a:8910/",
		SceneBaseURLs:       []string{" http://scene-b:8910/ ", "", "http://scene-a:8910"},
		StructureBaseURL:    "",
		StructureBaseURLs:   []string{"http://structure-b:8911"},
		MaxConcurrent:       0,
		PollIntervalSeconds: 0,
	}}
	if got := cfg.VideoAnalysis.SceneURLList(); len(got) != 2 || got[0] != "http://scene-a:8910" || got[1] != "http://scene-b:8910" {
		t.Fatalf("scene candidates = %v", got)
	}
	if got := cfg.VideoAnalysis.StructureURLList(); len(got) != 1 || got[0] != "http://structure-b:8911" {
		t.Fatalf("structure candidates = %v", got)
	}
}

// TestVideoAnalysisLocalURLDefaults 验证：旧配置没有本地节点地址时默认取主地址，
// 已有独立记录时不被主地址覆盖（否则选了远端节点本地选项就消失）。
func TestVideoAnalysisLocalURLDefaults(t *testing.T) {
	legacy := &Config{VideoAnalysis: VideoAnalysisConfig{
		SceneBaseURL: "http://scene-detection:8910", StructureBaseURL: "http://structure:8911/",
	}}
	normalizeVideoAnalysisURLs(legacy)
	if legacy.VideoAnalysis.SceneLocalURL != "http://scene-detection:8910" {
		t.Fatalf("scene local = %q", legacy.VideoAnalysis.SceneLocalURL)
	}
	if legacy.VideoAnalysis.StructureLocalURL != "http://structure:8911" {
		t.Fatalf("structure local = %q", legacy.VideoAnalysis.StructureLocalURL)
	}

	remote := &Config{VideoAnalysis: VideoAnalysisConfig{
		SceneBaseURL: "http://10.0.0.21:48910", SceneLocalURL: "http://scene-detection:8910",
	}}
	normalizeVideoAnalysisURLs(remote)
	if remote.VideoAnalysis.SceneLocalURL != "http://scene-detection:8910" {
		t.Fatalf("scene local should keep its own value, got %q", remote.VideoAnalysis.SceneLocalURL)
	}
}
