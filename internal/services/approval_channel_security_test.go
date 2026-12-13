package services

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"

	"windshift/internal/database"
	"windshift/internal/models"
	"windshift/internal/repository"
)

type approvalChannelFixture struct {
	db         database.Database
	channelA   int
	channelB   int
	requestA   int
	requestB   int
	userID     int
	customerID int

	// Wiring reused by intake-linked request setup.
	workspaceID         int
	statusID            int
	approvalSetStatusID int
	approvalStepID      int
}

func setupApprovalChannelFixture(t *testing.T) approvalChannelFixture {
	t.Helper()
	db, err := database.NewSQLiteDB(filepath.Join(t.TempDir(), "approval-channel-security.db"))
	if err != nil {
		t.Fatalf("NewSQLiteDB: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Initialize(); err != nil {
		t.Fatalf("Initialize: %v", err)
	}

	var userID int
	if err := db.QueryRowWrite(`
		INSERT INTO users (email, username, first_name, last_name, is_active)
		VALUES ('channel-approver@example.test', 'channel-approver', 'Channel', 'Approver', true)
		RETURNING id
	`).Scan(&userID); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	var customerID int
	if err := db.QueryRowWrite(`
		INSERT INTO portal_customers (name, email, user_id)
		VALUES ('Shared customer', 'shared-customer@example.test', ?)
		RETURNING id
	`, userID).Scan(&customerID); err != nil {
		t.Fatalf("insert customer: %v", err)
	}
	var workspaceID int
	if err := db.QueryRowWrite(`INSERT INTO workspaces (name, key) VALUES ('Approval channels', 'ACS') RETURNING id`).Scan(&workspaceID); err != nil {
		t.Fatalf("insert workspace: %v", err)
	}

	insertChannel := func(slug string) int {
		t.Helper()
		var id int
		config := fmt.Sprintf(`{"portal_slug":%q,"portal_workspace_ids":[%d]}`, slug, workspaceID)
		if err := db.QueryRowWrite(`
			INSERT INTO channels (name, type, direction, status, config, public_slug)
			VALUES (?, 'portal', 'inbound', 'enabled', ?, ?) RETURNING id
		`, slug, config, slug).Scan(&id); err != nil {
			t.Fatalf("insert channel %s: %v", slug, err)
		}
		return id
	}
	channelA := insertChannel("approval-a")
	channelB := insertChannel("approval-b")

	var categoryID int
	if err := db.QueryRow(`SELECT id FROM status_categories ORDER BY id LIMIT 1`).Scan(&categoryID); err != nil {
		t.Fatalf("load status category: %v", err)
	}
	insertStatus := func(name string) int {
		t.Helper()
		var id int
		if err := db.QueryRowWrite(`INSERT INTO statuses (name, category_id) VALUES (?, ?) RETURNING id`, name, categoryID).Scan(&id); err != nil {
			t.Fatalf("insert status %s: %v", name, err)
		}
		return id
	}
	statusID := insertStatus("Approval channel review")
	terminalStatusID := insertStatus("Approval channel terminal")

	var workflowID int
	if err := db.QueryRowWrite(`INSERT INTO workflows (name) VALUES ('Approval channel workflow') RETURNING id`).Scan(&workflowID); err != nil {
		t.Fatalf("insert workflow: %v", err)
	}
	insertTransition := func(fromID, toID int) int {
		t.Helper()
		var id int
		if err := db.QueryRowWrite(`
			INSERT INTO workflow_transitions (workflow_id, from_status_id, to_status_id)
			VALUES (?, ?, ?) RETURNING id
		`, workflowID, fromID, toID).Scan(&id); err != nil {
			t.Fatalf("insert transition: %v", err)
		}
		return id
	}
	approveTransitionID := insertTransition(statusID, terminalStatusID)
	denyTransitionID := insertTransition(terminalStatusID, statusID)

	var approvalSetID int
	if err := db.QueryRowWrite(`
		INSERT INTO approval_sets (name, workflow_id) VALUES ('Approval channel set', ?) RETURNING id
	`, workflowID).Scan(&approvalSetID); err != nil {
		t.Fatalf("insert approval set: %v", err)
	}
	var approvalSetStatusID int
	if err := db.QueryRowWrite(`
		INSERT INTO approval_set_statuses
			(approval_set_id, status_id, approve_transition_id, deny_transition_id, step_mode)
		VALUES (?, ?, ?, ?, 'sequential') RETURNING id
	`, approvalSetID, statusID, approveTransitionID, denyTransitionID).Scan(&approvalSetStatusID); err != nil {
		t.Fatalf("insert approval set status: %v", err)
	}
	var approvalStepID int
	if err := db.QueryRowWrite(`
		INSERT INTO approval_steps
			(approval_set_status_id, display_order, name, approver_source, allow_self_approval, on_leave_strategy)
		VALUES (?, 0, 'Shared approvers', 'creator', true, 'keep') RETURNING id
	`, approvalSetStatusID).Scan(&approvalStepID); err != nil {
		t.Fatalf("insert approval step: %v", err)
	}

	insertRequest := func(channelID, itemNumber int) int {
		t.Helper()
		// The production path assigns the workspace item number; itemNumber
		// is kept so call sites document the intended sequencing.
		itemID64, err := CreateItem(db, ItemCreationParams{
			WorkspaceID:             workspaceID,
			Title:                   fmt.Sprintf("Channel %d approval", channelID),
			StatusID:                &statusID,
			ChannelID:               &channelID,
			CreatorID:               &userID,
			CreatorPortalCustomerID: &customerID,
		})
		if err != nil {
			t.Fatalf("insert item: %v", err)
		}
		itemID := int(itemID64)
		var requestID int
		if err := db.QueryRowWrite(`
			INSERT INTO approval_requests
				(item_id, approval_set_status_id, status_id, triggered_by_user_id, status)
			VALUES (?, ?, ?, ?, 'pending') RETURNING id
		`, itemID, approvalSetStatusID, statusID, userID).Scan(&requestID); err != nil {
			t.Fatalf("insert request: %v", err)
		}
		var stepInstanceID int
		if err := db.QueryRowWrite(`
			INSERT INTO approval_step_instances
				(approval_request_id, approval_step_id, display_order, status, started_at)
			VALUES (?, ?, 0, 'pending', CURRENT_TIMESTAMP) RETURNING id
		`, requestID, approvalStepID).Scan(&stepInstanceID); err != nil {
			t.Fatalf("insert step instance: %v", err)
		}
		if _, err := db.ExecWrite(`
			INSERT INTO approval_step_approvers (approval_step_instance_id, user_id, is_active)
			VALUES (?, ?, true)
		`, stepInstanceID, userID); err != nil {
			t.Fatalf("insert user approver: %v", err)
		}
		if _, err := db.ExecWrite(`
			INSERT INTO approval_step_approvers (approval_step_instance_id, portal_customer_id, is_active)
			VALUES (?, ?, true)
		`, stepInstanceID, customerID); err != nil {
			t.Fatalf("insert customer approver: %v", err)
		}
		return requestID
	}

	return approvalChannelFixture{
		db:                  db,
		channelA:            channelA,
		channelB:            channelB,
		requestA:            insertRequest(channelA, 1),
		requestB:            insertRequest(channelB, 2),
		userID:              userID,
		customerID:          customerID,
		workspaceID:         workspaceID,
		statusID:            statusID,
		approvalSetStatusID: approvalSetStatusID,
		approvalStepID:      approvalStepID,
	}
}

func TestApprovalQueriesScopeSharedActorsToChannel(t *testing.T) {
	fx := setupApprovalChannelFixture(t)
	ctx := context.Background()
	repo := repository.NewApprovalRepository(fx.db)

	for _, tc := range []struct {
		name        string
		actorColumn string
		actorID     int
	}{
		{name: "shared portal customer", actorColumn: "portal_customer_id", actorID: fx.customerID},
		{name: "linked internal user", actorColumn: "user_id", actorID: fx.userID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gotA, err := repo.FindRequestIDsForActorInChannel(ctx, tc.actorColumn, tc.actorID, "pending", fx.channelA)
			if err != nil {
				t.Fatalf("channel A query: %v", err)
			}
			if want := []int{fx.requestA}; !reflect.DeepEqual(gotA, want) {
				t.Fatalf("channel A requests = %v, want %v", gotA, want)
			}
			gotB, err := repo.FindRequestIDsForActorInChannel(ctx, tc.actorColumn, tc.actorID, "pending", fx.channelB)
			if err != nil {
				t.Fatalf("channel B query: %v", err)
			}
			if want := []int{fx.requestB}; !reflect.DeepEqual(gotB, want) {
				t.Fatalf("channel B requests = %v, want %v", gotB, want)
			}
		})
	}

	if _, err := repo.FindFullRequestByIDInChannel(ctx, fx.requestB, fx.channelA); !errors.Is(err, repository.ErrNotFound) {
		t.Fatalf("cross-channel detail error = %v, want repository.ErrNotFound", err)
	}
}

