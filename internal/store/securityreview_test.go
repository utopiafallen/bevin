package store

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestSecurityReviewReportSeam exercises the audit page's zone 2
// data: the report rows (role=security_review) are invisible to the
// normal listing (the display filter) but reachable through the
// report seam — the newest one, with its ts (the hook's daily gate).
func TestSecurityReviewReportSeam(t *testing.T) {
	us, err := OpenUser(filepath.Join(t.TempDir(), "u"))
	if err != nil {
		t.Fatal(err)
	}
	defer us.Close()

	// No review yet: zero ts, nil report.
	ts, err := us.LastSecurityReviewTS()
	if err != nil {
		t.Fatal(err)
	}
	if !ts.IsZero() {
		t.Fatalf("ts = %v, want zero", ts)
	}
	rep, err := us.LatestSecurityReviewReport()
	if err != nil {
		t.Fatal(err)
	}
	if rep != nil {
		t.Fatalf("report = %+v, want nil", rep)
	}

	// A normal conversation with ordinary rows — none of them are
	// reports.
	conv, err := us.CreateConversation("chatty", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := us.AppendMessage(conv.ID, "user", "hi", "", "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := us.AppendMessage(conv.ID, "assistant", "hello", "", "", nil); err != nil {
		t.Fatal(err)
	}
	rep, err = us.LatestSecurityReviewReport()
	if err != nil {
		t.Fatal(err)
	}
	if rep != nil {
		t.Fatalf("report = %+v, want nil (ordinary rows are not reports)", rep)
	}

	// A review report in its own conversation.
	reviewConv, err := us.CreateConversation("task: security review", "")
	if err != nil {
		t.Fatal(err)
	}
	first, err := us.AppendMessage(reviewConv.ID, "security_review", "No concerns.\nFINDINGS: 0", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	ts, err = us.LastSecurityReviewTS()
	if err != nil {
		t.Fatal(err)
	}
	if ts.IsZero() {
		t.Fatal("ts = zero after a report row, want stamped")
	}
	rep, err = us.LatestSecurityReviewReport()
	if err != nil {
		t.Fatal(err)
	}
	if rep == nil {
		t.Fatal("report = nil, want the first report")
	}
	if rep.ID != first.ID || rep.ConversationID != reviewConv.ID {
		t.Fatalf("report = %+v, want the first report in %s", rep, reviewConv.ID)
	}
	if rep.Role != "security_review" || !strings.Contains(rep.Content, "FINDINGS: 0") {
		t.Fatalf("report row wrong: %+v", rep)
	}

	// A SECOND report (a later review) wins — the zone 2 shows the
	// NEWEST.
	reviewConv2, err := us.CreateConversation("task: security review", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := us.AppendMessage(reviewConv2.ID, "security_review", "One finding.\nFINDINGS: 1", "", "", nil); err != nil {
		t.Fatal(err)
	}
	rep, err = us.LatestSecurityReviewReport()
	if err != nil {
		t.Fatal(err)
	}
	if rep == nil || rep.ConversationID != reviewConv2.ID {
		t.Fatalf("report = %+v, want the second (newest) report", rep)
	}
	if rep.ID == first.ID {
		t.Fatal("newest report = the first one, want the second")
	}
}
