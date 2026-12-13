//go:build test

package tests

import (
	"context"
	"fmt"
	"net/http"
	"testing"
)

// TestTeamsChannelDirectionViaHTTP pins that an HTTP edit of a Teams channel
// persists its direction, and that a non-Teams channel cannot be redirected by
// the same edit. The direction travels PUT -> service -> repository -> GET.
func TestTeamsChannelDirectionViaHTTP(t *testing.T) {
	server, _ := StartTestServer(t, GetDBType())
	CreateBearerToken(t, server)

	create := MakeAuthRequest(t, server, http.MethodPost, "/channels", map[string]interface{}{
		"name":      "Teams direction",
		"type":      "teams",
		"direction": "inbound",
		"status":    "disabled",
		"config":    `{"teams_team_id":"team","teams_channel_id":"chan"}`,
	})
	defer create.Body.Close()
	AssertStatusCode(t, create, http.StatusCreated)
	var created map[string]interface{}
	DecodeJSON(t, create, &created)
	channelID := ExtractIDFromResponse(t, created)

	update := MakeAuthRequest(t, server, http.MethodPut,
		fmt.Sprintf("/channels/%d", channelID), map[string]interface{}{
			"name":      "Teams direction",
			"direction": "both",
		})
	defer update.Body.Close()
	AssertStatusCode(t, update, http.StatusOK)

	var direction string
	if err := server.server.DB().QueryRow(`SELECT direction FROM channels WHERE id = ?`, channelID).Scan(&direction); err != nil {
		t.Fatalf("read direction: %v", err)
	}
	if direction != "both" {
		t.Fatalf("stored direction = %q, want both", direction)
	}
	get := MakeAuthRequest(t, server, http.MethodGet, fmt.Sprintf("/channels/%d", channelID), nil)
	defer get.Body.Close()
	AssertStatusCode(t, get, http.StatusOK)
	var fetched map[string]interface{}
	DecodeJSON(t, get, &fetched)
	if fetched["direction"] != "both" {
		t.Fatalf("GET direction = %v, want both", fetched["direction"])
	}

	// A widget channel keeps its stored direction even if the request asks otherwise.
	wcreate := MakeAuthRequest(t, server, http.MethodPost, "/channels", map[string]interface{}{
		"name": "Widget fixed", "type": "widget", "direction": "inbound", "status": "disabled", "config": "{}",
	})
	defer wcreate.Body.Close()
	AssertStatusCode(t, wcreate, http.StatusCreated)
	var wcreated map[string]interface{}
	DecodeJSON(t, wcreate, &wcreated)
	widgetID := ExtractIDFromResponse(t, wcreated)
	wupdate := MakeAuthRequest(t, server, http.MethodPut,
		fmt.Sprintf("/channels/%d", widgetID), map[string]interface{}{
			"name": "Widget fixed", "direction": "both",
		})
	defer wupdate.Body.Close()
	AssertStatusCode(t, wupdate, http.StatusOK)
	var widgetDirection string
	if err := server.server.DB().QueryRow(`SELECT direction FROM channels WHERE id = ?`, widgetID).Scan(&widgetDirection); err != nil {
		t.Fatalf("read widget direction: %v", err)
	}
	if widgetDirection != "inbound" {
		t.Fatalf("widget direction = %q, want inbound unchanged", widgetDirection)
	}
	_ = context.Background
}