func TestApprovalDecisionsEnforceChannelInsideTransaction(t *testing.T) {
	fx := setupApprovalChannelFixture(t)
	ctx := context.Background()
	svc := NewApprovalService(fx.db, nil, nil)

	for _, tc := range []struct {
		name     string
		decision string
		decide   func(DecideOptions) error
	}{
		{
			name:     "customer approve",
			decision: models.ApprovalDecisionApprove,
			decide: func(opts DecideOptions) error {
				_, _, err := svc.DecideAsCustomer(ctx, fx.requestB, fx.customerID, models.ApprovalDecisionApprove, "blocked", opts)
				return err
			},
		},
		{
			name:     "customer reject",
			decision: models.ApprovalDecisionReject,
			decide: func(opts DecideOptions) error {
				_, _, err := svc.DecideAsCustomer(ctx, fx.requestB, fx.customerID, models.ApprovalDecisionReject, "blocked", opts)
				return err
			},
		},
		{
			name:     "internal user comment",
			decision: models.ApprovalDecisionComment,
			decide: func(opts DecideOptions) error {
				_, _, err := svc.Decide(ctx, fx.requestB, fx.userID, models.ApprovalDecisionComment, "blocked", opts)
				return err
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.decide(DecideOptions{ChannelID: &fx.channelA}); err == nil {
				t.Fatalf("cross-channel %s unexpectedly succeeded", tc.decision)
			}
		})
	}

	var crossChannelDecisions int
	if err := fx.db.QueryRow(`SELECT COUNT(*) FROM approval_decisions WHERE approval_request_id = ?`, fx.requestB).Scan(&crossChannelDecisions); err != nil {
		t.Fatalf("count cross-channel decisions: %v", err)
	}
	if crossChannelDecisions != 0 {
		t.Fatalf("cross-channel decisions = %d, want 0", crossChannelDecisions)
	}

	decision, _, err := svc.DecideAsCustomer(
		ctx,
		fx.requestA,
		fx.customerID,
		models.ApprovalDecisionComment,
		"same-channel comment",
		DecideOptions{ChannelID: &fx.channelA},
	)
	if err != nil {
		t.Fatalf("same-channel comment: %v", err)
	}
	if decision.ActorPortalCustomerID == nil || *decision.ActorPortalCustomerID != fx.customerID || decision.Comment != "same-channel comment" {
		t.Fatalf("same-channel decision = %+v", decision)
	}
}

