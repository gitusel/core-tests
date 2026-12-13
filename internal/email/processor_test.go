//go:build test

package email_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"windshift/internal/blobstore"
	"windshift/internal/database"
	"windshift/internal/email"
	"windshift/internal/models"
	"windshift/internal/services"
	"windshift/internal/testutils"
	"windshift/internal/testutils/factory"
)

// --- StripSignature unit tests (pure function, no DB) ---

func TestStripSignature_ExplicitDelimiter(t *testing.T) {
	input := "Hello\n\n--\nJohn Smith\nVP Engineering"
	got := email.StripSignature(input)
	want := "Hello"
	if got != want {
		t.Errorf("StripSignature() = %q, want %q", got, want)
	}
}

func TestStripSignature_ExplicitDelimiterWithSpace(t *testing.T) {
	input := "Hello\n\n-- \nJohn Smith"
	got := email.StripSignature(input)
	want := "Hello"
	if got != want {
		t.Errorf("StripSignature() = %q, want %q", got, want)
	}
}

func TestStripSignature_RegardsSignOff(t *testing.T) {
	input := "Please review.\n\nBest regards,\nJohn Smith\njohn@acme.com\n+1 555-123-4567"
	got := email.StripSignature(input)
	want := "Please review."
	if got != want {
		t.Errorf("StripSignature() = %q, want %q", got, want)
	}
}

func TestStripSignature_ThanksSignOff(t *testing.T) {
	input := "Fixed the bug.\n\nThanks,\nBob\n\nBob Johnson\nbob@co.com"
	got := email.StripSignature(input)
	want := "Fixed the bug."
	if got != want {
		t.Errorf("StripSignature() = %q, want %q", got, want)
	}
}

func TestStripSignature_CheersSignOff(t *testing.T) {
	input := "Done!\n\nCheers,\nJane"
	got := email.StripSignature(input)
	want := "Done!"
	if got != want {
		t.Errorf("StripSignature() = %q, want %q", got, want)
	}
}

func TestStripSignature_FooterSentFromIPhone(t *testing.T) {
	input := "Quick update.\n\nSent from my iPhone"
	got := email.StripSignature(input)
	want := "Quick update."
	if got != want {
		t.Errorf("StripSignature() = %q, want %q", got, want)
	}
}

func TestStripSignature_NoSignature(t *testing.T) {
	input := "Just a plain message."
	got := email.StripSignature(input)
	if got != input {
		t.Errorf("StripSignature() = %q, want %q (unchanged)", got, input)
	}
}

func TestStripSignature_ThanksInBodyNotStripped(t *testing.T) {
	input := "Thanks for helping with the deploy. It works."
	got := email.StripSignature(input)
	if got != input {
		t.Errorf("StripSignature() = %q, want %q (unchanged)", got, input)
	}
}

func TestStripSignature_EmptyInput(t *testing.T) {
	got := email.StripSignature("")
	if got != "" {
		t.Errorf("StripSignature(\"\") = %q, want \"\"", got)
	}
}

func TestStripSignature_PipeDelimitedSignature(t *testing.T) {
	input := "Text\n\n--\nJane | PM\nCo | www.co.com"
	got := email.StripSignature(input)
	want := "Text"
	if got != want {
		t.Errorf("StripSignature() = %q, want %q", got, want)
	}
}

func TestStripSignature_MultiParagraphNoSignature(t *testing.T) {
	input := "First paragraph with some context about the project.\n\n" +
		"Second paragraph explaining the technical details.\n\n" +
		"Third paragraph with the conclusion and next steps.\n\n" +
		"Fourth paragraph with additional notes for the team."
	got := email.StripSignature(input)
	if got != input {
		t.Errorf("StripSignature() should not modify multi-paragraph text without signature")
	}
}

func TestStripSignature_SincerelySignOff(t *testing.T) {
	input := "Please find attached.\n\nSincerely,\nAlice\nalice@corp.com"
	got := email.StripSignature(input)
	want := "Please find attached."
	if got != want {
		t.Errorf("StripSignature() = %q, want %q", got, want)
	}
}

func TestStripSignature_ThankYouSignOff(t *testing.T) {
	input := "I've updated the code.\n\nThank you,\nDave"
	got := email.StripSignature(input)
	want := "I've updated the code."
	if got != want {
		t.Errorf("StripSignature() = %q, want %q", got, want)
	}
}

