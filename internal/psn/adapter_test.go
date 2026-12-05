package psn

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/devXpro/homie-ps5/internal/store"
)

func TestAdapterLink(t *testing.T) {
	f := newFake(t)
	p, err := NewAdapter(f.client()).Link(context.Background(), fakeNpsso)
	if err != nil {
		t.Fatal(err)
	}
	if p.AccountID != "AQAAAAEAAAA=" || p.RefreshToken != "" {
		t.Errorf("stored link %q, refresh token field %q", p.AccountID, p.RefreshToken)
	}
	var l Link
	if err := json.Unmarshal(p.Data, &l); err != nil {
		t.Fatal(err)
	}
	if l.NumericID != "4294967297" || l.Tokens.Access != fakeAccess || l.Tokens.Refresh != fakeRefresh {
		t.Errorf("Data holds %+v", l)
	}
	if strings.Contains(string(p.Data), fakeNpsso) {
		t.Error("the npsso token was stored")
	}

	f.authorize = func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadRequest) }
	_, err = NewAdapter(f.client()).Link(context.Background(), fakeNpsso)
	_ = userError(t, err)
	noSecrets(t, err)
}

func storedLink(t *testing.T, l Link) store.PSN {
	t.Helper()
	p, err := toStore(l)
	if err != nil {
		t.Fatal(err)
	}
	// The store writes its file indented, so Data comes back as other bytes than went in.
	var indented bytes.Buffer
	if err := json.Indent(&indented, p.Data, "    ", "  "); err != nil {
		t.Fatal(err)
	}
	p.Data = indented.Bytes()
	return p
}

func TestAdapterGamesKeepsTheLink(t *testing.T) {
	f := newFake(t)
	f.titles = func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"titles": []any{
			map[string]any{"titleId": "PPSA00001_00", "name": "Alice's Game", "category": "ps5_native_game",
				"lastPlayedDateTime": "2026-12-01T18:00:00Z"},
		}, "totalItemCount": 1})
	}
	in := storedLink(t, validLink())
	games, keep, err := NewAdapter(f.client()).Games(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	want := []store.Game{{TitleID: "PPSA00001_00", Name: "Alice's Game", Platform: "PS5",
		LastPlayed: time.Date(2026, 12, 1, 18, 0, 0, 0, time.UTC)}}
	if len(games) != 1 || games[0].Name != want[0].Name || games[0].Platform != "PS5" ||
		!games[0].LastPlayed.Equal(want[0].LastPlayed) || games[0].TitleID != want[0].TitleID {
		t.Errorf("games %+v", games)
	}
	// Unchanged tokens: the very link that came in, so the tools do not save it again.
	if !reflect.DeepEqual(keep, in) {
		t.Error("the link changed although the tokens did not")
	}
}

func TestAdapterGamesRefreshes(t *testing.T) {
	f := newFake(t)
	expired := validLink()
	expired.Tokens.AccessExpires = fakeNow.Add(-time.Hour)
	in := storedLink(t, expired)
	_, keep, err := NewAdapter(f.client()).Games(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if reflect.DeepEqual(keep, in) {
		t.Fatal("the refreshed link was not returned")
	}
	l, err := fromStore(keep)
	if err != nil || l.Tokens.Access != "access-token-alice-2" || keep.AccountID != expired.AccountID {
		t.Errorf("kept %+v, %v", l, err)
	}

	// A refresh followed by a failing list still hands back the refreshed link.
	f.titles = func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, http.StatusTooManyRequests, nil) }
	_, keep, err = NewAdapter(f.client()).Games(context.Background(), in)
	if err == nil {
		t.Fatal("no error")
	}
	noSecrets(t, err)
	if l, _ := fromStore(keep); l.Tokens.Access != "access-token-alice-2" {
		t.Error("the refreshed link was lost on error")
	}
}

func TestAdapterGamesBrokenLink(t *testing.T) {
	f := newFake(t)
	for _, p := range []store.PSN{{AccountID: "AQAAAAEAAAA="}, {AccountID: "AQAAAAEAAAA=", Data: json.RawMessage(`"x"`)}} {
		_, keep, err := NewAdapter(f.client()).Games(context.Background(), p)
		if ue := userError(t, err); !strings.Contains(ue.Msg, "link the account again") {
			t.Errorf("message %q", ue.Msg)
		}
		if !reflect.DeepEqual(keep, p) {
			t.Error("a broken link was replaced")
		}
	}
	if len(f.requests) != 0 {
		t.Error("a broken link reached PSN")
	}
}
