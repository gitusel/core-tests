//go:build test

package database_test

import (
	"testing"

	"windshift/internal/testutils"
)

// TestTeamsThreadMappingMigrationUpgradesLegacyRows proves the thread-key
// migration on a database that already stamped the original Teams mapping
// migration: rows are backfilled with the channel's tenant and the thread's
// real root, and two threads may share a reply id.
func TestTeamsThreadMappingMigrationUpgradesLegacyRows(t *testing.T) {
	tdb := testutils.CreateTestDB(t, true)
	t.Cleanup(func() { _ = tdb.Close() })
	db := tdb.GetDatabase()
	for _, query := range []string{
		`DROP TABLE teams_ticket_mapping`,
		`CREATE TABLE teams_ticket_mapping (teams_message_id TEXT PRIMARY KEY, channel_id INTEGER NOT NULL, ticket_id INTEGER NOT NULL, is_root BOOLEAN DEFAULT false, created_at DATETIME DEFAULT CURRENT_TIMESTAMP)`,
		`DELETE FROM schema_migrations WHERE version = '20261214_teams_thread_mapping_key'`,
		`INSERT INTO channels (name, type, direction, status) VALUES ('T', 'teams', 'inbound', 'enabled')`,
		`UPDATE channels SET config = '{"graph_tenant_id":"tenant-1","teams_team_id":"group-1","teams_channel_id":"chan-1"}'`,
		`INSERT INTO workspaces (name, key) VALUES ('W', 'W')`,
		`INSERT INTO items (workspace_id, title, frac_index, workspace_item_number) VALUES ((SELECT id FROM workspaces), 'root', '0|a0', 1), ((SELECT id FROM workspaces), 'other', '0|a1', 2)`,
		`INSERT INTO teams_ticket_mapping (teams_message_id, channel_id, ticket_id, is_root)
			VALUES ('root-1', (SELECT id FROM channels), (SELECT id FROM items WHERE title = 'root'), true),
			       ('shared', (SELECT id FROM channels), (SELECT id FROM items WHERE title = 'root'), false),
			       ('other-1', (SELECT id FROM channels), (SELECT id FROM items WHERE title = 'other'), true)`,
	} {
		if _, err := db.ExecWrite(query); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	if err := db.Initialize(); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	var root, tenant string
	if err := db.QueryRow(`SELECT root_message_id, tenant_id FROM teams_ticket_mapping WHERE message_id = 'shared'`).Scan(&root, &tenant); err != nil {
		t.Fatalf("read backfilled reply: %v", err)
	}
	if root != "root-1" || tenant != "tenant-1" {
		t.Fatalf("backfill root=%q tenant=%q, want root-1 tenant-1", root, tenant)
	}
	if _, err := db.ExecWrite(`INSERT INTO teams_ticket_mapping (tenant_id, group_id, channel_graph_id, root_message_id, message_id, channel_id, ticket_id)
		VALUES ('tenant-1', 'group-1', 'chan-1', 'other-1', 'shared', (SELECT id FROM channels), (SELECT id FROM items WHERE title = 'other'))`); err != nil {
		t.Fatalf("insert the same reply id in another thread: %v", err)
	}
}
