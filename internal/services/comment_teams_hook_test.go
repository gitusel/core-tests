//go:build test

package services

import (
	"context"
	"runtime"
	"sync"
	"testing"
	"time"

	"windshift/internal/itemevents"
	"windshift/internal/testutils"
)

// recordingTeamsSync counts mirror callbacks from CommentService.Create.
type recordingTeamsSync struct {
	mu     sync.Mutex
	bodies []string
}

func (r *recordingTeamsSync) PostComment(_ context.Context, _, _ int, body string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.bodies = append(r.bodies, body)
	return nil
}

func (r *recordingTeamsSync) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.bodies)
}

// waitIdle blocks until the comment-sync dispatcher has finished everything
// queued so far, so a leaked enqueue cannot hide behind an already-correct count.
func waitIdle(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		stats := CommentSyncStats()
		if stats["active"] == 0 && stats["queued"] == stats["completed"]+stats["dropped"]+stats["panics"] {
			return
		}
		runtime.Gosched()
	}
	t.Fatalf("comment sync dispatcher did not drain: %v", CommentSyncStats())
}

func TestCreateCommentMirrorsToTeamsOnlyForPublicComments(t *testing.T) {
	tdb := testutils.CreateTestDB(t, true)
	data := tdb.SeedTestData(t)
	itemID := testutils.InsertID(t, tdb.DB, `
		INSERT INTO items (workspace_id, workspace_item_number, title, description, status_id, frac_index)
		VALUES (?, 901, 'Teams hook item', '', ?, '0|c9')`,
		data.WorkspaceID, data.StatusID)

	rec := &recordingTeamsSync{}
	svc := NewCommentService(tdb.DB)
	svc.SetTeamsSync(rec)

	if _, err := svc.Create(CreateCommentParams{
		ItemID:   itemID,
		AuthorID: data.UserID,
		Content:  "public comment",
	}); err != nil {
		t.Fatalf("create public comment: %v", err)
	}
	waitIdle(t)
	if got := rec.count(); got != 1 {
		t.Fatalf("public comment mirrored %d times, want 1", got)
	}

	if _, err := svc.Create(CreateCommentParams{
		ItemID:    itemID,
		AuthorID:  data.UserID,
		Content:   "private note",
		IsPrivate: true,
	}); err != nil {
		t.Fatalf("create private comment: %v", err)
	}
	waitIdle(t)
	if got := rec.count(); got != 1 {
		t.Fatalf("private note mirrored, count=%d want 1", got)
	}

	if _, err := svc.Create(CreateCommentParams{
		ItemID:        itemID,
		AuthorID:      data.UserID,
		Content:       "imported comment",
		EventMetadata: itemevents.Metadata{ActorKind: "integration", ActorRef: "teams", SourceKind: "teams"},
	}); err != nil {
		t.Fatalf("create imported comment: %v", err)
	}
	waitIdle(t)
	if got := rec.count(); got != 1 {
		t.Fatalf("imported comment mirrored, count=%d want 1", got)
	}
}