// TestPortalServedWorkspaceHonoursPortalConfig pins finding 1's building block:
// the portal's served-workspace scope resolves from its channel config and
// rejects a workspace that is not listed.
func TestPortalServedWorkspaceHonoursPortalConfig(t *testing.T) {
	fx := setupApprovalChannelFixture(t)
	ctx := context.Background()
	svc := NewPortalService(fx.db)

	var servedWorkspaceID int
	if err := fx.db.QueryRow(`SELECT id FROM workspaces WHERE key = 'ACS'`).Scan(&servedWorkspaceID); err != nil {
		t.Fatalf("load served workspace: %v", err)
	}
	var otherWorkspaceID int
	if err := fx.db.QueryRowWrite(`INSERT INTO workspaces (name, key) VALUES ('Unserved', 'UNSERVED') RETURNING id`).Scan(&otherWorkspaceID); err != nil {
		t.Fatalf("insert other workspace: %v", err)
	}

	ids, err := svc.PortalServedWorkspaceIDs(ctx, fx.channelA)
	if err != nil {
		t.Fatalf("PortalServedWorkspaceIDs: %v", err)
	}
	if !reflect.DeepEqual(ids, []int{servedWorkspaceID}) {
		t.Fatalf("served workspace ids = %v, want [%d]", ids, servedWorkspaceID)
	}

	served, err := svc.PortalServesWorkspace(ctx, fx.channelA, servedWorkspaceID)
	if err != nil || !served {
		t.Fatalf("PortalServesWorkspace(served) = %v, %v; want true", served, err)
	}
	unserved, err := svc.PortalServesWorkspace(ctx, fx.channelA, otherWorkspaceID)
	if err != nil || unserved {
		t.Fatalf("PortalServesWorkspace(unserved) = %v, %v; want false", unserved, err)
	}
}

