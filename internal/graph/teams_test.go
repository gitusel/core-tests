package graph

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"windshift/internal/teams"
)

// teamsTestServer serves a token endpoint plus a scripted Teams channel API and
// records every request so a test can assert on the Graph paths that were hit.
type teamsTestServer struct {
	*httptest.Server
	mu       sync.Mutex
	requests []string
	posts    []recordedPost
}

type recordedPost struct {
	Path string
	Body string
}

func newTeamsTestServer(t *testing.T) *teamsTestServer {
	t.Helper()
	ts := &teamsTestServer{}
	mux := http.NewServeMux()
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"teams-token","expires_in":3600}`)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		ts.mu.Lock()
		ts.requests = append(ts.requests, r.Method+" "+r.URL.RequestURI())
		ts.mu.Unlock()

		if r.Method == http.MethodPost {
			raw, _ := io.ReadAll(r.Body)
			ts.mu.Lock()
			ts.posts = append(ts.posts, recordedPost{Path: r.URL.Path, Body: string(raw)})
			ts.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"id":"posted-1","createdDateTime":"2026-11-28T10:00:00Z","from":{"user":{"displayName":"Bot"}}}`)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/messages"):
			// Graph returns newest-first in the initial listing. The tombstone
			// and the system event must both be filtered out.
			_, _ = io.WriteString(w, `{"value":[
				{"id":"msg-2","replyToId":"msg-1","createdDateTime":"2026-11-28T10:05:00Z","messageType":"message","from":{"user":{"displayName":"Ada"}},"body":{"contentType":"html","content":"<p>second</p>"}},
				{"id":"msg-1","createdDateTime":"2026-11-28T10:00:00Z","messageType":"message","from":{"user":{"displayName":"Ada"}},"body":{"contentType":"html","content":"<p>root post</p>"}},
				{"id":"msg-3","deletedDateTime":"2026-11-28T10:06:00Z","messageType":"message","body":{"content":"gone"}},
				{"id":"sys-1","messageType":"systemEventMessage","body":{"content":""}}
			],"@odata.deltaLink":"`+ts.URL+`/delta?token=abc"}`)
		default:
			_, _ = io.WriteString(w, `{"value":[]}`)
		}
	})
	ts.Server = httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return ts
}

func newTeamsSourceForTest(t *testing.T, srv *teamsTestServer) *TeamsSource {
	t.Helper()
	client, err := NewBearerClient(srv.URL, "teams-token", srv.Client())
	if err != nil {
		t.Fatalf("NewBearerClient: %v", err)
	}
	source, err := NewTeamsSource(client, "team-1", "19:chan@thread.tacv2")
	if err != nil {
		t.Fatalf("NewTeamsSource: %v", err)
	}
	return source
}

// TestTeamsSourceFetchFiltersAndOrders pins the two contracts a consumer relies
// on: oldest-first ordering so comments land in conversation order, and no
// tombstones or system events, which would otherwise open empty tickets.
func TestTeamsSourceFetchFiltersAndOrders(t *testing.T) {
	srv := newTeamsTestServer(t)
	source := newTeamsSourceForTest(t, srv)

	// A first run only adopts a cutoff; it never turns history into tickets.
	first, err := source.Fetch(context.Background(), "", 50)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(first.Messages) != 0 {
		t.Fatalf("first run returned %d messages, want none", len(first.Messages))
	}

	// Just before the channel's oldest post: this page carries the tombstone
	// and the system event, so it tests filtering, not the cutoff.
	batch, err := source.Fetch(context.Background(), "2026-11-28T09:59:00Z", 50)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}

	if len(batch.Messages) != 2 {
		t.Fatalf("got %d messages, want 2 (tombstone and system event filtered)", len(batch.Messages))
	}
	if batch.Messages[0].Ref != "msg-1" || batch.Messages[1].Ref != "msg-2" {
		t.Fatalf("order = %q,%q; want msg-1,msg-2 oldest first",
			batch.Messages[0].Ref, batch.Messages[1].Ref)
	}
	if batch.Messages[1].ReplyToID != "msg-1" {
		t.Errorf("replyToID = %q, want msg-1", batch.Messages[1].ReplyToID)
	}
	if batch.Messages[0].Author != "Ada" {
		t.Errorf("author = %q, want Ada", batch.Messages[0].Author)
	}
	if batch.Checkpoint != "2026-11-28T10:05:00Z" {
		t.Errorf("checkpoint = %q, want the newest ingestable thread activity", batch.Checkpoint)
	}
}