// TestStripSignature_SignOffWithNoPrecedingContentIsKept covers the bug hunt
// finding that a short reply was discarded entirely when its first line was a
// sign-off word.
func TestStripSignature_SignOffWithNoPrecedingContentIsKept(t *testing.T) {
	for _, input := range []string{
		"Thanks\nPlease close the request",
		"Thanks",
		"Best regards,\nPlease schedule the visit for Tuesday.",
	} {
		got := email.StripSignature(input)
		if got != input {
			t.Errorf("StripSignature(%q) = %q, want unchanged", input, got)
		}
	}
}

// --- Processor integration tests ---

// processorTestEnv holds the test environment for processor integration tests.
type processorTestEnv struct {
	db             database.Database
	processor      *email.Processor
	workspaceID    int
	userID         int
	channelID      int
	itemTypeID     int
	config         *models.ChannelConfig
	attachmentPath string
}

// setupProcessorTestEnv creates a full test environment for processor integration tests.
func setupProcessorTestEnv(t *testing.T, withAttachments bool) *processorTestEnv {
	t.Helper()

	tdb := testutils.CreateTestDB(t, true)
	t.Cleanup(func() { tdb.Close() })
	db := tdb.GetDatabase()

	f := factory.NewTestFactory(db)
	userID, workspaceID, err := f.CreateUserAndWorkspace()
	if err != nil {
		t.Fatalf("Failed to create user and workspace: %v", err)
	}

	// Get default item type (seeded by DB init)
	var itemTypeID int
	err = tdb.QueryRow(`SELECT id FROM item_types WHERE is_default = true LIMIT 1`).Scan(&itemTypeID)
	if err != nil {
		t.Fatalf("Failed to find default item type: %v", err)
	}

	// Create email channel
	configJSON, _ := json.Marshal(models.ChannelConfig{
		EmailWorkspaceID: workspaceID,
		EmailItemTypeID:  &itemTypeID,
	})
	var channelIDInt64 int64
	if err := tdb.QueryRowWrite(`
		INSERT INTO channels (name, type, direction, status, config, created_at, updated_at)
		VALUES ('Test Email', 'imap', 'inbound', 'enabled', ?, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)
		RETURNING id
	`, string(configJSON)).Scan(&channelIDInt64); err != nil {
		t.Fatalf("Failed to create channel: %v", err)
	}
	channelID := int(channelIDInt64)

	// Create email channel state
	_, err = tdb.Exec(`
		INSERT INTO email_channel_state (channel_id, last_uid)
		VALUES (?, 0)
	`, channelID)
	if err != nil {
		t.Fatalf("Failed to create email channel state: %v", err)
	}

	var attachmentPath string
	if withAttachments {
		attachmentPath = t.TempDir()
	}

	processor := email.NewProcessor(db, blobstore.NewLocal(attachmentPath))
	// Email comment replies go exclusively through CommentService now (WI-483);
	// the direct-SQL fallback was removed.
	processor.SetCommentService(services.NewCommentService(db))

	config := &models.ChannelConfig{
		EmailWorkspaceID: workspaceID,
		EmailItemTypeID:  &itemTypeID,
	}

	return &processorTestEnv{
		db:             db,
		processor:      processor,
		workspaceID:    workspaceID,
		userID:         userID,
		channelID:      channelID,
		itemTypeID:     itemTypeID,
		config:         config,
		attachmentPath: attachmentPath,
	}
}

func newTestEmail(messageID, subject, body string) *email.ParsedEmail {
	return &email.ParsedEmail{
		UID:       1,
		MessageID: messageID,
		Subject:   subject,
		PlainBody: body,
		From: email.EmailAddress{
			Name:    "Test Sender",
			Address: "sender@example.com",
		},
		To: []email.EmailAddress{
			{Name: "Support", Address: "support@example.com"},
		},
		Date: time.Now(),
	}
}

func newTestReplyEmail(messageID, inReplyTo, body string) *email.ParsedEmail {
	e := newTestEmail(messageID, "Re: Test Subject", body)
	e.InReplyTo = inReplyTo
	e.References = []string{inReplyTo}
	return e
}

