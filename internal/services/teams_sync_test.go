//go:build test

package services

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"

	"windshift/internal/models"
	"windshift/internal/repository"
	"windshift/internal/teams"
	"windshift/internal/testutils"
)

// fakeTeamsSource records posts and replays a scripted message list so the sync
// can be exercised without Graph.
type fakeTeamsSource struct {
	mu         sync.Mutex
	messages   []teams.Message
	checkpoint string
	posted     []fakeTeamsPost
	postErr    error
	fetchErr   error
	closed     int
}

type fakeTeamsPost struct {
	ReplyToID string
	BodyHTML  string
}

func (f *fakeTeamsSource) Open(context.Context, teams.ChannelRef) error { return nil }

func (f *fakeTeamsSource) Fetch(context.Context, string, int) (teams.Batch, error) {
	if f.fetchErr != nil {
		return teams.Batch{}, f.fetchErr
	}
	return teams.Batch{Messages: f.messages, Checkpoint: f.checkpoint}, nil
}

func (f *fakeTeamsSource) Post(_ context.Context, replyToID, bodyHTML string) (teams.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.postErr != nil {
		return teams.Message{}, f.postErr
	}
	f.posted = append(f.posted, fakeTeamsPost{ReplyToID: replyToID, BodyHTML: bodyHTML})
	return teams.Message{Ref: "posted", BodyHTML: bodyHTML, ReplyToID: replyToID}, nil
}

func (f *fakeTeamsSource) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed++
	return nil
}

func (f *fakeTeamsSource) posts() []fakeTeamsPost {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeTeamsPost(nil), f.posted...)
}

// fakeTeamsProvider hands out one fake source and records the config it was
// asked to open, so a test can prove the channel row's credentials were used.
type fakeTeamsProvider struct {
	mu         sync.Mutex
	source     *fakeTeamsSource
	openedWith models.ChannelConfig
	openedRef  teams.ChannelRef
	openErr    error
}

func (p *fakeTeamsProvider) OpenChannel(_ context.Context, cfg *models.ChannelConfig, ref teams.ChannelRef) (teams.Source, error) {
	if p.openErr != nil {
		return nil, p.openErr
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if cfg != nil {
		p.openedWith = *cfg
	}
	p.openedRef = ref
	return p.source, nil
}

// seedTeamsChannel inserts an inbound teams channel row and returns its id.
func seedTeamsChannel(t *testing.T, tdb *testutils.TestDB, workspaceID int, cfg models.ChannelConfig) int {
	t.Helper()
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal channel config: %v", err)
	}
	var id int
	err = tdb.QueryRowWrite(`
		INSERT INTO channels (name, type, direction, status, config)
		VALUES ('Teams', 'teams', 'inbound', 'enabled', ?) RETURNING id`, string(raw)).Scan(&id)
	if err != nil {
		t.Fatalf("insert teams channel: %v", err)
	}
	return id
}

func newTeamsSyncForTest(t *testing.T) (*TeamsSyncService, *testutils.TestDB, *fakeTeamsProvider, int, testutils.TestDataSet) {
	t.Helper()
	tdb := testutils.CreateTestDB(t, true)
	t.Cleanup(func() { tdb.Close() })
	data := tdb.SeedTestData(t)

	provider := &fakeTeamsProvider{source: &fakeTeamsSource{}}
	svc := NewTeamsSyncService(tdb.DB, provider)

	channelID := seedTeamsChannel(t, tdb, data.WorkspaceID, models.ChannelConfig{
		GraphTenantID:    "tenant-1",
		TeamsTeamID:      "team-1",
		TeamsChannelID:   "19:chan@thread.tacv2",
		TeamsWorkspaceID: data.WorkspaceID,
	})
	return svc, tdb, provider, channelID, data
}

