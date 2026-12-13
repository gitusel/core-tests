//go:build test

package services

import (
	"errors"
	"testing"

	"windshift/internal/models"
	"windshift/internal/testutils"
	"windshift/internal/validation"
)

type recordingItemCreatedEmitter struct {
	items         []*models.Item
	actorUserID   int
	actorUsername string
}

func TestItemCreationServiceValidatesAssignee(t *testing.T) {
	tdb := testutils.CreateTestDB(t, true)
	t.Cleanup(func() { tdb.Close() })
	data := tdb.SeedTestData(t)

	var inactiveUserID int
	if err := tdb.QueryRowWrite(`
		INSERT INTO users (email, username, first_name, last_name, is_active)
		VALUES ('inactive-assignee@example.test', 'inactive-assignee', 'Inactive', 'Assignee', false)
		RETURNING id
	`).Scan(&inactiveUserID); err != nil {
		t.Fatalf("create inactive user: %v", err)
	}
	var deniedUserID int
	if err := tdb.QueryRowWrite(`
		INSERT INTO users (email, username, first_name, last_name, is_active)
		VALUES ('denied-assignee@example.test', 'denied-assignee', 'Denied', 'Assignee', true)
		RETURNING id
	`).Scan(&deniedUserID); err != nil {
		t.Fatalf("create denied user: %v", err)
	}
	var unboundAgentID int
	if err := tdb.QueryRowWrite(`
		INSERT INTO users (email, username, first_name, last_name, is_active, is_agent)
		VALUES ('unbound-assignee@agents.test', 'unbound-assignee', 'Unbound', 'Agent', true, true)
		RETURNING id
	`).Scan(&unboundAgentID); err != nil {
		t.Fatalf("create unbound agent: %v", err)
	}
	if _, err := tdb.Exec(`
		INSERT INTO user_workspace_roles (user_id, workspace_id, role_id)
		VALUES (?, ?, (SELECT id FROM workspace_roles WHERE name = 'Viewer'))
		ON CONFLICT (user_id, workspace_id, role_id) DO NOTHING
	`, data.UserID, data.WorkspaceID); err != nil {
		t.Fatalf("restrict workspace to actor: %v", err)
	}
	if _, err := tdb.Exec(`
		INSERT INTO user_workspace_roles (user_id, workspace_id, role_id)
		VALUES (?, ?, (SELECT id FROM workspace_roles WHERE name = 'Viewer'))
	`, unboundAgentID, data.WorkspaceID); err != nil {
		t.Fatalf("grant unbound agent workspace access: %v", err)
	}

	var unknownUserID int
	if err := tdb.QueryRow(`SELECT COALESCE(MAX(id), 0) + 1000 FROM users`).Scan(&unknownUserID); err != nil {
		t.Fatalf("choose unknown user ID: %v", err)
	}

	perm, err := NewPermissionService(tdb.GetDatabase(), DefaultPermissionCacheConfig())
	if err != nil {
		t.Fatalf("create permission service: %v", err)
	}
	service := NewItemCreationService(tdb.GetDatabase(), perm)

	tests := []struct {
		name       string
		assigneeID int
		wantError  bool
	}{
		{name: "active user", assigneeID: data.UserID},
		{name: "active user without workspace access", assigneeID: deniedUserID, wantError: true},
		{name: "agent without ready binding", assigneeID: unboundAgentID, wantError: true},
		{name: "inactive user", assigneeID: inactiveUserID, wantError: true},
		{name: "unknown user", assigneeID: unknownUserID, wantError: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			title := "Assignee validation: " + tt.name
			result, createErr := service.Create(data.UserID, "testuser", ItemCreateInput{
				WorkspaceID: data.WorkspaceID,
				Title:       title,
				AssigneeID:  &tt.assigneeID,
			})

			if !tt.wantError {
				if createErr != nil {
					t.Fatalf("create item: %v", createErr)
				}
				if result.Item.AssigneeID == nil || *result.Item.AssigneeID != tt.assigneeID {
					t.Fatalf("created assignee = %v, want %d", result.Item.AssigneeID, tt.assigneeID)
				}
				return
			}

			var validationErr *validation.ValidationError
			if !errors.As(createErr, &validationErr) {
				t.Fatalf("create error = %v, want ValidationError", createErr)
			}
			if validationErr.Field != "assignee_id" || validationErr.Message != "Assignee user not found" {
				t.Fatalf("validation error = %#v, want assignee_id/Assignee user not found", validationErr)
			}

			var count int
			if err := tdb.QueryRow(`SELECT COUNT(*) FROM items WHERE title = ?`, title).Scan(&count); err != nil {
				t.Fatalf("count persisted items: %v", err)
			}
			if count != 0 {
				t.Fatalf("persisted items = %d, want 0", count)
			}
		})
	}
}

