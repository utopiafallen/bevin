package agent

import (
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/utopiafallen/bevin/internal/skills"
)

// TestCronHooksSkillExamples pins that every Starlark code block in the
// embedded cron-hooks skill is valid under the real hook namespace (the
// same evalHook path the create/update dry-run gate uses) and that the
// worked example behaves as documented: an empty store (watermark 0, max
// id 0) is below the threshold, so the built-in curation hook skips.
// The skill teaches these snippets as copy-paste-safe, so a block that
// won't compile would be teaching a broken hook.
func TestCronHooksSkillExamples(t *testing.T) {
	sk := skills.ByName("cron-hooks")
	if sk == nil {
		t.Fatal("the embedded set does not contain the cron-hooks skill")
	}
	blocks := regexp.MustCompile("(?s)`{3}[^\n]*\n(.*?)`{3}").FindAllStringSubmatch(sk.Content, -1)
	if len(blocks) != 2 {
		t.Fatalf("expected exactly 2 code blocks in the skill content, got %d", len(blocks))
	}

	// 1. Every block compiles and runs clean against an empty stub env
	// (both blocks are fire-once shapes that only read state).
	for i, b := range blocks {
		if _, err := evalHook(b[1], &stubHookEnv{}, map[string]any{"job_id": "job_skill"}, time.Minute); err != nil {
			t.Errorf("code block %d fails under the hook namespace:\n%s\nerr: %v", i+1, b[1], err)
		}
	}

	// 2. The worked example (block 2) is the built-in curation hook: no
	// growth -> skip with the documented reason.
	env := &stubHookEnv{nowVal: 1000, maxMemID: 3, watermark: 3}
	res, err := evalHook(blocks[1][1], env, nil, time.Minute)
	if err != nil {
		t.Fatalf("worked example: %v", err)
	}
	if res.Fire || !strings.Contains(res.Reason, "below threshold") {
		t.Errorf("empty-store worked example: fire=%v reason=%q, want skip below threshold", res.Fire, res.Reason)
	}

	// 3. With growth above the threshold it fires with the documented
	// context (mem_start = watermark+1, mem_end = max id).
	env.maxMemID = 25
	res, err = evalHook(blocks[1][1], env, nil, time.Minute)
	if err != nil {
		t.Fatalf("worked example (fire): %v", err)
	}
	if !res.Fire || res.Context["mem_start"] != int64(4) || res.Context["mem_end"] != int64(25) {
		t.Errorf("fire case: %+v context=%v", res, res.Context)
	}
}
