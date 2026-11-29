//go:build test

package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"windshift/internal/models"
	"windshift/internal/services"
	"windshift/internal/testutils"
)

// teamsWebhookRig builds a WebhookHandler wired only for the Teams endpoint.
// The real TeamsSyncService runs against the test database with a nil provider:
// ingress needs no Graph call, and an outbound attempt would fail loudly, which
// is what the tests want.
func teamsWebhookRig(t *testing.T) (*WebhookHandler, *testutils.TestDB, int, testutils.TestDataSet) {
	t.Helper()
	tdb := testutils.CreateTestDB(t, true)
	t.Cleanup(func() { tdb.Close() })
	data := tdb.SeedTestData(t)

	h := &WebhookHandler{db: tdb.GetDatabase()}
	h.SetTeamsSync(services.NewTeamsSyncService(tdb.GetDatabase(), nil))

	cfg := models.ChannelConfig{
		TeamsTeamID:        "team-1",
		TeamsChannelID:     "19:chan@thread.tacv2",
		TeamsWorkspaceID:   data.WorkspaceID,
		TeamsWebhookSecret: "s3cret",
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal channel config: %v", err)
	}
	var channelID int
	if err := tdb.QueryRowWrite(`
		INSERT INTO channels (name, type, direction, status, config)
		VALUES ('Teams', 'teams', 'inbound', 'enabled', ?) RETURNING id`, string(raw)).Scan(&channelID); err != nil {
		t.Fatalf("insert teams channel: %v", err)
	}
	return h, tdb, channelID, data
}

// postTeamsWebhook drives the handler through a real ServeMux so the
// {channelId} path value is populated exactly as it is in production.
func postTeamsWebhook(t *testing.T, h *WebhookHandler, channelID int, secret, body string) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/teams/webhook/{channelId}", h.HandleTeamsWebhook)

	req := httptest.NewRequest(http.MethodPost, "/api/teams/webhook/"+strconv.Itoa(channelID), strings.NewReader(body))
	if secret != "" {
		req.Header.Set("X-Windshift-Teams-Secret", secret)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

// TestTeamsWebhookRejectsBadSecret pins the only thing standing between the
// public internet and ticket creation. An unauthenticated endpoint that opens
// tickets is an open door, and an empty stored secret must not mean "accept".
func TestTeamsWebhookRejectsBadSecret(t *testing.T) {
	h, tdb, channelID, data := teamsWebhookRig(t)
	body := `{"messages":[{"id":"m1","body":"<p>hi</p>","author":"Ada"}]}`

	for name, secret := range map[string]string{
		"missing": "",
		"wrong":   "not-the-secret",
	} {
		t.Run(name, func(t *testing.T) {
			rec := postTeamsWebhook(t, h, channelID, secret, body)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401", rec.Code)
			}
		})
	}

	var itemCount int
	if err := tdb.QueryRow(`SELECT COUNT(*) FROM items WHERE workspace_id = ?`, data.WorkspaceID).Scan(&itemCount); err != nil {
		t.Fatalf("count items: %v", err)
	}
	if itemCount != 0 {
		t.Fatalf("got %d tickets from rejected requests, want 0", itemCount)
	}
}

// TestTeamsWebhookRejectsUnknownChannel pins that the channel id in the path is
// scoped: a valid secret for one channel must not open tickets in another.
func TestTeamsWebhookRejectsUnknownChannel(t *testing.T) {
	h, _, _, _ := teamsWebhookRig(t)
	rec := postTeamsWebhook(t, h, 999999, "s3cret", `{"messages":[]}`)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 for an unknown channel", rec.Code)
	}
}

