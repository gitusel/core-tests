//go:build test

package services

import (
	"context"
	"testing"

	"windshift/internal/testutils"
)

// TestTeamsChannelDirectionIsPerChannel pins that a Teams channel's direction is
// chosen per channel: inbound-only creation is accepted, and the direction can
// be changed and read back through the service API.
func TestTeamsChannelDirectionIsPerChannel(t *testing.T) {
	tdb := testutils.CreateTestDB(t, true)
	t.Cleanup(func() { _ = tdb.Close() })
	permissions, err := NewPermissionService(tdb.GetDatabase(), DefaultPermissionCacheConfig())
	if err != nil {
		t.Fatalf("permission service: %v", err)
	}
	service := NewChannelService(tdb.GetDatabase(), permissions)
	ctx := context.Background()

	for _, direction := range []string{"inbound", "both"} {
		ch, err := service.Create(ctx, ChannelCreateRequest{
			Name:      "Teams " + direction,
			Type:      "teams",
			Direction: direction,
			Status:    "disabled",
			Config:    `{"teams_team_id":"team","teams_channel_id":"chan"}`,
		})
		if err != nil {
			t.Fatalf("create %s teams channel: %v", direction, err)
		}
		if ch.Direction != direction {
			t.Fatalf("created direction = %q, want %q", ch.Direction, direction)
		}
	}

	// Edit: an outbound direction is accepted and persisted.
	ch, err := service.Create(ctx, ChannelCreateRequest{
		Name: "Teams edit", Type: "teams", Direction: "inbound", Status: "disabled",
		Config: `{"teams_team_id":"team","teams_channel_id":"chan"}`,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := service.Update(ctx, ch.ID, ChannelUpdateRequest{Name: ch.Name, Direction: "both"}); err != nil {
		t.Fatalf("update direction: %v", err)
	}
	reloaded, err := service.GetByID(ctx, ch.ID)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if reloaded.Direction != "both" {
		t.Fatalf("reloaded direction = %q, want both", reloaded.Direction)
	}

	// An invalid direction is rejected rather than stored.
	if _, err := service.Update(ctx, ch.ID, ChannelUpdateRequest{Name: ch.Name, Direction: "sideways"}); err == nil {
		t.Fatal("invalid direction accepted")
	}
}
