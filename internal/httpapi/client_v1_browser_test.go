package httpapi

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"testing"
)

// Set LETTERROOST_CHROMIUM to a local Chromium executable and make playwright-core
// available to Node via NODE_PATH. The two HTTPS origins are both loopback only.
func TestClientV1Chromium(t *testing.T) {
	if os.Getenv("LETTERROOST_CHROMIUM") == "" {
		t.Skip("opt-in Chromium regression")
	}
	p := startPilot(t, false, true)
	other := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte("<!doctype html><body>"))
	}))
	defer other.Close()
	cmd := exec.CommandContext(t.Context(), "node", "testdata/client_v1_browser.cjs", p.server.URL, other.URL)
	cmd.Stdout = os.Stdout
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
}