// insertMailbox creates an inbound mailbox channel that can host intakes.
func (fx approvalChannelFixture) insertMailbox(t *testing.T, name string) int {
	t.Helper()
	var id int
	if err := fx.db.QueryRowWrite(`
		INSERT INTO channels (name, type, direction, status)
		VALUES (?, 'imap', 'inbound', 'enabled') RETURNING id
	`, name).Scan(&id); err != nil {
		t.Fatalf("insert mailbox: %v", err)
	}
	return id
}

// insertIntake links a folder on the mailbox to a routing workspace and,
// when portalChannelID is non-nil, to the portal that exposes its requests.
func (fx approvalChannelFixture) insertIntake(t *testing.T, mailboxID int, portalChannelID *int, folder string) int {
	t.Helper()
	var id int
	if err := fx.db.QueryRowWrite(`
		INSERT INTO intakes (mailbox_id, folder, workspace_id, portal_channel_id, status)
		VALUES (?, ?, ?, ?, 'enabled') RETURNING id
	`, mailboxID, folder, fx.workspaceID, portalChannelID).Scan(&id); err != nil {
		t.Fatalf("insert intake: %v", err)
	}
	return id
}

// insertIntakeRequest creates an item attributed to the mailbox channel (as
// the email processor does) with an optional linked intake, then opens a
// pending approval with the shared customer in the active pool.
func (fx approvalChannelFixture) insertIntakeRequest(t *testing.T, mailboxID int, intakeID *int, itemNumber int) int {
	t.Helper()
	itemID64, err := CreateItem(fx.db, ItemCreationParams{
		WorkspaceID:             fx.workspaceID,
		Title:                   fmt.Sprintf("Intake request %d", itemNumber),
		StatusID:                &fx.statusID,
		ChannelID:               &mailboxID,
		IntakeID:                intakeID,
		CreatorID:               &fx.userID,
		CreatorPortalCustomerID: &fx.customerID,
	})
	if err != nil {
		t.Fatalf("insert intake item: %v", err)
	}
	var requestID int
	if err := fx.db.QueryRowWrite(`
		INSERT INTO approval_requests
			(item_id, approval_set_status_id, status_id, triggered_by_user_id, status)
		VALUES (?, ?, ?, ?, 'pending') RETURNING id
	`, int(itemID64), fx.approvalSetStatusID, fx.statusID, fx.userID).Scan(&requestID); err != nil {
		t.Fatalf("insert intake approval request: %v", err)
	}
	var stepInstanceID int
	if err := fx.db.QueryRowWrite(`
		INSERT INTO approval_step_instances
			(approval_request_id, approval_step_id, display_order, status, started_at)
		VALUES (?, ?, 0, 'pending', CURRENT_TIMESTAMP) RETURNING id
	`, requestID, fx.approvalStepID).Scan(&stepInstanceID); err != nil {
		t.Fatalf("insert intake step instance: %v", err)
	}
	if _, err := fx.db.ExecWrite(`
		INSERT INTO approval_step_approvers (approval_step_instance_id, portal_customer_id, is_active)
		VALUES (?, ?, true)
	`, stepInstanceID, fx.customerID); err != nil {
		t.Fatalf("insert intake customer approver: %v", err)
	}
	return requestID
}