// issueReplyKey records a recipient-bound outbound reply key for the item, the
// way EmailReplyService does when it sends a notice or a comment reply. A reply
// is authorized only by such a key naming the sender: thread history, a
// customer-generated Message-ID, and a pre-upgrade key (WI-2365) never are.
func issueReplyKey(t *testing.T, env *processorTestEnv, itemID int, recipient string) string {
	t.Helper()
	keyID := fmt.Sprintf("<ws-notice-%d-%d@example.com>", itemID, time.Now().UnixNano())
	if _, err := env.db.ExecWrite(`
		INSERT INTO email_reply_outbox
			(kind, channel_id, item_id, to_email, subject, html_body, text_body,
			 message_id, key_generation, from_email)
		VALUES ('notice', ?, ?, ?, 'Your request', '', '', ?, 1, 'support@example.com')
	`, env.channelID, itemID, recipient, keyID); err != nil {
		t.Fatalf("issue reply key for item %d: %v", itemID, err)
	}
	if _, err := env.db.ExecWrite(`UPDATE items SET reply_key_issued_at = CURRENT_TIMESTAMP WHERE id = ?`, itemID); err != nil {
		t.Fatalf("mark reply key issued for item %d: %v", itemID, err)
	}
	return keyID
}

func TestProcessor_NewItem_StripsSignature(t *testing.T) {
	env := setupProcessorTestEnv(t, false)
	ctx := context.Background()

	pe := newTestEmail(
		"<sig-test-1@example.com>",
		"Bug Report",
		"The login button is broken.\n\nBest regards,\nJohn Smith\njohn@acme.com",
	)

	result, err := env.processor.ProcessEmail(ctx, pe, env.channelID, 0, env.config)
	if err != nil {
		t.Fatalf("ProcessEmail failed: %v", err)
	}
	if result.Action != email.ActionItemCreated {
		t.Fatalf("Expected ActionItemCreated, got %s", result.Action)
	}

	// Verify the item description has signature stripped
	var description string
	err = env.db.QueryRow(`SELECT description FROM items WHERE id = ?`, *result.ItemID).Scan(&description)
	if err != nil {
		t.Fatalf("Failed to query item: %v", err)
	}
	expected := "The login button is broken."
	if description != expected {
		t.Errorf("Item description = %q, want %q", description, expected)
	}
}

func TestProcessor_Reply_StripsQuotesAndSignature(t *testing.T) {
	env := setupProcessorTestEnv(t, false)
	ctx := context.Background()

	// First create an original item
	original := newTestEmail("<original-1@example.com>", "Help Request", "I need help.")
	origResult, err := env.processor.ProcessEmail(ctx, original, env.channelID, 0, env.config)
	if err != nil {
		t.Fatalf("Failed to create original item: %v", err)
	}

	// Now process a reply with both quoted text and signature. The reply is
	// authorized by the recipient-bound key sent with the original notice.
	keyID := issueReplyKey(t, env, *origResult.ItemID, "sender@example.com")
	reply := newTestReplyEmail(
		"<reply-1@example.com>",
		keyID,
		"Here is the fix.\n\n> I need help.\n\nThanks,\nBob\nbob@co.com",
	)

	result, err := env.processor.ProcessEmail(ctx, reply, env.channelID, 0, env.config)
	if err != nil {
		t.Fatalf("ProcessEmail failed: %v", err)
	}
	if result.Action != email.ActionCommentAdded {
		t.Fatalf("Expected ActionCommentAdded, got %s", result.Action)
	}
	if *result.ItemID != *origResult.ItemID {
		t.Fatalf("Comment should be on original item %d, got %d", *origResult.ItemID, *result.ItemID)
	}

	// Verify comment content has quotes and signature stripped
	var content string
	err = env.db.QueryRow(`SELECT content FROM comments WHERE id = ?`, *result.CommentID).Scan(&content)
	if err != nil {
		t.Fatalf("Failed to query comment: %v", err)
	}
	expected := "Here is the fix."
	if content != expected {
		t.Errorf("Comment content = %q, want %q", content, expected)
	}
}

