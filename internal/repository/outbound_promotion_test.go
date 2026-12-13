//go:build test

package repository

import (
	"context"
	"testing"

	"windshift/internal/database"
)

// TestPromoteDefaultOutboundSelectsRenamedGraphType pins the SQL that promotion
// runs: a channel of the renamed outbound type must be promotable. The earlier
// rename left this query matching only 'graph', so promotion returned
// ErrNotFound for the very channel the registry dispatches to.
func TestPromoteDefaultOutboundSelectsRenamedGraphType(t *testing.T) {
	db := newChannelRepositoryTestDB(t)
	repo := NewChannelRepository(db)
	ctx := context.Background()
	first := insertTestChannel(t, db, "outbound", "outbound", "enabled", `{"graph_from_email":"a@contoso.example"}`, true)
	second := insertTestChannel(t, db, "outbound", "outbound", "enabled", `{"graph_from_email":"b@contoso.example"}`, false)

	if err := database.WithTx(db, func(tx database.Tx) error {
		return repo.PromoteDefaultOutbound(ctx, tx, second)
	}); err != nil {
		t.Fatalf("promote outbound channel: %v", err)
	}

	var firstDefault, secondDefault bool
	if err := db.QueryRow(`SELECT is_default FROM channels WHERE id = ?`, first).Scan(&firstDefault); err != nil {
		t.Fatalf("read first: %v", err)
	}
	if err := db.QueryRow(`SELECT is_default FROM channels WHERE id = ?`, second).Scan(&secondDefault); err != nil {
		t.Fatalf("read second: %v", err)
	}
	if firstDefault || !secondDefault {
		t.Fatalf("defaults after promotion: first=%v second=%v, want false/true", firstDefault, secondDefault)
	}
}