func TestItemCreationService_ResolvesChildTypeWhenOmitted(t *testing.T) {
	tdb := testutils.CreateTestDB(t, true)
	t.Cleanup(func() { tdb.Close() })
	data := tdb.SeedTestData(t)

	// A top-level parent type and the type one hierarchy level below it.
	var parentTypeID, parentLevel, childTypeID int
	if err := tdb.QueryRow(`
		SELECT id, hierarchy_level FROM item_types
		WHERE hierarchy_level >= 0
		ORDER BY hierarchy_level, id LIMIT 1
	`).Scan(&parentTypeID, &parentLevel); err != nil {
		t.Fatalf("load parent item type: %v", err)
	}
	if err := tdb.QueryRow(`
		SELECT id FROM item_types
		WHERE hierarchy_level = ?
		ORDER BY id LIMIT 1
	`, parentLevel+1).Scan(&childTypeID); err != nil {
		t.Fatalf("load child item type: %v", err)
	}
	// The regression only bites when the workspace default is a different
	// (top-level) type than the legal child type.
	var defaultTypeID int
	if err := tdb.QueryRow(`SELECT id FROM item_types WHERE is_default = true ORDER BY id LIMIT 1`).Scan(&defaultTypeID); err != nil {
		t.Fatalf("load default item type: %v", err)
	}
	if defaultTypeID == childTypeID {
		t.Skip("default item type already equals the legal child type")
	}

	perm, err := NewPermissionService(tdb.GetDatabase(), DefaultPermissionCacheConfig())
	if err != nil {
		t.Fatalf("create permission service: %v", err)
	}
	service := NewItemCreationService(tdb.GetDatabase(), perm)

	parent, err := service.Create(data.UserID, "testuser", ItemCreateInput{
		WorkspaceID: data.WorkspaceID,
		ItemTypeID:  &parentTypeID,
		Title:       "Parent for omitted child type",
	})
	if err != nil {
		t.Fatalf("create parent: %v", err)
	}

	child, err := service.Create(data.UserID, "testuser", ItemCreateInput{
		WorkspaceID: data.WorkspaceID,
		ParentID:    &parent.Item.ID,
		Title:       "Child without an explicit type",
	})
	if err != nil {
		t.Fatalf("create child without a type: %v", err)
	}
	gotType := -1
	if child.Item.ItemTypeID != nil {
		gotType = *child.Item.ItemTypeID
	}
	if gotType != childTypeID {
		t.Fatalf("child item type = %d, want next-level type %d", gotType, childTypeID)
	}

	var persistedTypeID, persistedLevel int
	if err := tdb.QueryRow(`
		SELECT i.item_type_id, it.hierarchy_level
		FROM items i JOIN item_types it ON it.id = i.item_type_id
		WHERE i.id = ?
	`, child.Item.ID).Scan(&persistedTypeID, &persistedLevel); err != nil {
		t.Fatalf("load persisted child type: %v", err)
	}
	if persistedTypeID != childTypeID || persistedLevel != parentLevel+1 {
		t.Fatalf("persisted child type/level = %d/%d, want %d/%d", persistedTypeID, persistedLevel, childTypeID, parentLevel+1)
	}
}

func (e *recordingItemCreatedEmitter) EmitItemCreated(item *models.Item, actorUserID int, actorUsername ...string) {
	e.items = append(e.items, item)
	e.actorUserID = actorUserID
	if len(actorUsername) > 0 {
		e.actorUsername = actorUsername[0]
	}
}