// TestApprovalQueriesIncludeIntakeLinkedRequests covers the portal request
// scope: an item created by an enabled intake linked to the portal is visible
// through the portal even though its channel_id points at the mailbox. Approval
// reads must use the same scope, or an approver cannot see (or decide) a
// request that arrived by email.
func TestApprovalQueriesIncludeIntakeLinkedRequests(t *testing.T) {
	fx := setupApprovalChannelFixture(t)
	ctx := context.Background()
	repo := repository.NewApprovalRepository(fx.db)

	mailboxID := fx.insertMailbox(t, "Support mailbox")
	linkedIntake := fx.insertIntake(t, mailboxID, &fx.channelA, "linked")
	siblingIntake := fx.insertIntake(t, mailboxID, &fx.channelB, "sibling")

	linkedRequest := fx.insertIntakeRequest(t, mailboxID, &linkedIntake, 10)
	siblingRequest := fx.insertIntakeRequest(t, mailboxID, &siblingIntake, 11)
	// A mailbox item with no intake is an internal feed, never a portal request.
	internalRequest := fx.insertIntakeRequest(t, mailboxID, nil, 12)

	gotA, err := repo.FindRequestIDsForActorInChannel(ctx, "portal_customer_id", fx.customerID, "pending", fx.channelA)
	if err != nil {
		t.Fatalf("channel A query: %v", err)
	}
	if !containsInt(gotA, linkedRequest) {
		t.Fatalf("channel A requests = %v, want intake-linked request %d", gotA, linkedRequest)
	}
	if containsInt(gotA, siblingRequest) {
		t.Fatalf("channel A requests = %v, must not include sibling intake request %d", gotA, siblingRequest)
	}
	if containsInt(gotA, internalRequest) {
		t.Fatalf("channel A requests = %v, must not include internal mailbox request %d", gotA, internalRequest)
	}

	if _, err := repo.FindFullRequestByIDInChannel(ctx, linkedRequest, fx.channelA); err != nil {
		t.Fatalf("intake-linked detail: %v", err)
	}
	if _, err := repo.FindFullRequestByIDInChannel(ctx, siblingRequest, fx.channelA); !errors.Is(err, repository.ErrNotFound) {
		t.Fatalf("sibling intake detail error = %v, want ErrNotFound", err)
	}
	if _, err := repo.FindFullRequestByIDInChannel(ctx, internalRequest, fx.channelA); !errors.Is(err, repository.ErrNotFound) {
		t.Fatalf("internal mailbox detail error = %v, want ErrNotFound", err)
	}

	active, err := repo.ActorHasActivePoolMembershipOnItem(ctx, "portal_customer_id", fx.customerID, intRequestItemID(t, fx.db, linkedRequest), &fx.channelA)
	if err != nil || !active {
		t.Fatalf("active pool membership on intake item = %v, %v; want true", active, err)
	}
}

// intRequestItemID resolves the item behind an approval request for the
// active-pool assertion.
func intRequestItemID(t *testing.T, db database.Database, requestID int) int {
	t.Helper()
	var itemID int
	if err := db.QueryRow(`SELECT item_id FROM approval_requests WHERE id = ?`, requestID).Scan(&itemID); err != nil {
		t.Fatalf("load request item: %v", err)
	}
	return itemID
}