// TestTeamsRootPostOpensTicket pins the primary direction: a root channel post
// opens exactly one ticket in the configured workspace, attributed to Teams.
func TestTeamsRootPostOpensTicket(t *testing.T) {
	svc, tdb, _, channelID, data := newTeamsSyncForTest(t)
	ctx := context.Background()

	err := svc.ProcessMessage(ctx, channelID, teams.Message{
		Ref:       "teams-root-1",
		BodyHTML:  "<p>Printer on floor 3 is jammed</p>",
		Author:    "Ada Lovelace",
		CreatedAt: "2026-11-28T09:00:00Z",
	})
	if err != nil {
		t.Fatalf("ProcessMessage: %v", err)
	}

	var title, description string
	var workspaceID int
	if err := tdb.QueryRow(`SELECT title, COALESCE(description, ''), workspace_id FROM items WHERE workspace_id = ?`,
		data.WorkspaceID).Scan(&title, &description, &workspaceID); err != nil {
		t.Fatalf("load created ticket: %v", err)
	}
	if !strings.Contains(title, "Printer on floor 3 is jammed") {
		t.Errorf("title = %q, want it to carry the post text", title)
	}
	if !strings.Contains(title, "Ada Lovelace") {
		t.Errorf("title = %q, want the Teams author attributed", title)
	}
	if workspaceID != data.WorkspaceID {
		t.Errorf("workspace_id = %d, want %d", workspaceID, data.WorkspaceID)
	}

	var mappedTicket int
	var isRoot bool
	if err := tdb.QueryRow(`SELECT ticket_id, is_root FROM teams_ticket_mapping
		WHERE tenant_id = 'tenant-1' AND group_id = 'team-1' AND channel_graph_id = '19:chan@thread.tacv2'
		  AND root_message_id = 'teams-root-1' AND message_id = 'teams-root-1'`).Scan(&mappedTicket, &isRoot); err != nil {
		t.Fatalf("mapping row missing: %v", err)
	}
	if !isRoot {
		t.Error("root post was not recorded as the thread root")
	}
}

// TestTeamsReplyAppendsComment pins that a reply lands on the ticket its root
// opened, not a new ticket: one Teams thread is one ticket.
func TestTeamsReplyAppendsComment(t *testing.T) {
	svc, tdb, _, channelID, data := newTeamsSyncForTest(t)
	ctx := context.Background()

	if err := svc.ProcessMessage(ctx, channelID, teams.Message{
		Ref: "teams-root", BodyHTML: "<p>root</p>", Author: "Ada",
	}); err != nil {
		t.Fatalf("root ProcessMessage: %v", err)
	}
	if err := svc.ProcessMessage(ctx, channelID, teams.Message{
		Ref: "teams-reply", ReplyToID: "teams-root",
		BodyHTML: "<p>a reply from Teams</p>", Author: "Grace",
	}); err != nil {
		t.Fatalf("reply ProcessMessage: %v", err)
	}

	var itemCount int
	if err := tdb.QueryRow(`SELECT COUNT(*) FROM items WHERE workspace_id = ?`, data.WorkspaceID).Scan(&itemCount); err != nil {
		t.Fatalf("count items: %v", err)
	}
	if itemCount != 1 {
		t.Fatalf("got %d tickets, want 1 (the reply must not open a ticket)", itemCount)
	}

	var content string
	if err := tdb.QueryRow(`SELECT content FROM comments WHERE item_id = ?`, mustTicketID(t, tdb, "teams-root")).Scan(&content); err != nil {
		t.Fatalf("load comment: %v", err)
	}
	if !strings.Contains(content, "a reply from Teams") {
		t.Errorf("comment = %q, want the reply body", content)
	}
	if !strings.Contains(content, "Grace") {
		t.Errorf("comment = %q, want the Teams author attributed", content)
	}
}

// TestTeamsWebhookReplayIsIdempotent pins the retry contract: the relay retries
// on a 5xx, so the same message id must never open a second ticket.
func TestTeamsWebhookReplayIsIdempotent(t *testing.T) {
	svc, tdb, _, channelID, data := newTeamsSyncForTest(t)
	ctx := context.Background()
	msg := teams.Message{Ref: "dup-1", BodyHTML: "<p>once</p>", Author: "Ada"}

	for i := range 3 {
		if err := svc.ProcessMessage(ctx, channelID, msg); err != nil {
			t.Fatalf("ProcessMessage #%d: %v", i+1, err)
		}
	}

	var itemCount int
	if err := tdb.QueryRow(`SELECT COUNT(*) FROM items WHERE workspace_id = ?`, data.WorkspaceID).Scan(&itemCount); err != nil {
		t.Fatalf("count items: %v", err)
	}
	if itemCount != 1 {
		t.Fatalf("got %d tickets after replay, want 1", itemCount)
	}
}

