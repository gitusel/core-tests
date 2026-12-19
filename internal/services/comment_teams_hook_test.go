//go:build test

package services

import (
	"context"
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

// waitCount polls because the mirror runs on the async comment-sync worker.
func (r *recordingTeamsSync) waitCount(t *testing.T, want int) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if r.count() == want {
			return want
		}
		time.Sleep(10 * time.Millisecond)
	}
	return r.count()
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
	if got := rec.waitCount(t, 1); got != 1 {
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
	if got := rec.waitCount(t, 1); got != 1 {
		t.Fatalf("private note mirrored, count=%d want 1", got)
	}

	if _, err := svc.Create(CreateCommentParams{
		ItemID:   itemID,
		AuthorID: data.UserID,
		Content:  "imported comment",
		EventMetadata: itemevents.Metadata{ActorKind: "integration", ActorRef: "teams", SourceKind: "teams"},
	}); err != nil {
		t.Fatalf("create imported comment: %v", err)
	}
	if got := rec.waitCount(t, 1); got != 1 {
		t.Fatalf("imported comment mirrored, count=%d want 1", got)
	}
}