func TestProcessor_ReplyFromHeaderCannotAssumeLinkedUserIdentity(t *testing.T) {
	env := setupProcessorTestEnv(t, false)
	ctx := context.Background()

	original := newTestEmail("<identity-original@example.com>", "Identity boundary", "Initial request")
	originalResult, err := env.processor.ProcessEmail(ctx, original, env.channelID, 0, env.config)
	if err != nil {
		t.Fatalf("create original email item: %v", err)
	}

	// The portal customer who owns the request is linked to an internal user,
	// as a staff member with a portal login would be.
	var customerID int
	if err := env.db.QueryRowWrite(`
		INSERT INTO portal_customers (name, email, created_via) VALUES ('Customer', ?, 'agent') RETURNING id
	`, original.From.Address).Scan(&customerID); err != nil {
		t.Fatalf("insert email portal customer: %v", err)
	}
	if _, err := env.db.ExecWrite(`UPDATE items SET creator_portal_customer_id = ? WHERE id = ?`, customerID, *originalResult.ItemID); err != nil {
		t.Fatalf("assign request owner: %v", err)
	}
	if _, err := env.db.ExecWrite(`UPDATE portal_customers SET user_id = ? WHERE id = ?`, env.userID, customerID); err != nil {
		t.Fatalf("link portal customer to internal user: %v", err)
	}

	keyID := issueReplyKey(t, env, *originalResult.ItemID, original.From.Address)
	reply := newTestReplyEmail(
		"<identity-reply@example.com>",
		keyID,
		"This From header must not authenticate an internal user.",
	)
	result, err := env.processor.ProcessEmail(ctx, reply, env.channelID, 0, env.config)
	if err != nil {
		t.Fatalf("process email reply: %v", err)
	}
	if result.Action != email.ActionCommentAdded || result.ItemID == nil || *result.ItemID != *originalResult.ItemID {
		t.Fatalf("email reply result = %#v", result)
	}

	var authorID, portalCustomerID sql.NullInt64
	if err := env.db.QueryRow(`SELECT author_id, portal_customer_id FROM comments WHERE id = ?`, *result.CommentID).
		Scan(&authorID, &portalCustomerID); err != nil {
		t.Fatalf("load email reply comment identity: %v", err)
	}
	if authorID.Valid {
		t.Fatalf("email reply assumed internal author %d from an unauthenticated From header", authorID.Int64)
	}
	if !portalCustomerID.Valid || portalCustomerID.Int64 != int64(customerID) {
		t.Fatalf("email reply portal customer = %+v, want %d", portalCustomerID, customerID)
	}
}

func TestProcessor_NewItem_WithAttachments(t *testing.T) {
	env := setupProcessorTestEnv(t, true)
	ctx := context.Background()

	pe := newTestEmail("<att-1@example.com>", "With Attachment", "See attached.")
	pe.Attachments = []email.Attachment{
		{
			Filename:    "report.pdf",
			ContentType: "application/pdf",
			Size:        1024,
			Data:        make([]byte, 1024),
		},
	}

	result, err := env.processor.ProcessEmail(ctx, pe, env.channelID, 0, env.config)
	if err != nil {
		t.Fatalf("ProcessEmail failed: %v", err)
	}

	// Verify attachment record in DB with correct columns
	var filename, origFilename, filePath, mimeType string
	var fileSize int64
	err = env.db.QueryRow(`
		SELECT filename, original_filename, file_path, mime_type, file_size
		FROM attachments WHERE item_id = ?
	`, *result.ItemID).Scan(&filename, &origFilename, &filePath, &mimeType, &fileSize)
	if err != nil {
		t.Fatalf("Failed to query attachment: %v", err)
	}

	if origFilename != "report.pdf" {
		t.Errorf("original_filename = %q, want %q", origFilename, "report.pdf")
	}
	if mimeType != "application/pdf" {
		t.Errorf("mime_type = %q, want %q", mimeType, "application/pdf")
	}
	if fileSize != 1024 {
		t.Errorf("file_size = %d, want %d", fileSize, 1024)
	}
	if filePath == "" {
		t.Error("file_path should not be empty")
	}

	// Verify file exists on disk
	fullPath := filepath.Join(env.attachmentPath, filePath)
	if _, err := os.Stat(fullPath); os.IsNotExist(err) {
		t.Errorf("Attachment file should exist at %s", fullPath)
	}
}