// TestTeamsOwnPostIsNotReingested pins the loop guard. A comment we mirrored
// into Teams comes back through the webhook; ingesting it would duplicate the
// comment inside Windshift on every round trip.
func TestTeamsOwnPostIsNotReingested(t *testing.T) {
	svc, tdb, _, channelID, data := newTeamsSyncForTest(t)
	ctx := context.Background()

	if err := svc.ProcessMessage(ctx, channelID, teams.Message{
		Ref: "root", BodyHTML: "<p>root</p>", Author: "Ada",
	}); err != nil {
		t.Fatalf("root: %v", err)
	}
	echo := teams.Message{
		Ref:       "echo",
		ReplyToID: "root",
		BodyHTML:  "<p>" + WindshiftTag + " Agent: on it</p>",
	}
	if err := svc.ProcessMessage(ctx, channelID, echo); err != nil {
		t.Fatalf("echo: %v", err)
	}

	var commentCount int
	if err := tdb.QueryRow(`SELECT COUNT(*) FROM comments WHERE item_id = ?`, mustTicketID(t, tdb, "root")).Scan(&commentCount); err != nil {
		t.Fatalf("count comments: %v", err)
	}
	if commentCount != 0 {
		t.Fatalf("got %d comments, want 0: the integration's own post must not be re-ingested", commentCount)
	}
	if _, exists, _ := svc.repo.GetTicketID(repository.TeamsThread{TenantID: "tenant-1", GroupID: "team-1", ChannelGraphID: "19:chan@thread.tacv2", RootMessageID: "echo", MessageID: "echo"}); exists {
		t.Error("echo message was mapped; it should have been dropped before mapping")
	}

	var itemCount int
	if err := tdb.QueryRow(`SELECT COUNT(*) FROM items WHERE workspace_id = ?`, data.WorkspaceID).Scan(&itemCount); err != nil {
		t.Fatalf("count items: %v", err)
	}
	if itemCount != 1 {
		t.Fatalf("got %d tickets, want 1", itemCount)
	}
}

// TestTeamsOrphanReplyOpensTicket pins the recovery path: a reply whose root was
// never ingested must not be dropped, because losing a customer message is
// worse than a slightly odd ticket.
func TestTeamsOrphanReplyOpensTicket(t *testing.T) {
	svc, tdb, _, channelID, data := newTeamsSyncForTest(t)
	ctx := context.Background()

	if err := svc.ProcessMessage(ctx, channelID, teams.Message{
		Ref: "orphan", ReplyToID: "unknown-root",
		BodyHTML: "<p>reply to a thread we never saw</p>", Author: "Grace",
	}); err != nil {
		t.Fatalf("ProcessMessage: %v", err)
	}

	var itemCount int
	if err := tdb.QueryRow(`SELECT COUNT(*) FROM items WHERE workspace_id = ?`, data.WorkspaceID).Scan(&itemCount); err != nil {
		t.Fatalf("count items: %v", err)
	}
	if itemCount != 1 {
		t.Fatalf("got %d tickets, want 1", itemCount)
	}
	var isRoot bool
	if err := tdb.QueryRow(`SELECT is_root FROM teams_ticket_mapping WHERE message_id = 'orphan'`).Scan(&isRoot); err != nil {
		t.Fatalf("mapping missing: %v", err)
	}
	if !isRoot {
		t.Error("orphan reply was not promoted to thread root")
	}
}

