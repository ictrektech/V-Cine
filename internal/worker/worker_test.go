package worker

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.uber.org/zap"
)

func decodeB64(t *testing.T, payload map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(raw)
}

func TestConfigFromEnvIgnoresOtherModes(t *testing.T) {
	t.Setenv(ConfigEnv, decodeB64(t, map[string]any{"mode": "image-studio-worker-v1"}))
	cfg, ok, err := ConfigFromEnv()
	if err != nil || ok || cfg != nil {
		t.Fatalf("cfg=%v ok=%v err=%v, want no worker mode", cfg, ok, err)
	}
}

func TestConfigFromEnvRejectsBrokenBase64(t *testing.T) {
	t.Setenv(ConfigEnv, "not-base64!!")
	if _, _, err := ConfigFromEnv(); err == nil {
		t.Fatal("expected an error for invalid base64")
	}
}

func TestConfigFromEnvDefaultsPort(t *testing.T) {
	t.Setenv(ConfigEnv, decodeB64(t, map[string]any{"mode": ModeV1, "profile": "jetson-orin"}))
	t.Setenv(PortEnv, "")
	cfg, ok, err := ConfigFromEnv()
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if cfg.Port != DefaultPort || cfg.Profile != "jetson-orin" {
		t.Fatalf("cfg = %+v", cfg)
	}

	t.Setenv(PortEnv, "9900")
	cfg, _, _ = ConfigFromEnv()
	if cfg.Port != 9900 {
		t.Fatalf("port = %d, want 9900 from %s", cfg.Port, PortEnv)
	}
}

func newTestServer(t *testing.T, token string) *httptest.Server {
	t.Helper()
	srv := NewServer(&Config{Mode: ModeV1, Profile: "jetson-orin", Port: DefaultPort}, token, zap.NewNop().Sugar())
	httpServer := httptest.NewServer(srv.Handler())
	t.Cleanup(httpServer.Close)
	return httpServer
}

func TestWorkerHealthNeedsNoToken(t *testing.T) {
	ts := newTestServer(t, "channel-token")
	resp, err := http.Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
}

func TestWorkerCapabilitiesRequireChannelToken(t *testing.T) {
	ts := newTestServer(t, "channel-token")
	resp, err := http.Get(ts.URL + "/scheduler/capabilities")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 without the channel token", resp.StatusCode)
	}
}

func TestWorkerCapabilitiesContract(t *testing.T) {
	ts := newTestServer(t, "channel-token")
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/scheduler/capabilities", nil)
	req.Header.Set("Authorization", "Bearer channel-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	var body struct {
		ProtocolVersion   int            `json:"protocol_version"`
		ExecutionSettings map[string]any `json:"execution_settings"`
		AsyncModels       []any          `json:"async_models"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if body.ProtocolVersion != 1 || body.AsyncModels == nil || body.ExecutionSettings == nil {
		t.Fatalf("capabilities = %+v", body)
	}
}

func TestWorkerExecutionRoutesAreScaffolded(t *testing.T) {
	ts := newTestServer(t, "channel-token")
	for _, action := range []string{"start", "inspect", "cancel"} {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/scheduler/executions/attempt-1/"+action, strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer channel-token")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotImplemented {
			t.Fatalf("%s status = %d, want 501 until a task type exists", action, resp.StatusCode)
		}
	}
}

func TestWorkerWithoutChannelTokenRejectsSchedulerRoutes(t *testing.T) {
	ts := newTestServer(t, "")
	resp, err := http.Get(ts.URL + "/scheduler/capabilities")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 when the channel token is missing", resp.StatusCode)
	}
}