// TestTeamsWebhookCreatesTicketAndComment pins the end-to-end ingress path: an
// authenticated delivery of a root post and its reply produces one ticket with
// one comment.
func TestTeamsWebhookCreatesTicketAndComment(t *testing.T) {
	h, tdb, channelID, data := teamsWebhookRig(t)
	body := `{"messages":[
		{"id":"m1","body":"<p>root post</p>","author":"Ada"},
		{"id":"m2","replyToId":"m1","body":"<p>a reply</p>","author":"Grace"}
	]}`

	rec := postTeamsWebhook(t, h, channelID, "s3cret", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"processed":2`) {
		t.Errorf("body = %s, want processed:2", rec.Body.String())
	}

	var itemCount int
	if err := tdb.QueryRow(`SELECT COUNT(*) FROM items WHERE workspace_id = ?`, data.WorkspaceID).Scan(&itemCount); err != nil {
		t.Fatalf("count items: %v", err)
	}
	if itemCount != 1 {
		t.Fatalf("got %d tickets, want 1", itemCount)
	}
	var commentCount int
	if err := tdb.QueryRow(`
		SELECT COUNT(*) FROM comments
		WHERE item_id = (SELECT ticket_id FROM teams_ticket_mapping WHERE teams_message_id = 'm1')`).Scan(&commentCount); err != nil {
		t.Fatalf("count comments: %v", err)
	}
	if commentCount != 1 {
		t.Fatalf("got %d comments, want 1", commentCount)
	}
}

// TestTeamsWebhookRejectsOversizedBody keeps a hostile relay from making the
// server buffer an unbounded payload.
func TestTeamsWebhookRejectsOversizedBody(t *testing.T) {
	h, _, channelID, _ := teamsWebhookRig(t)
	huge := `{"messages":[{"id":"m1","body":"` + strings.Repeat("x", 2<<20) + `"}]}`

	rec := postTeamsWebhook(t, h, channelID, "s3cret", huge)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 for an oversized body", rec.Code)
	}
}

// TestTeamsWebhookRejectsEmptyStoredSecret pins the other half of the door:
// a channel row with no secret must reject every presentation, including an
// empty one. Constant-time compare of two empty strings would otherwise succeed.
func TestTeamsWebhookRejectsEmptyStoredSecret(t *testing.T) {
	tdb := testutils.CreateTestDB(t, true)
	t.Cleanup(func() { tdb.Close() })
	data := tdb.SeedTestData(t)

	h := &WebhookHandler{db: tdb.GetDatabase()}
	h.SetTeamsSync(services.NewTeamsSyncService(tdb.GetDatabase(), nil))
	raw, err := json.Marshal(models.ChannelConfig{
		TeamsTeamID:      "team-1",
		TeamsChannelID:   "19:chan@thread.tacv2",
		TeamsWorkspaceID: data.WorkspaceID,
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var channelID int
	if err := tdb.QueryRowWrite(`
		INSERT INTO channels (name, type, direction, status, config)
		VALUES ('Teams', 'teams', 'inbound', 'enabled', ?) RETURNING id`, string(raw)).Scan(&channelID); err != nil {
		t.Fatalf("insert channel: %v", err)
	}

	body := `{"messages":[{"id":"m1","body":"<p>hi</p>","author":"Ada"}]}`
	for _, secret := range []string{"", "s3cret"} {
		rec := postTeamsWebhook(t, h, channelID, secret, body)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("secret %q: status = %d, want 401", secret, rec.Code)
		}
	}
	var itemCount int
	if err := tdb.QueryRow(`SELECT COUNT(*) FROM items WHERE workspace_id = ?`, data.WorkspaceID).Scan(&itemCount); err != nil {
		t.Fatalf("count items: %v", err)
	}
	if itemCount != 0 {
		t.Fatalf("got %d tickets from an unsecreted channel, want 0", itemCount)
	}
}

// TestTeamsWebhookAcceptsBasicAuth pins the documented alternate credential.
// A relay that cannot set a custom header authenticates as user "teams".
func TestTeamsWebhookAcceptsBasicAuth(t *testing.T) {
	h, tdb, channelID, data := teamsWebhookRig(t)
	body := `{"messages":[{"id":"basic-1","body":"<p>via basic</p>","author":"Ada"}]}`

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/teams/webhook/{channelId}", h.HandleTeamsWebhook)
	req := httptest.NewRequest(http.MethodPost, "/api/teams/webhook/"+strconv.Itoa(channelID), strings.NewReader(body))
	req.SetBasicAuth("teams", "s3cret")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var itemCount int
	if err := tdb.QueryRow(`SELECT COUNT(*) FROM items WHERE workspace_id = ?`, data.WorkspaceID).Scan(&itemCount); err != nil {
		t.Fatalf("count items: %v", err)
	}
	if itemCount != 1 {
		t.Fatalf("got %d tickets, want 1", itemCount)
	}
}

// TestTeamsWebhookPartialFailureRetries pins the relay contract: one bad message
// must not hide behind a 200, or the relay will not retry it. The good message
// still lands, and the retry is idempotent.
func TestTeamsWebhookPartialFailureRetries(t *testing.T) {
	h, tdb, channelID, data := teamsWebhookRig(t)
	body := `{"messages":[
		{"id":"","body":"<p>no id</p>","author":"Ada"},
		{"id":"ok-1","body":"<p>landed</p>","author":"Ada"}
	]}`

	rec := postTeamsWebhook(t, h, channelID, "s3cret", body)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 so the relay retries: %s", rec.Code, rec.Body.String())
	}
	var itemCount int
	if err := tdb.QueryRow(`SELECT COUNT(*) FROM items WHERE workspace_id = ?`, data.WorkspaceID).Scan(&itemCount); err != nil {
		t.Fatalf("count items: %v", err)
	}
	if itemCount != 1 {
		t.Fatalf("got %d tickets, want the valid message kept and the empty id dropped", itemCount)
	}
}

// TestTeamsWebhookUnconfigured pins that a process without the sync service
// refuses the request instead of panicking or accepting it.
func TestTeamsWebhookUnconfigured(t *testing.T) {
	rec := postTeamsWebhook(t, &WebhookHandler{}, 1, "s3cret", `{"messages":[]}`)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
}