// TestTeamsCommentMirrorsIntoThread pins the outbound direction: a Windshift
// comment on a Teams-originated ticket is posted as a reply to the thread root
// with the loop tag, and a comment on any other ticket posts nothing.
// TestTeamsCommentMirrorsForEveryAuthor pins the multi-user case: several
// users commenting on one Teams-origin ticket each produce their own Teams
// reply, attributed to that author, and none is dropped or merged.
func TestTeamsCommentMirrorsForEveryAuthor(t *testing.T) {
	svc, tdb, provider, channelID, _ := newTeamsSyncForTest(t)
	ctx := context.Background()

	if err := svc.ProcessMessage(ctx, channelID, teams.Message{
		Ref: "multi-root", BodyHTML: "<p>multi</p>", Author: "Ada",
	}); err != nil {
		t.Fatalf("root: %v", err)
	}
	ticketID := mustTicketID(t, tdb, "multi-root")
	if _, err := tdb.ExecWrite(`UPDATE channels SET direction = 'both' WHERE id = ?`, channelID); err != nil {
		t.Fatalf("update channel: %v", err)
	}

	users := make(map[int]string)
	for _, name := range []string{"Ada", "Bob", "Cleo", "Dan"} {
		users[testutils.InsertID(t, tdb.DB,
			`INSERT INTO users (username, email, first_name, last_name, password_hash) VALUES (?, ?, ?, 'User', 'x')`,
			strings.ToLower(name), strings.ToLower(name)+"@example.com", name)] = name
	}

	userBody := make(map[int]string, len(users))
	for id := range users {
		userBody[id] = "note from user " + strconv.Itoa(id)
	}

	var wg sync.WaitGroup
	errs := make(chan error, len(users))
	for id := range users {
		wg.Add(1)
		go func(authorID int) {
			defer wg.Done()
			errs <- svc.PostComment(ctx, ticketID, authorID, userBody[authorID])
		}(id)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("PostComment: %v", err)
		}
	}

	posts := provider.source.posts()
	if len(posts) != len(users) {
		t.Fatalf("got %d Teams posts, want one per user (%d)", len(posts), len(users))
	}
	bodyByName := make(map[string]string, len(users))
	for id, name := range users {
		bodyByName[name] = userBody[id]
	}
	for _, name := range users {
		found := false
		for _, post := range posts {
			if strings.Contains(post.BodyHTML, name+" ") && post.ReplyToID == "multi-root" && strings.Contains(post.BodyHTML, bodyByName[name]) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("no Teams reply attributed to %s; posts = %+v", name, posts)
		}
	}
}

func TestTeamsCommentMirrorsIntoThread(t *testing.T) {
	svc, tdb, provider, channelID, data := newTeamsSyncForTest(t)
	ctx := context.Background()

	if err := svc.ProcessMessage(ctx, channelID, teams.Message{
		Ref: "root", BodyHTML: "<p>root</p>", Author: "Ada",
	}); err != nil {
		t.Fatalf("root: %v", err)
	}
	ticketID := mustTicketID(t, tdb, "root")

		// Mirroring needs a channel that sends; the default fixture is inbound only.
	if _, err := tdb.ExecWrite(`UPDATE channels SET direction = 'both' WHERE id = ?`, channelID); err != nil {
		t.Fatalf("update channel: %v", err)
	}
if err := svc.PostComment(ctx, ticketID, data.UserID, "we are looking into it"); err != nil {
		t.Fatalf("PostComment: %v", err)
	}
	posts := provider.source.posts()
	if len(posts) != 1 {
		t.Fatalf("got %d Teams posts, want 1", len(posts))
	}
	if posts[0].ReplyToID != "root" {
		t.Errorf("posted to %q, want the thread root", posts[0].ReplyToID)
	}
	if !strings.Contains(posts[0].BodyHTML, WindshiftTag) {
		t.Errorf("posted body %q lacks the loop tag", posts[0].BodyHTML)
	}
	if !strings.Contains(posts[0].BodyHTML, "we are looking into it") {
		t.Errorf("posted body %q lacks the comment", posts[0].BodyHTML)
	}
	if provider.openedRef.TeamID != "team-1" || provider.openedRef.ChannelID != "19:chan@thread.tacv2" {
		t.Errorf("opened ref = %+v, want the channel row's team/channel ids", provider.openedRef)
	}
	if provider.source.closed != 1 {
		t.Errorf("source closed %d times, want 1", provider.source.closed)
	}

	// A ticket created in Windshift itself has no Teams thread: nothing is posted.
	localID := testutils.InsertID(t, tdb.DB, `
		INSERT INTO items (workspace_id, workspace_item_number, title, status_id, frac_index)
		VALUES (?, 900, 'Local ticket', ?, '0|c9')`, data.WorkspaceID, data.StatusID)
	if err := svc.PostComment(ctx, localID, data.UserID, "internal note"); err != nil {
		t.Fatalf("PostComment on a non-Teams ticket must be a no-op, got: %v", err)
	}
	if got := len(provider.source.posts()); got != 1 {
		t.Errorf("got %d Teams posts after a non-Teams comment, want still 1", got)
	}
}

