package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/discord"
	"github.com/resident-labs/dyna/engine/store"
)

func botMessage(t *testing.T, id, author string) discord.Message {
	t.Helper()
	var m discord.Message
	if err := json.Unmarshal([]byte(fmt.Sprintf(`{"id":%q,"channel_id":"200","guild_id":"100","content":"hi","author":{"id":%q,"username":"helper","bot":true}}`, id, author)), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func discordEvents(t *testing.T, f discordTestFixture) []contract.Event {
	t.Helper()
	events, err := f.s.store.Events(f.ctx, f.room, 0, 100, []contract.EventType{"discord.message"})
	if err != nil {
		t.Fatal(err)
	}
	return events
}

func mapChannel(t *testing.T, f discordTestFixture, bots bool) {
	t.Helper()
	if err := f.s.store.SetDiscordRoute(f.ctx, store.DiscordRoute{Guild: "100", Channel: "200", Room: f.room, Session: f.root, Bots: bots}, false); err != nil {
		t.Fatal(err)
	}
}

func TestDiscordBotsOnlyInChannelMappingWithBotsOn(t *testing.T) {
	f := discordFixture(t)
	// The fixture maps the whole server: another bot is dropped there.
	if err := f.s.discordInput(f.ctx, f.client, botMessage(t, "300", "2")); err != nil {
		t.Fatal(err)
	}
	mapChannel(t, f, false)
	if err := f.s.discordInput(f.ctx, f.client, botMessage(t, "301", "2")); err != nil {
		t.Fatal(err)
	}
	if n := len(discordEvents(t, f)); n != 0 {
		t.Fatalf("bot delivered without the flag: %d", n)
	}
	mapChannel(t, f, true)
	// Our own bot, even in a bots channel, is never input.
	if err := f.s.discordInput(f.ctx, f.client, botMessage(t, "302", "900")); err != nil {
		t.Fatal(err)
	}
	// A bot carrying the owner's ID is still a bot, not the owner.
	if err := f.s.discordInput(f.ctx, f.client, botMessage(t, "303", "1")); err != nil {
		t.Fatal(err)
	}
	events := discordEvents(t, f)
	if len(events) != 1 {
		t.Fatalf("events: %d", len(events))
	}
	body := events[0].Body.(contract.DiscordMessage)
	if !body.Bot || body.Owner || events[0].From.Kind != contract.PrincipalEngine {
		t.Fatalf("bot framed as %+v from %v", body, events[0].From)
	}
	frame, _, err := f.s.inputFrame(f.ctx, f.root, events[0], contract.Delivery{Reply: contract.ReplyChannel{Kind: contract.ReplyFinal}})
	if err != nil || !strings.Contains(frame, `Discord bot "helper"`) || !strings.Contains(frame, "ID 1, a bot") || strings.Contains(frame, "the owner") || strings.Contains(frame, "A person is waiting") {
		t.Fatalf("frame %s %v", frame, err)
	}
	// Bots never open a DM.
	dm := botMessage(t, "304", "2")
	dm.Guild = ""
	if err := f.s.discordInput(f.ctx, f.client, dm); err != nil || len(discordEvents(t, f)) != 1 {
		t.Fatalf("bot DM: %v", err)
	}
}

func TestDiscordBotTurnsAreCappedPerBotAndChannel(t *testing.T) {
	f := discordFixture(t)
	mapChannel(t, f, true)
	for i := 0; i < discordBotTurnsPerHour+5; i++ {
		if err := f.s.discordInput(f.ctx, f.client, botMessage(t, strconv.Itoa(400+i), "2")); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(discordEvents(t, f)); n != discordBotTurnsPerHour {
		t.Fatalf("bot started %d turns", n)
	}
	// Another bot has its own allowance.
	if err := f.s.discordInput(f.ctx, f.client, botMessage(t, "500", "3")); err != nil {
		t.Fatal(err)
	}
	if n := len(discordEvents(t, f)); n != discordBotTurnsPerHour+1 {
		t.Fatalf("second bot: %d", n)
	}
	// A person is not held to the bot cap.
	human := botMessage(t, "501", "7")
	human.Author.Bot = false
	if err := f.s.discordInput(f.ctx, f.client, human); err != nil {
		t.Fatal(err)
	}
	if n := len(discordEvents(t, f)); n != discordBotTurnsPerHour+2 {
		t.Fatalf("human: %d", n)
	}
}

func TestDiscordCatchUpFollowsBotsFlag(t *testing.T) {
	f := discordFixture(t)
	id := strconv.FormatUint(uint64(time.Now().Add(-time.Minute).UnixMilli()-1420070400000)<<22, 10)
	var members int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/members/") {
			members++
			fmt.Fprint(w, `{"roles":[]}`)
			return
		}
		if r.URL.Query().Get("after") == "" {
			fmt.Fprint(w, `[]`)
			return
		}
		fmt.Fprintf(w, `[{"id":%q,"author":{"id":"2","username":"helper","bot":true},"content":"x"}]`, id)
	}))
	defer srv.Close()
	client := &discord.Client{HTTP: srv.Client(), Endpoint: srv.URL, BotID: "900", Token: "test-secret"}
	receive := func(ctx context.Context, m discord.Message) error { return f.s.discordInput(ctx, client, m) }
	mapChannel(t, f, false)
	if n, err := f.s.discordCatchUpChannel(f.ctx, client, "100", "200", "900", false, receive); err != nil || n != 0 || members != 0 {
		t.Fatalf("bots off: %d %d %v", n, members, err)
	}
	mapChannel(t, f, true)
	if n, err := f.s.discordCatchUpChannel(f.ctx, client, "100", "200", "900", true, receive); err != nil || n != 1 {
		t.Fatalf("bots on: %d %v", n, err)
	}
	if n, err := f.s.discordCatchUpChannel(f.ctx, client, "100", "200", "2", true, receive); err != nil || n != 0 {
		t.Fatalf("own message: %d %v", n, err)
	}
}

