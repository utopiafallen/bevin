package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/utopiafallen/bevin/internal/config"
)

// TestAdminConfigNoProgressToggle — the no-progress guard's admin runtime
// toggle: reads default-on, a save with enabled=false persists (explicit
// false survives Validate) and reads back off, and re-enabling works —
// all through the same config-save path that hot-reloads the agent.
func TestAdminConfigNoProgressToggle(t *testing.T) {
	a, _ := configApp(t)

	read := func() map[string]any {
		t.Helper()
		w := httptest.NewRecorder()
		a.ServeHTTP(w, newRequest(http.MethodGet, "/admin/api/config", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("config read code = %d body=%s", w.Code, w.Body.String())
		}
		var got struct {
			NoProgress map[string]any `json:"no_progress"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		return got.NoProgress
	}
	if np := read(); np["enabled"] != true || np["repeat_n"] != float64(5) {
		t.Fatalf("default no_progress read = %+v, want enabled=true repeat_n=5", np)
	}

	save := func(enabled bool) {
		t.Helper()
		w := httptest.NewRecorder()
		a.ServeHTTP(w, newRequest(http.MethodPost, "/admin/api/config", map[string]any{
			"no_progress": map[string]any{"enabled": enabled, "repeat_n": 7, "window": 12, "state_k": 3},
		}))
		if w.Code != http.StatusOK {
			t.Fatalf("no_progress save code = %d body=%s", w.Code, w.Body.String())
		}
	}
	save(false)
	onDisk, err := config.Load(a.dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if onDisk.NoProgress.IsEnabled() || onDisk.NoProgress.RepeatN != 7 {
		t.Fatalf("saved no_progress = %+v, want enabled=false RepeatN=7", onDisk.NoProgress)
	}
	if np := read(); np["enabled"] != false {
		t.Fatalf("read after disable = %+v, want enabled=false", np)
	}
	save(true)
	if np := read(); np["enabled"] != true {
		t.Fatalf("read after re-enable = %+v, want enabled=true", np)
	}
}