// TestTeamsSourceFetchResumesFromCheckpoint pins that a resumed fetch asks Graph
// for the stored cursor rather than restarting the channel, and that a page
// with no next link keeps that cursor. Dropping it would re-read the channel
// and open duplicate tickets.
func TestTeamsSourceFetchResumesFromCheckpoint(t *testing.T) {
	srv := newTeamsTestServer(t)
	source := newTeamsSourceForTest(t, srv)

	first, err := source.Fetch(context.Background(), "", 50)
	if err != nil {
		t.Fatalf("first Fetch: %v", err)
	}
	if first.Checkpoint == "" {
		t.Fatal("first Fetch kept no cutoff")
	}

	resumed, err := source.Fetch(context.Background(), first.Checkpoint, 50)
	if err != nil {
		t.Fatalf("resumed Fetch: %v", err)
	}
	if resumed.Checkpoint < first.Checkpoint {
		t.Errorf("resumed checkpoint = %q, want it not to move backwards from %q", resumed.Checkpoint, first.Checkpoint)
	}

	srv.mu.Lock()
	defer srv.mu.Unlock()
	// Each tick lists the channel and re-checks replies, since a reply can land
	// on an older root; a resume never falls back to a delta URL.
	if len(srv.requests) != 6 {
		t.Fatalf("requests = %v, want two listings with their reply checks", srv.requests)
	}
	if !strings.Contains(srv.requests[0], "/messages") || strings.Contains(srv.requests[0], "/delta") {
		t.Errorf("first request = %q, want the channel messages listing", srv.requests[0])
	}
	if !strings.Contains(srv.requests[3], "/messages") || strings.Contains(srv.requests[3], "/delta") {
		t.Errorf("resume request = %q, want the stored cursor, not a fresh listing", srv.requests[1])
	}
}

// TestTeamsSourcePostRepliesToRoot pins the outbound path: a reply goes to the
// root message's replies collection, and a root post goes to the channel's
// messages collection. Posting to the wrong one silently starts a new thread.
func TestTeamsSourcePostRepliesToRoot(t *testing.T) {
	srv := newTeamsTestServer(t)
	source := newTeamsSourceForTest(t, srv)

	if _, err := source.Post(context.Background(), "root-msg", "<p>hi</p>"); err != nil {
		t.Fatalf("Post reply: %v", err)
	}
	if _, err := source.Post(context.Background(), "", "<p>new thread</p>"); err != nil {
		t.Fatalf("Post root: %v", err)
	}

	srv.mu.Lock()
	defer srv.mu.Unlock()
	if len(srv.posts) != 2 {
		t.Fatalf("got %d posts, want 2", len(srv.posts))
	}
	if !strings.HasSuffix(srv.posts[0].Path, "/messages/root-msg/replies") {
		t.Errorf("reply path = %q, want .../messages/root-msg/replies", srv.posts[0].Path)
	}
	if !strings.HasSuffix(srv.posts[1].Path, "/messages") || strings.Contains(srv.posts[1].Path, "replies") {
		t.Errorf("root path = %q, want .../messages", srv.posts[1].Path)
	}

	var body struct {
		Body struct {
			ContentType string `json:"contentType"`
			Content     string `json:"content"`
		} `json:"body"`
	}
	if err := json.Unmarshal([]byte(srv.posts[0].Body), &body); err != nil {
		t.Fatalf("decode posted body: %v", err)
	}
	if body.Body.ContentType != "html" || body.Body.Content != "<p>hi</p>" {
		t.Errorf("posted body = %+v, want html <p>hi</p>", body.Body)
	}
}

// TestTeamsSourceRejectsPartialBinding keeps a source from silently writing to
// the wrong channel when a caller passes a mismatched ref.
func TestTeamsSourceRejectsPartialBinding(t *testing.T) {
	srv := newTeamsTestServer(t)
	source := newTeamsSourceForTest(t, srv)

	if err := source.Open(context.Background(), teams.ChannelRef{
		TeamID:    "other-team",
		ChannelID: "19:chan@thread.tacv2",
	}); err == nil {
		t.Fatal("Open accepted a ref bound to a different team")
	}
	if err := source.Open(context.Background(), teams.ChannelRef{
		TeamID:    "team-1",
		ChannelID: "19:other@thread.tacv2",
	}); err == nil {
		t.Fatal("Open accepted a ref bound to a different channel")
	}
	if err := source.Open(context.Background(), teams.ChannelRef{
		TeamID:    "team-1",
		ChannelID: "19:chan@thread.tacv2",
	}); err != nil {
		t.Fatalf("Open rejected its own binding: %v", err)
	}
}