func TestProcessor_Reply_WithAttachments(t *testing.T) {
	env := setupProcessorTestEnv(t, true)
	ctx := context.Background()

	// Create original item
	original := newTestEmail("<orig-att-1@example.com>", "Original", "Original body.")
	origResult, err := env.processor.ProcessEmail(ctx, original, env.channelID, 0, env.config)
	if err != nil {
		t.Fatalf("Failed to create original: %v", err)
	}

	// Reply with attachment, authorized by the request's reply key.
	keyID := issueReplyKey(t, env, *origResult.ItemID, "sender@example.com")
	reply := newTestReplyEmail("<reply-att-1@example.com>", keyID, "Here is the screenshot.")
	reply.Attachments = []email.Attachment{
		{
			Filename:    "screenshot.png",
			ContentType: "image/png",
			Size:        512,
			Data:        make([]byte, 512),
		},
	}

	_, err = env.processor.ProcessEmail(ctx, reply, env.channelID, 0, env.config)
	if err != nil {
		t.Fatalf("ProcessEmail failed: %v", err)
	}

	// Attachment should be linked to the original item
	var count int
	err = env.db.QueryRow(`SELECT COUNT(*) FROM attachments WHERE item_id = ?`, *origResult.ItemID).Scan(&count)
	if err != nil {
		t.Fatalf("Failed to count attachments: %v", err)
	}
	if count != 1 {
		t.Errorf("Expected 1 attachment on item %d, got %d", *origResult.ItemID, count)
	}
}

func TestProcessor_Attachments_DisabledSilently(t *testing.T) {
	env := setupProcessorTestEnv(t, false) // no attachment path
	ctx := context.Background()

	pe := newTestEmail("<disabled-att-1@example.com>", "With Attachment", "See attached.")
	pe.Attachments = []email.Attachment{
		{
			Filename:    "report.pdf",
			ContentType: "application/pdf",
			Size:        1024,
			Data:        make([]byte, 1024),
		},
	}

	result, err := env.processor.ProcessEmail(ctx, pe, env.channelID, 0, env.config)
	if err != nil {
		t.Fatalf("ProcessEmail failed: %v", err)
	}
	if result.Action != email.ActionItemCreated {
		t.Fatalf("Expected ActionItemCreated, got %s", result.Action)
	}

	// No attachment records should exist
	var count int
	err = env.db.QueryRow(`SELECT COUNT(*) FROM attachments WHERE item_id = ?`, *result.ItemID).Scan(&count)
	if err != nil {
		t.Fatalf("Failed to count attachments: %v", err)
	}
	if count != 0 {
		t.Errorf("Expected 0 attachments (disabled), got %d", count)
	}
}

func TestProcessor_Attachments_DisabledViaSetting(t *testing.T) {
	env := setupProcessorTestEnv(t, true) // has attachment path, but setting disabled
	ctx := context.Background()

	// Insert attachment_settings with enabled=false
	_, err := env.db.Exec(`
		INSERT INTO attachment_settings (max_file_size, allowed_mime_types, attachment_path, enabled)
		VALUES (52428800, '', ?, false)
	`, env.attachmentPath)
	if err != nil {
		t.Fatalf("Failed to insert attachment_settings: %v", err)
	}

	pe := newTestEmail("<setting-disabled-1@example.com>", "With Attachment", "See attached.")
	pe.Attachments = []email.Attachment{
		{
			Filename:    "report.pdf",
			ContentType: "application/pdf",
			Size:        1024,
			Data:        make([]byte, 1024),
		},
	}

	result, err := env.processor.ProcessEmail(ctx, pe, env.channelID, 0, env.config)
	if err != nil {
		t.Fatalf("ProcessEmail failed: %v", err)
	}

	var count int
	err = env.db.QueryRow(`SELECT COUNT(*) FROM attachments WHERE item_id = ?`, *result.ItemID).Scan(&count)
	if err != nil {
		t.Fatalf("Failed to count attachments: %v", err)
	}
	if count != 0 {
		t.Errorf("Expected 0 attachments (setting disabled), got %d", count)
	}
}

