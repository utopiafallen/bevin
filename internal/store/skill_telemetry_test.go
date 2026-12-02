package store

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

// The SKILL SYSTEM section's load telemetry (user store v17): the P10
// row's load_count + last_loaded_at — the columns the unused heuristic
// reads for the global tier.

func skillsColumns(t *testing.T, dir string) map[string]bool {
	t.Helper()
	raw, err := sql.Open("sqlite", filepath.Join(dir, "bevin.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	rows, err := raw.Query(`SELECT name FROM pragma_table_info('skills')`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		out[name] = true
	}
	return out
}

// TestSkillLoadTelemetry: a fresh store carries the v17 columns with the
// never-loaded defaults; a load bumps the counter and stamps the
// timestamp; an unknown name is ErrNotFound (callers record only loads
// they just resolved); MaxSkillUpdatedAt reports the NEWEST row's
// updated_at (0 with no skills).
func TestSkillLoadTelemetry(t *testing.T) {
	dir := t.TempDir()
	s, err := OpenUser(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	cols := skillsColumns(t, dir)
	for _, c := range []string{"load_count", "last_loaded_at"} {
		if !cols[c] {
			t.Fatalf("skills missing column %q (columns: %v)", c, cols)
		}
	}

	// MaxSkillUpdatedAt: 0 with no skills, then the NEWEST row's stamp
	// (a row back-dated to 2020 must not win).
	if max, err := s.MaxSkillUpdatedAt(); err != nil {
		t.Fatal(err)
	} else if max != 0 {
		t.Fatalf("MaxSkillUpdatedAt with no skills = %d, want 0", max)
	}
	if _, err := s.CreateSkill("deploy-cli", "deploys the app", "run the deploy script", nil); err != nil {
		t.Fatal(err)
	}
	sk, err := s.GetSkillByName("deploy-cli")
	if err != nil {
		t.Fatal(err)
	}
	if sk.LoadCount != 0 || sk.LastLoadedAt != "" {
		t.Fatalf("fresh skill telemetry = %+v, want zero/empty", sk)
	}

	if err := s.RecordSkillLoad("deploy-cli"); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordSkillLoad("deploy-cli"); err != nil {
		t.Fatal(err)
	}
	sk, err = s.GetSkillByName("deploy-cli")
	if err != nil {
		t.Fatal(err)
	}
	if sk.LoadCount != 2 {
		t.Fatalf("load_count = %d, want 2", sk.LoadCount)
	}
	if sk.LastLoadedAt == "" {
		t.Fatal("last_loaded_at empty after loads")
	}
	if _, err := time.Parse(time.RFC3339Nano, sk.LastLoadedAt); err != nil {
		t.Fatalf("last_loaded_at %q is not RFC3339: %v", sk.LastLoadedAt, err)
	}

	if err := s.RecordSkillLoad("ghost"); err != ErrNotFound {
		t.Fatalf("RecordSkillLoad(unknown) = %v, want ErrNotFound", err)
	}

	// The newest row wins: back-date deploy-cli and add a newer skill.
	raw, err := sql.Open("sqlite", filepath.Join(dir, "bevin.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`UPDATE skills SET updated_at = '2020-01-01T00:00:00Z' WHERE name = 'deploy-cli'`); err != nil {
		raw.Close()
		t.Fatal(err)
	}
	raw.Close()
	if _, err := s.CreateSkill("newer", "a newer skill", "newer body", nil); err != nil {
		t.Fatal(err)
	}
	max, err := s.MaxSkillUpdatedAt()
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Since(time.Unix(max, 0)); d > time.Minute || d < -time.Minute {
		t.Fatalf("MaxSkillUpdatedAt = %d (%v), want the newer row's ~now stamp", max, time.Unix(max, 0))
	}
}

// TestSkillLoadColumnsUpgradeFromV1: a v1 store (pre-v17) migrates
// forward — the pre-existing row keeps its data and picks up the
// never-loaded defaults.
func TestSkillLoadColumnsUpgradeFromV1(t *testing.T) {
	dir := t.TempDir()
	v1File(t, dir)
	raw, err := sql.Open("sqlite", filepath.Join(dir, "bevin.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`INSERT INTO skills (name, description, content, created_at, updated_at) VALUES ('legacy', 'a legacy skill', 'legacy body', 'x', 'x')`); err != nil {
		raw.Close()
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	s, err := OpenUser(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	checkPostMigration(t, dir)

	sk, err := s.GetSkillByName("legacy")
	if err != nil {
		t.Fatal(err)
	}
	if sk.Description != "a legacy skill" || sk.Content != "legacy body" {
		t.Fatalf("pre-upgrade row lost data: %+v", sk)
	}
	if sk.LoadCount != 0 || sk.LastLoadedAt != "" {
		t.Fatalf("pre-upgrade row telemetry = %d/%q, want the defaults", sk.LoadCount, sk.LastLoadedAt)
	}
}