// TestTeamsSourceAttributesApplicationAuthor pins that a bot post is attributed
// to the application when Graph sends no user. Dropping that leaves the ticket
// with no author.
func TestTeamsSourceAttributesApplicationAuthor(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/replies") {
			_, _ = io.WriteString(w, `{"value":[]}`)
			return
		}
		_, _ = io.WriteString(w, `{"value":[{
			"id":"app-1","createdDateTime":"2026-11-28T10:00:00Z","lastModifiedDateTime":"2026-11-28T10:00:00Z","messageType":"message",
			"from":{"application":{"displayName":"Windshift Bot"}},
			"body":{"contentType":"html","content":"<p>hi</p>"}
		}],"@odata.deltaLink":"https://example.invalid/delta"}`)
	}))
	t.Cleanup(srv.Close)

	client, err := NewBearerClient(srv.URL, "teams-token", srv.Client())
	if err != nil {
		t.Fatalf("NewBearerClient: %v", err)
	}
	source, err := NewTeamsSource(client, "team-1", "19:chan@thread.tacv2")
	if err != nil {
		t.Fatalf("NewTeamsSource: %v", err)
	}
	// Just before the post, so this tests the filter, not the cutoff.
	batch, err := source.Fetch(context.Background(), "2026-11-28T09:59:00Z", 50)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(batch.Messages) != 1 || batch.Messages[0].Author != "Windshift Bot" {
		t.Fatalf("messages = %+v, want the application display name", batch.Messages)
	}
}

// TestTeamsSourceFetchSurfacesGraphErrors keeps a transport failure from looking
// like an empty channel. An empty batch would advance nothing and hide the outage.
func TestTeamsSourceFetchSurfacesGraphErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unavailable", http.StatusBadGateway)
	}))
	t.Cleanup(srv.Close)

	client, err := NewBearerClient(srv.URL, "teams-token", srv.Client())
	if err != nil {
		t.Fatalf("NewBearerClient: %v", err)
	}
	source, err := NewTeamsSource(client, "team-1", "19:chan@thread.tacv2")
	if err != nil {
		t.Fatalf("NewTeamsSource: %v", err)
	}
	batch, err := source.Fetch(context.Background(), "", 50)
	if err == nil {
		t.Fatal("Fetch swallowed a Graph error")
	}
	if len(batch.Messages) != 0 || batch.Checkpoint != "" {
		t.Errorf("batch = %+v, want empty alongside the error", batch)
	}
}

// TestTeamsSourceOrdersWithinTheSameSecond pins that ordering compares parsed
// times, not strings: "10:00:00Z" is later than "10:00:00.395Z", so a reply with
// fractional seconds must not sort ahead of its root and open an orphan ticket.
func TestTeamsSourceOrdersWithinTheSameSecond(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/replies") {
			if strings.HasSuffix(r.URL.Path, "/root-1/replies") {
				_, _ = io.WriteString(w, `{"value":[{"id":"reply-1","replyToId":"root-1","createdDateTime":"2026-11-28T10:00:00.395Z","messageType":"message","from":{"user":{"displayName":"Ada"}},"body":{"content":"<p>early reply</p>"}}]}`)
				return
			}
			_, _ = io.WriteString(w, `{"value":[]}`)
			return
		}
		_, _ = io.WriteString(w, `{"value":[{"id":"root-1","createdDateTime":"2026-11-28T10:00:00Z","messageType":"message","from":{"user":{"displayName":"Ada"}},"body":{"content":"<p>root</p>"}}]}`)
	}))
	t.Cleanup(srv.Close)

	client, err := NewBearerClient(srv.URL, "teams-token", srv.Client())
	if err != nil {
		t.Fatalf("NewBearerClient: %v", err)
	}
	source, err := NewTeamsSource(client, "team-1", "19:chan@thread.tacv2")
	if err != nil {
		t.Fatalf("NewTeamsSource: %v", err)
	}
	batch, err := source.Fetch(context.Background(), "2026-11-28T09:59:00Z", 50)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(batch.Messages) != 2 {
		t.Fatalf("messages = %+v, want the root and its reply", batch.Messages)
	}
	if batch.Messages[0].Ref != "root-1" || batch.Messages[1].Ref != "reply-1" {
		t.Fatalf("order = %q,%q; want root-1 before reply-1", batch.Messages[0].Ref, batch.Messages[1].Ref)
	}
}

// TestTeamsSourceKeepsMessageJustAfterTheCutoff pins that the cutoff is not
// shifted: a message one nanosecond after it is still new.
func TestTeamsSourceKeepsMessageJustAfterTheCutoff(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/replies") {
			_, _ = io.WriteString(w, `{"value":[]}`)
			return
		}
		_, _ = io.WriteString(w, `{"value":[{"id":"msg-1","createdDateTime":"2026-11-28T10:00:00.000000001Z","messageType":"message","body":{"content":"<p>x</p>"}}]}`)
	}))
	t.Cleanup(srv.Close)

	client, err := NewBearerClient(srv.URL, "teams-token", srv.Client())
	if err != nil {
		t.Fatalf("NewBearerClient: %v", err)
	}
	source, err := NewTeamsSource(client, "team-1", "19:chan@thread.tacv2")
	if err != nil {
		t.Fatalf("NewTeamsSource: %v", err)
	}
	batch, err := source.Fetch(context.Background(), "2026-11-28T10:00:00Z", 50)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(batch.Messages) != 1 {
		t.Fatalf("messages = %d, want the message one nanosecond after the cutoff", len(batch.Messages))
	}
}