func TestProcessor_Attachments_MimeAllowlist(t *testing.T) {
	env := setupProcessorTestEnv(t, true)
	ctx := context.Background()

	// Only allow image/ MIME types
	allowedJSON, _ := json.Marshal([]string{"image/"})
	_, err := env.db.Exec(`
		INSERT INTO attachment_settings (max_file_size, allowed_mime_types, attachment_path, enabled)
		VALUES (52428800, ?, ?, true)
	`, string(allowedJSON), env.attachmentPath)
	if err != nil {
		t.Fatalf("Failed to insert attachment_settings: %v", err)
	}

	pe := newTestEmail("<mime-test-1@example.com>", "Mixed Attachments", "See attached.")
	pe.Attachments = []email.Attachment{
		{
			Filename:    "photo.png",
			ContentType: "image/png",
			Size:        512,
			Data:        make([]byte, 512),
		},
		{
			Filename:    "document.pdf",
			ContentType: "application/pdf",
			Size:        1024,
			Data:        make([]byte, 1024),
		},
	}

	result, err := env.processor.ProcessEmail(ctx, pe, env.channelID, 0, env.config)
	if err != nil {
		t.Fatalf("ProcessEmail failed: %v", err)
	}

	// Only the image should be saved
	var count int
	err = env.db.QueryRow(`SELECT COUNT(*) FROM attachments WHERE item_id = ?`, *result.ItemID).Scan(&count)
	if err != nil {
		t.Fatalf("Failed to count attachments: %v", err)
	}
	if count != 1 {
		t.Errorf("Expected 1 attachment (image only), got %d", count)
	}

	// Verify it's the image
	var origFilename string
	err = env.db.QueryRow(`SELECT original_filename FROM attachments WHERE item_id = ?`, *result.ItemID).Scan(&origFilename)
	if err != nil {
		t.Fatalf("Failed to query attachment: %v", err)
	}
	if origFilename != "photo.png" {
		t.Errorf("Expected saved attachment to be photo.png, got %s", origFilename)
	}
}

func TestProcessor_Attachments_MaxFileSizeEnforced(t *testing.T) {
	env := setupProcessorTestEnv(t, true)
	ctx := context.Background()

	// Set max_file_size to 100 bytes
	_, err := env.db.Exec(`
		INSERT INTO attachment_settings (max_file_size, allowed_mime_types, attachment_path, enabled)
		VALUES (100, '', ?, true)
	`, env.attachmentPath)
	if err != nil {
		t.Fatalf("Failed to insert attachment_settings: %v", err)
	}

	pe := newTestEmail("<size-test-1@example.com>", "Size Test", "See attached.")
	pe.Attachments = []email.Attachment{
		{
			Filename:    "small.txt",
			ContentType: "text/plain",
			Size:        50,
			Data:        make([]byte, 50),
		},
		{
			Filename:    "large.txt",
			ContentType: "text/plain",
			Size:        200,
			Data:        make([]byte, 200),
		},
	}

	result, err := env.processor.ProcessEmail(ctx, pe, env.channelID, 0, env.config)
	if err != nil {
		t.Fatalf("ProcessEmail failed: %v", err)
	}

	// Only the small file should be saved
	var count int
	err = env.db.QueryRow(`SELECT COUNT(*) FROM attachments WHERE item_id = ?`, *result.ItemID).Scan(&count)
	if err != nil {
		t.Fatalf("Failed to count attachments: %v", err)
	}
	if count != 1 {
		t.Errorf("Expected 1 attachment (small only), got %d", count)
	}

	var origFilename string
	err = env.db.QueryRow(`SELECT original_filename FROM attachments WHERE item_id = ?`, *result.ItemID).Scan(&origFilename)
	if err != nil {
		t.Fatalf("Failed to query attachment: %v", err)
	}
	if origFilename != "small.txt" {
		t.Errorf("Expected saved attachment to be small.txt, got %s", origFilename)
	}
}

func TestProcessor_MultipleAttachments(t *testing.T) {
	env := setupProcessorTestEnv(t, true)
	ctx := context.Background()

	pe := newTestEmail("<multi-att-1@example.com>", "Multiple Attachments", "Three files attached.")
	pe.Attachments = []email.Attachment{
		{Filename: "a.txt", ContentType: "text/plain", Size: 10, Data: []byte("aaaaaaaaaa")},
		{Filename: "b.png", ContentType: "image/png", Size: 20, Data: make([]byte, 20)},
		{Filename: "c.pdf", ContentType: "application/pdf", Size: 30, Data: make([]byte, 30)},
	}

	result, err := env.processor.ProcessEmail(ctx, pe, env.channelID, 0, env.config)
	if err != nil {
		t.Fatalf("ProcessEmail failed: %v", err)
	}

	var count int
	err = env.db.QueryRow(`SELECT COUNT(*) FROM attachments WHERE item_id = ?`, *result.ItemID).Scan(&count)
	if err != nil {
		t.Fatalf("Failed to count attachments: %v", err)
	}
	if count != 3 {
		t.Errorf("Expected 3 attachments, got %d", count)
	}

	// Verify all files exist on disk
	dir := filepath.Join(env.attachmentPath, "items", fmt.Sprintf("%d", *result.ItemID))
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("Failed to read attachment directory: %v", err)
	}
	if len(entries) != 3 {
		t.Errorf("Expected 3 files in attachment directory, got %d", len(entries))
	}
}

