//go:build test

package scheduler_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"windshift/internal/models"
	"windshift/internal/scheduler"
	"windshift/internal/teams"
	"windshift/internal/testutils"
)

// fakePollSource replays one scripted page and records the checkpoints it was
// handed, so the test can assert the cursor round-trips.
type fakePollSource struct {
	mu    sync.Mutex
	page  teams.Batch
	calls int
	seen  []string
}

func (f *fakePollSource) Open(context.Context, teams.ChannelRef) error { return nil }
func (f *fakePollSource) Fetch(_ context.Context, checkpoint string, _ int) (teams.Batch, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.seen = append(f.seen, checkpoint)
	f.page.Checkpoint = checkpoint + f.page.Checkpoint
	return f.page, nil
}
func (f *fakePollSource) Post(context.Context, string, string) (teams.Message, error) {
	return teams.Message{}, nil
}
func (f *fakePollSource) Close() error { return nil }

type fakePollProvider struct{ source *fakePollSource }

func (f *fakePollProvider) OpenChannel(context.Context, *models.ChannelConfig, teams.ChannelRef) (teams.Source, error) {
	return f.source, nil
}

// fakeIngestor records ingested refs and fails the configured one.
type fakeIngestor struct {
	mu        sync.Mutex
	seen      []string
	failOnRef string
}

func (f *fakeIngestor) ProcessMessage(_ context.Context, _ int, msg teams.Message) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if msg.Ref == f.failOnRef {
		return errors.New("ingest failed")
	}
	f.seen = append(f.seen, msg.Ref)
	return nil
}

func TestTeamsChannelPollerPersistsCursorAndStopsOnFailure(t *testing.T) {
	tdb := testutils.CreateTestDB(t, true)
	t.Cleanup(func() { _ = tdb.Close() })
	db := tdb.GetDatabase()

	var channelID int
	if err := db.QueryRowWrite(`
		INSERT INTO channels (name, type, direction, status, config)
		VALUES ('T', 'teams', 'inbound', 'enabled',
		        '{"teams_team_id":"team","teams_channel_id":"chan","teams_workspace_id":1}')
		RETURNING id`).Scan(&channelID); err != nil {
		t.Fatalf("insert teams channel: %v", err)
	}
	source := &fakePollSource{page: teams.Batch{
		Messages:   []teams.Message{{Ref: "root"}, {Ref: "reply", ReplyToID: "root"}},
		Checkpoint: "next",
	}}
	ingestor := &fakeIngestor{}

	// Start polls once immediately; a long interval keeps it to that one tick.
	poller := scheduler.NewTeamsChannelPoller(db, &fakePollProvider{source: source}, ingestor, nil)
	poller.SetPollInterval(time.Hour)
	poller.Start()
	poller.Stop()

	if len(ingestor.seen) != 2 {
		t.Fatalf("ingested %v, want root and reply", ingestor.seen)
	}
	var link string
	if err := db.QueryRow(`SELECT checkpoint FROM teams_channel_state WHERE channel_id = ?`, channelID).Scan(&link); err != nil {
		t.Fatalf("read cursor: %v", err)
	}
	if link != "next" {
		t.Fatalf("cursor = %q, want next", link)
	}

	// A failing message must leave the cursor where it was.
	ingestor.failOnRef = "reply"
	poller2 := scheduler.NewTeamsChannelPoller(db, &fakePollProvider{source: source}, ingestor, nil)
	poller2.SetPollInterval(time.Hour)
	poller2.Start()
	poller2.Stop()
	var after string
	if err := db.QueryRow(`SELECT checkpoint FROM teams_channel_state WHERE channel_id = ?`, channelID).Scan(&after); err != nil {
		t.Fatalf("read cursor: %v", err)
	}
	if after != link {
		t.Fatalf("cursor advanced on failure: %q -> %q", link, after)
	}
	if got := source.seen[len(source.seen)-1]; got != link {
		t.Fatalf("second tick fetched from %q, want stored %q", got, link)
	}
}
