// Tests for the data-dir path contract (internal/agent/cronapi.go's
// dataRelPath + the creation/update/fire wiring): the model thinks in
// container paths (its exec/edit_file world is the container, where the
// user's data dir is C:\data on windows / /data on linux), but the
// action's files are written host-side under the user's data dir — the
// normalization accepts both forms and stores the relative one, so the
// job's artifact shows the path the container sees.
package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/utopiafallen/bevin/internal/sandbox"
	"github.com/utopiafallen/bevin/internal/store"
)

// testContainerDataAbs is a container-absolute path UNDER the container's
// data dir (the model's natural form for a file in the user's data dir).
func testContainerDataAbs(sub string) string {
	if runtime.GOOS == "windows" {
		return `C:\data\` + strings.ReplaceAll(sub, "/", `\`)
	}
	return "/data/" + sub
}

// testOutsideDataAbs is a container-absolute path OUTSIDE the data dir
// (the containment refusal's test case).
func testOutsideDataAbs() string {
	if runtime.GOOS == "windows" {
		return `C:\Windows\Temp\out.log`
	}
	return "/etc/out.log"
}

// testDataRel is the canonical data-dir-relative form.
func testDataRel(sub string) string {
	if runtime.GOOS == "windows" {
		return strings.ReplaceAll(sub, "/", `\`)
	}
	return sub
}

// TestDataRelPath pins the normalization contract: relative (canonical)
// passes through, a container-absolute path rooted at the data dir
// strips the root, and anything outside the data dir is refused.
func TestDataRelPath(t *testing.T) {
	var cases []struct{ in, want, err string }
	if runtime.GOOS == "windows" {
		cases = []struct{ in, want, err string }{
			{"engine/check.log", `engine\check.log`, ""},
			{`engine\check.log`, `engine\check.log`, ""},
			{`C:\data\engine\check.log`, `engine\check.log`, ""},
			{"c:/data/engine/check.log", `engine\check.log`, ""},
			{`C:\DATA\engine\check.log`, `engine\check.log`, ""},
			{`C:\datafiles\check.log`, `C:\datafiles\check.log`, "outside"}, // no data-dir prefix match
			{`C:\data\..\..\etc\check.log`, "", "outside"},
			{`C:\Windows\check.log`, "", "outside"},
			{`D:\check.log`, "", "outside"},
			{`..\check.log`, "", "outside"},
			{"", "", "required"},
		}
	} else {
		cases = []struct{ in, want, err string }{
			{"engine/check.log", "engine/check.log", ""},
			{"/data/engine/check.log", "engine/check.log", ""},
			{`engine\check.log`, "engine/check.log", ""},
			{"/data/engine/../check.log", "check.log", ""},
			{"/datafiles/check.log", "/datafiles/check.log", "outside"}, // no data-dir prefix match
			{"/data/../../etc/check.log", "", "outside"},
			{"/etc/check.log", "", "outside"},
			{"../check.log", "", "outside"},
			{"", "", "required"},
		}
	}
	for _, c := range cases {
		got, err := dataRelPath(c.in)
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Fatalf("dataRelPath(%q) err = %v, want an error containing %q", c.in, err, c.err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("dataRelPath(%q): %v (want success)", c.in, err)
		}
		if got != c.want {
			t.Fatalf("dataRelPath(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// TestCronLogPathNormalization: the creation gate stores the canonical
// relative form — the model's container-absolute path (the form the
// reported bug used: C:\data\cron\… read server-side) round-trips to
// the same file the container sees at that path; an outside path is
// refused at creation, not at fire.
func TestCronLogPathNormalization(t *testing.T) {
	abs := testContainerDataAbs("engine/tool-test.log")
	cfg, err := jobActionConfig(JobSpec{
		ActionKind: "command", Command: "check.py", OutputPolicy: "log", LogPath: abs,
	})
	if err != nil {
		t.Fatalf("jobActionConfig (command log policy): %v", err)
	}
	var m map[string]string
	if err := json.Unmarshal([]byte(cfg), &m); err != nil {
		t.Fatalf("action config: %v", err)
	}
	if want := testDataRel("engine/tool-test.log"); m["log_path"] != want {
		t.Fatalf("stored log_path = %q, want the canonical relative form %q", m["log_path"], want)
	}
	// The log action carries the same contract.
	cfg2, err := jobActionConfig(JobSpec{ActionKind: "log", LogPath: abs})
	if err != nil {
		t.Fatalf("jobActionConfig (log action): %v", err)
	}
	var m2 map[string]string
	if err := json.Unmarshal([]byte(cfg2), &m2); err != nil {
		t.Fatal(err)
	}
	if want := testDataRel("engine/tool-test.log"); m2["path"] != want {
		t.Fatalf("stored path = %q, want %q", m2["path"], want)
	}
	// Outside the data dir: refused at creation (the containment rule).
	_, err = jobActionConfig(JobSpec{ActionKind: "command", Command: "x", OutputPolicy: "log", LogPath: testOutsideDataAbs()})
	if err == nil || !strings.Contains(err.Error(), "outside") {
		t.Fatalf("err = %v, want the outside-the-data-dir refusal", err)
	}
}

// TestCronCommandLogPathHandEditedRow: the fire-time defense — a
// hand-edited job row that bypasses the creation gate (raw
// container-absolute form in the stored config) still writes its log
// under the user's data dir, at the place the container sees at the
// declared path.
func TestCronCommandLogPathHandEditedRow(t *testing.T) {
	a, _, dir := newTestAgent(t)
	defer a.Close()
	bk := wireContainerBackend(t, a)
	bk.execResult = sandbox.Result{Stdout: "ok\n", ExitCode: 0}

	cfgBytes, err := json.Marshal(map[string]string{
		"command": "check.py", "output_policy": "log",
		"log_path": testContainerDataAbs("engine/abs.log"),
	})
	if err != nil {
		t.Fatal(err)
	}
	insertTestJob(t, a, "u1", store.CronJob{
		ID: "cmd-absrow", Name: "abs row", ActionKind: "command",
		ActionConfig: string(cfgBytes),
		ScheduleKind: "interval", ScheduleValue: "1m",
	})

	forceCronTick(t, a, "u1")
	run := waitForCommandRun(t, a, "u1", "cmd-absrow")
	if run.Status != "fired" {
		t.Fatalf("status = %q (reason %q), want fired", run.Status, run.Reason)
	}
	p := filepath.Join(dir, "users", "u1", "engine", "abs.log")
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("the container-absolute log path must land under the data dir (%s): %v", p, err)
	}
}