// TestTeamsPostFailureIsReported pins that a Graph failure surfaces instead of
// being swallowed: the caller logs it, and silence would lose the reply.
func TestTeamsPostFailureIsReported(t *testing.T) {
	svc, tdb, provider, channelID, data := newTeamsSyncForTest(t)
	ctx := context.Background()

	if err := svc.ProcessMessage(ctx, channelID, teams.Message{
		Ref: "root", BodyHTML: "<p>root</p>", Author: "Ada",
	}); err != nil {
		t.Fatalf("root: %v", err)
	}
	provider.source.postErr = errors.New("graph: HTTP 403: Forbidden")
	// Posting only happens for a channel that sends, so make this one bidirectional.
	if _, err := tdb.ExecWrite(`UPDATE channels SET direction = 'both' WHERE id = ?`, channelID); err != nil {
		t.Fatalf("update channel: %v", err)
	}

	err := svc.PostComment(ctx, mustTicketID(t, tdb, "root"), data.UserID, "reply")
	if err == nil {
		t.Fatal("PostComment swallowed a Graph failure")
	}
	if !strings.Contains(err.Error(), "403") {
		t.Errorf("err = %v, want the Graph status preserved", err)
	}
}

// TestTeamsChannelWithoutWorkspaceDropsNothing pins that a channel row with no
// target workspace fails the message instead of opening a ticket in workspace 0.
func TestTeamsChannelWithoutWorkspaceDropsNothing(t *testing.T) {
	svc, tdb, _, _, _ := newTeamsSyncForTest(t)
	channelID := seedTeamsChannel(t, tdb, 0, models.ChannelConfig{
		TeamsTeamID: "team-1", TeamsChannelID: "19:chan@thread.tacv2",
	})

	err := svc.ProcessMessage(context.Background(), channelID, teams.Message{
		Ref: "nowhere", BodyHTML: "<p>lost</p>", Author: "Ada",
	})
	if err == nil || !strings.Contains(err.Error(), "no target workspace") {
		t.Fatalf("err = %v, want a missing-workspace failure", err)
	}
	var mapped int
	if err := tdb.QueryRow(`SELECT COUNT(*) FROM teams_ticket_mapping WHERE message_id = 'nowhere'`).Scan(&mapped); err != nil {
		t.Fatalf("count mappings: %v", err)
	}
	if mapped != 0 {
		t.Fatalf("mapped %d rows for a rejected message, want 0", mapped)
	}
}

// TestTeamsInitialStatusIsApplied pins that a configured starting status wins
// over the workspace default. Ignoring it files the ticket in the wrong column.
func TestTeamsInitialStatusIsApplied(t *testing.T) {
	tdb := testutils.CreateTestDB(t, true)
	t.Cleanup(func() { tdb.Close() })
	data := tdb.SeedTestData(t)
	svc := NewTeamsSyncService(tdb.DB, &fakeTeamsProvider{source: &fakeTeamsSource{}})
	channelID := seedTeamsChannel(t, tdb, data.WorkspaceID, models.ChannelConfig{
		TeamsTeamID:          "team-1",
		TeamsChannelID:       "19:chan@thread.tacv2",
		TeamsWorkspaceID:     data.WorkspaceID,
		TeamsInitialStatusID: data.StatusID,
	})

	if err := svc.ProcessMessage(context.Background(), channelID, teams.Message{
		Ref: "status-1", BodyHTML: "<p>status</p>", Author: "Ada",
	}); err != nil {
		t.Fatalf("ProcessMessage: %v", err)
	}
	var statusID int
	if err := tdb.QueryRow(`SELECT status_id FROM items WHERE workspace_id = ?`, data.WorkspaceID).Scan(&statusID); err != nil {
		t.Fatalf("load ticket: %v", err)
	}
	if statusID != data.StatusID {
		t.Errorf("status_id = %d, want the configured %d", statusID, data.StatusID)
	}
}