// TestItemCreationServiceCreateImportedSuppressesLiveSideEffects asserts the
// canonical validation/persistence path is still used for imports, but the
// live emitter, the assignee trigger, and the canonical fact's actor all agree
// that the write is historical.
func TestItemCreationServiceCreateImportedSuppressesLiveSideEffects(t *testing.T) {
	tdb := testutils.CreateTestDB(t, true)
	t.Cleanup(func() { tdb.Close() })
	data := tdb.SeedTestData(t)

	emitter := &recordingItemCreatedEmitter{}
	perm, err := NewPermissionService(tdb.GetDatabase(), DefaultPermissionCacheConfig())
	if err != nil {
		t.Fatalf("create permission service: %v", err)
	}
	service := NewItemCreationService(tdb.GetDatabase(), perm)
	service.SetEmitter(emitter)

	created, err := service.CreateImported(data.UserID, "importer", ItemCreateInput{
		WorkspaceID: data.WorkspaceID,
		Title:       "Bundle seed item",
		AssigneeID:  &data.UserID,
	}, "workspace_bundle")
	if err != nil {
		t.Fatalf("CreateImported failed: %v", err)
	}

	if len(emitter.items) != 0 {
		t.Fatalf("import emitted %d live item-created events, want 0", len(emitter.items))
	}

	var actorKind, sourceKind string
	if err := tdb.QueryRow(`
		SELECT actor_kind, source_kind FROM domain_events
		WHERE event_type = 'item.created' AND aggregate_id = ?
	`, created.Item.ID).Scan(&actorKind, &sourceKind); err != nil {
		t.Fatalf("load creation fact provenance: %v", err)
	}
	if actorKind != "import" || sourceKind != "import" {
		t.Fatalf("creation fact provenance = %q/%q, want import/import", actorKind, sourceKind)
	}
}

func TestItemCreationService_PreservesSourcePersistsAndEmitsCommittedItem(t *testing.T) {
	tdb := testutils.CreateTestDB(t, true)
	t.Cleanup(func() { tdb.Close() })
	data := tdb.SeedTestData(t)

	var parentTypeID, childTypeID int
	if err := tdb.QueryRow(`
		SELECT id FROM item_types
		WHERE hierarchy_level >= 0
		ORDER BY hierarchy_level, id LIMIT 1
	`).Scan(&parentTypeID); err != nil {
		t.Fatalf("load parent item type: %v", err)
	}
	if err := tdb.QueryRow(`
		SELECT id FROM item_types
		WHERE hierarchy_level > (SELECT hierarchy_level FROM item_types WHERE id = ?)
		ORDER BY hierarchy_level, id LIMIT 1
	`, parentTypeID).Scan(&childTypeID); err != nil {
		t.Fatalf("load child item type: %v", err)
	}

	emitter := &recordingItemCreatedEmitter{}
	perm, err := NewPermissionService(tdb.GetDatabase(), DefaultPermissionCacheConfig())
	if err != nil {
		t.Fatalf("create permission service: %v", err)
	}
	service := NewItemCreationService(tdb.GetDatabase(), perm)
	service.SetEmitter(emitter)

	parent, err := service.Create(data.UserID, "testuser", ItemCreateInput{
		WorkspaceID: data.WorkspaceID,
		ItemTypeID:  &parentTypeID,
		Title:       "Parent",
	})
	if err != nil {
		t.Fatalf("create parent: %v", err)
	}

	child, err := service.Create(data.UserID, "testuser", ItemCreateInput{
		WorkspaceID: data.WorkspaceID,
		ItemTypeID:  &childTypeID,
		ParentID:    &parent.Item.ID,
		Title:       "<script>bad()</script>Child",
		Description: "before<script>bad()</script><br/>after",
	})
	if err != nil {
		t.Fatalf("create child: %v", err)
	}
	if child.Item.Title != "<script>bad()</script>Child" || child.Item.Description != "before<script>bad()</script><br/>after" {
		t.Fatalf("created child source changed: %+v", child.Item)
	}

	var parentID *int
	var inheritProject bool
	if err := tdb.QueryRow(`SELECT parent_id, inherit_project FROM items WHERE id = ?`, child.Item.ID).Scan(&parentID, &inheritProject); err != nil {
		t.Fatalf("load persisted child: %v", err)
	}
	if parentID == nil || *parentID != parent.Item.ID || !inheritProject {
		t.Fatalf("persisted parent/inherit_project = %v/%v, want %d/true", parentID, inheritProject, parent.Item.ID)
	}

	if len(emitter.items) != 2 || emitter.items[1].ID != child.Item.ID || emitter.actorUserID != data.UserID || emitter.actorUsername != "testuser" {
		t.Fatalf("created-item events = count %d item %+v actor %d/%q", len(emitter.items), emitter.items, emitter.actorUserID, emitter.actorUsername)
	}

	beforeDenied := len(emitter.items)
	_, err = service.Create(data.UserID, "testuser", ItemCreateInput{
		WorkspaceID: data.WorkspaceID,
		ItemTypeID:  &parentTypeID,
		Title:       "   ",
	})
	var validationErr *validation.ValidationError
	if !errors.As(err, &validationErr) || validationErr.Field != "title" || validationErr.Message != "Title is required" {
		t.Fatalf("invalid title error = %v, want title ValidationError", err)
	}
	if len(emitter.items) != beforeDenied {
		t.Fatalf("validation failure emitted an item-created event")
	}
}