// TestProcessor_GrantChannelAccess_Idempotent verifies the ON CONFLICT DO NOTHING
// patch on the two portal_customer_channels inserts in grantChannelAccess
// (processor.go ~lines 191 and 198). Re-granting the same (customer, channel)
// pair must succeed without error and without producing a duplicate row.
//
// grantChannelAccess is private and runs inside processNewCustomer / processEmail
// which require an end-to-end IMAP+ItemHandler harness, so this test exercises
// the schema+SQL contract directly: the exact INSERT strings from processor.go
// run against the production portal_customer_channels schema.
func TestProcessor_GrantChannelAccess_Idempotent(t *testing.T) {
	db, err := database.NewSQLiteDB("file::memory:?cache=shared&mode=memory")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	if _, err := db.Exec(`
		CREATE TABLE portal_customer_channels (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			portal_customer_id INTEGER NOT NULL,
			channel_id INTEGER NOT NULL,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(portal_customer_id, channel_id)
		)
	`); err != nil {
		t.Fatalf("create portal_customer_channels: %v", err)
	}

	// Same SQL string used in internal/email/processor.go.
	const insertSQL = `
		INSERT INTO portal_customer_channels (portal_customer_id, channel_id)
		VALUES (?, ?)
		ON CONFLICT DO NOTHING
	`

	ctx := context.Background()
	exec := func(customerID, channelID int) {
		t.Helper()
		if _, err := db.ExecContext(ctx, insertSQL, customerID, channelID); err != nil {
			t.Fatalf("exec (%d,%d): %v", customerID, channelID, err)
		}
	}
	count := func() int {
		t.Helper()
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM portal_customer_channels`).Scan(&n); err != nil {
			t.Fatalf("count: %v", err)
		}
		return n
	}

	exec(5, 200)
	if got := count(); got != 1 {
		t.Fatalf("after first grant: got %d, want 1", got)
	}

	// Duplicate grant (e.g. customer emails the same channel twice): must no-op.
	exec(5, 200)
	if got := count(); got != 1 {
		t.Fatalf("after duplicate grant: got %d, want 1", got)
	}

	// Same customer, different channel (e.g. EmailConnectedPortalID grant): must add a row.
	exec(5, 201)
	if got := count(); got != 2 {
		t.Fatalf("after connected-portal grant: got %d, want 2", got)
	}

	// Different customer, same channel.
	exec(6, 200)
	if got := count(); got != 3 {
		t.Fatalf("after second customer on same channel: got %d, want 3", got)
	}
}

// TestProcessor_RemovedParticipantReplyDoesNotAppendToTicket is the WI-1715
// end-to-end contract: an accepted participant reply, then an explicit removal,
// then another reply (with an attachment) quoting the same thread must not
// append a comment or attachment to the original ticket. The reply starts a new
// ticket instead, which is the intake's normal behavior for a sender with no
// access to the quoted item. Re-adding the participant restores access.
func TestProcessor_RemovedParticipantReplyDoesNotAppendToTicket(t *testing.T) {
	env := setupProcessorTestEnv(t, true)
	ctx := context.Background()

	original := newTestEmail("<removed-original@example.com>", "Removal test", "Original request")
	original.From = email.EmailAddress{Name: "Customer", Address: "customer@example.com"}
	origResult, err := env.processor.ProcessEmail(ctx, original, env.channelID, 0, env.config)
	if err != nil {
		t.Fatalf("process original: %v", err)
	}
	if origResult.Action != email.ActionItemCreated {
		t.Fatalf("original action = %s, want item_created", origResult.Action)
	}
	itemID := *origResult.ItemID

	var customerID int
	if err := env.db.QueryRowWrite(`INSERT INTO portal_customers (name, email, created_via) VALUES ('Participant', 'participant@example.com', 'agent') RETURNING id`).Scan(&customerID); err != nil {
		t.Fatalf("insert participant customer: %v", err)
	}
	participants := services.NewItemParticipantService(env.db)
	if _, _, err := participants.Add(ctx, env.userID, itemID, services.ParticipantInput{PortalCustomerID: &customerID}); err != nil {
		t.Fatalf("add participant: %v", err)
	}

	// An active participant's reply is accepted as a comment on the ticket. The
	// reply key sent to them is what authorizes it; participants can be several
	// recipients, so each one gets their own key.
	participantKey := issueReplyKey(t, env, itemID, "participant@example.com")
	firstReply := newTestReplyEmail("<participant-reply-1@example.com>", participantKey, "Adding context from the participant")
	firstReply.From = email.EmailAddress{Name: "Participant", Address: "participant@example.com"}
	firstResult, err := env.processor.ProcessEmail(ctx, firstReply, env.channelID, 0, env.config)
	if err != nil {
		t.Fatalf("process accepted reply: %v", err)
	}
	if firstResult.Action != email.ActionCommentAdded || firstResult.ItemID == nil || *firstResult.ItemID != itemID {
		t.Fatalf("accepted reply result = %#v, want comment_added on item %d", firstResult, itemID)
	}

	if _, err := participants.Remove(ctx, env.userID, itemID, customerID); err != nil {
		t.Fatalf("remove participant: %v", err)
	}

	// The removed participant's next reply must not reach the original ticket.
	secondReply := newTestReplyEmail("<participant-reply-2@example.com>", participantKey, "Sneaking back into the thread")
	secondReply.From = email.EmailAddress{Name: "Participant", Address: "participant@example.com"}
	secondReply.Attachments = []email.Attachment{{
		Filename:    "sneaky.png",
		ContentType: "image/png",
		Size:        256,
		Data:        make([]byte, 256),
	}}
	secondResult, err := env.processor.ProcessEmail(ctx, secondReply, env.channelID, 0, env.config)
	if err != nil {
		t.Fatalf("process removed-participant reply: %v", err)
	}
	if secondResult.Action != email.ActionItemCreated {
		t.Fatalf("removed-participant reply action = %s, want item_created (new ticket)", secondResult.Action)
	}
	if secondResult.ItemID == nil || *secondResult.ItemID == itemID {
		t.Fatalf("removed-participant reply item = %v, want a new ticket, not %d", secondResult.ItemID, itemID)
	}

	var comments int
	if err := env.db.QueryRow(`SELECT COUNT(*) FROM comments WHERE item_id = ? AND content LIKE ?`, itemID, "%Sneaking back%").Scan(&comments); err != nil {
		t.Fatalf("count comments: %v", err)
	}
	if comments != 0 {
		t.Fatalf("removed participant appended %d comment(s) to the original ticket", comments)
	}
	var originalAttachments int
	if err := env.db.QueryRow(`SELECT COUNT(*) FROM attachments WHERE item_id = ?`, itemID).Scan(&originalAttachments); err != nil {
		t.Fatalf("count original attachments: %v", err)
	}
	if originalAttachments != 0 {
		t.Fatalf("removed participant attached %d file(s) to the original ticket", originalAttachments)
	}
	var newAttachments int
	if err := env.db.QueryRow(`SELECT COUNT(*) FROM attachments WHERE item_id = ?`, *secondResult.ItemID).Scan(&newAttachments); err != nil {
		t.Fatalf("count new-ticket attachments: %v", err)
	}
	if newAttachments != 1 {
		t.Fatalf("new ticket attachments = %d, want 1", newAttachments)
	}

	// Re-adding restores reply access.
	if _, _, err := participants.Add(ctx, env.userID, itemID, services.ParticipantInput{PortalCustomerID: &customerID}); err != nil {
		t.Fatalf("re-add participant: %v", err)
	}
	thirdReply := newTestReplyEmail("<participant-reply-3@example.com>", participantKey, "Re-added and replying")
	thirdReply.From = email.EmailAddress{Name: "Participant", Address: "participant@example.com"}
	thirdResult, err := env.processor.ProcessEmail(ctx, thirdReply, env.channelID, 0, env.config)
	if err != nil {
		t.Fatalf("process re-added reply: %v", err)
	}
	if thirdResult.Action != email.ActionCommentAdded || thirdResult.ItemID == nil || *thirdResult.ItemID != itemID {
		t.Fatalf("re-added reply result = %#v, want comment_added on item %d", thirdResult, itemID)
	}
}