// TestTeamsTitleStripsMarkupAndBounds pins the list-view title: tags must not
// survive into it, and a long post must not store an unbounded title.
func TestTeamsTitleStripsMarkupAndBounds(t *testing.T) {
	svc, tdb, _, channelID, data := newTeamsSyncForTest(t)
	long := strings.Repeat("x", 200)
	if err := svc.ProcessMessage(context.Background(), channelID, teams.Message{
		Ref:      "html-1",
		BodyHTML: "<p>Printer <b>jammed</b></p><script>alert(1)</script> " + long,
		Author:   "Ada",
	}); err != nil {
		t.Fatalf("ProcessMessage: %v", err)
	}
	var title string
	if err := tdb.QueryRow(`SELECT title FROM items WHERE workspace_id = ?`, data.WorkspaceID).Scan(&title); err != nil {
		t.Fatalf("load title: %v", err)
	}
	if strings.Contains(title, "<") || strings.Contains(title, ">") {
		t.Errorf("title = %q, want markup stripped", title)
	}
	if !strings.Contains(title, "jammed") {
		t.Errorf("title = %q, want the visible text", title)
	}
	if len([]rune(title)) > 121 {
		t.Errorf("title length = %d runes, want at most 121 (120 plus ellipsis)", len([]rune(title)))
	}
	if !strings.HasSuffix(title, "…") {
		t.Errorf("title = %q, want the overflow marked", title)
	}
}

// TestTeamsNilProviderFailsLoudly pins that a missing Graph provider cannot
// swallow an outbound comment. Silence here loses the reply.
func TestTeamsNilProviderFailsLoudly(t *testing.T) {
	_, tdb, _, channelID, data := newTeamsSyncForTest(t)
	svc := NewTeamsSyncService(tdb.DB, nil)
	ctx := context.Background()
	if err := svc.ProcessMessage(ctx, channelID, teams.Message{
		Ref: "root", BodyHTML: "<p>root</p>", Author: "Ada",
	}); err != nil {
		t.Fatalf("ingress must not need a provider: %v", err)
	}
	err := svc.PostComment(ctx, mustTicketID(t, tdb, "root"), data.UserID, "reply")
	if err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Fatalf("err = %v, want a missing-provider failure", err)
	}
}

func mustTicketID(t *testing.T, tdb *testutils.TestDB, teamsMessageID string) int {
	t.Helper()
	var ticketID int
	if err := tdb.QueryRow(`SELECT ticket_id FROM teams_ticket_mapping
		WHERE message_id = ? AND is_root = true`, teamsMessageID).Scan(&ticketID); err != nil {
		t.Fatalf("lookup ticket for %s: %v", teamsMessageID, err)
	}
	return ticketID
}

// TestTeamsPostCommentRespectsDirectionAndStatus pins that mirroring into Teams
// only happens for an enabled channel that sends: an inbound-only or disabled
// channel must never open the provider or post.
func TestTeamsPostCommentRespectsDirectionAndStatus(t *testing.T) {
	for _, tc := range []struct {
		name      string
		direction string
		status    string
	}{
		{"inbound only", "inbound", "enabled"},
		{"disabled", "both", "disabled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, tdb, provider, channelID, data := newTeamsSyncForTest(t)
			ctx := context.Background()
			if err := svc.ProcessMessage(ctx, channelID, teams.Message{
				Ref: "root", BodyHTML: "<p>root</p>", Author: "Ada",
			}); err != nil {
				t.Fatalf("root: %v", err)
			}
			if _, err := tdb.ExecWrite(`UPDATE channels SET direction = ?, status = ? WHERE id = ?`, tc.direction, tc.status, channelID); err != nil {
				t.Fatalf("update channel: %v", err)
			}
			if err := svc.PostComment(ctx, mustTicketID(t, tdb, "root"), data.UserID, "reply"); err != nil {
				t.Fatalf("PostComment: %v", err)
			}
			if len(provider.source.posted) != 0 || provider.openedRef.ChannelID != "" {
				t.Fatalf("provider was used for a %s channel: posted=%d opened=%+v", tc.name, len(provider.source.posted), provider.openedRef)
			}
		})
	}
}