func TestRoomDiscordBotsFlag(t *testing.T) {
	f := discordFixture(t)
	owner := contract.Principal{Kind: contract.PrincipalOwner}
	on, off := true, false
	if _, p := f.s.RoomDiscord(f.ctx, owner, contract.RoomDiscordRequest{Room: f.room, Server: "100", Bots: &on}); p == nil {
		t.Fatal("bots accepted on a whole-server mapping")
	}
	response, p := f.s.RoomDiscord(f.ctx, owner, contract.RoomDiscordRequest{Room: f.room, Server: "100", Channel: "200", Bots: &on})
	if p != nil {
		t.Fatal(p)
	}
	if got := channelRoute(response); got == nil || !got.Bots {
		t.Fatalf("bots not shown: %+v", response.Routes)
	}
	// Changing another field keeps the flag.
	instructions := "Be brief."
	response, p = f.s.RoomDiscord(f.ctx, owner, contract.RoomDiscordRequest{Room: f.room, Server: "100", Channel: "200", Instructions: &instructions})
	if got := channelRoute(response); p != nil || got == nil || !got.Bots {
		t.Fatalf("flag lost: %v %+v", p, response.Routes)
	}
	snapshot, p := f.s.ContextSnapshot(f.ctx, boxCaller(f.root), contract.ContextSnapshotRequest{Section: contract.ContextDiscord})
	if p != nil || !strings.Contains(fmt.Sprint(snapshot), "accepts other bots") {
		t.Fatalf("context: %v %v", snapshot, p)
	}
	response, p = f.s.RoomDiscord(f.ctx, owner, contract.RoomDiscordRequest{Room: f.room, Server: "100", Channel: "200", Bots: &off})
	if got := channelRoute(response); p != nil || got == nil || got.Bots {
		t.Fatalf("not turned off: %v %+v", p, response.Routes)
	}
}

func channelRoute(r contract.RoomDiscordResponse) *contract.DiscordRoute {
	for i := range r.Routes {
		if r.Routes[i].Channel == "200" {
			return &r.Routes[i]
		}
	}
	return nil
}
