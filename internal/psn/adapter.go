package psn

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/devXpro/homie-ps5/internal/store"
	"github.com/devXpro/homie-ps5/ps5"
)

// Adapter is a Client as the tools use PSN (tools.PSN). The link lives in the store as a store.PSN: its AccountID,
// and the whole Link, tokens included, as JSON in Data (RefreshToken stays empty, Data holds it). Adapter is safe for
// concurrent use.
type Adapter struct{ c *Client }

// NewAdapter wraps c.
func NewAdapter(c *Client) Adapter { return Adapter{c: c} }

// Link signs in with an npsso token and returns the link to store.
func (a Adapter) Link(ctx context.Context, npsso string) (store.PSN, error) {
	l, err := a.c.Link(ctx, npsso)
	if err != nil {
		return store.PSN{}, err
	}
	return toStore(l)
}

// Games lists the games of the linked account. It returns the link to keep: the very one it was given while the
// tokens stay the same (so the tools do not save it again), else the link with the refreshed tokens, also on error.
func (a Adapter) Games(ctx context.Context, link store.PSN) ([]store.Game, store.PSN, error) {
	l, err := fromStore(link)
	if err != nil {
		return nil, link, err
	}
	games, fresh, err := a.c.Games(ctx, l)
	keep := link
	if !sameLink(l, fresh) {
		if p, perr := toStore(fresh); perr == nil {
			keep = p
		}
	}
	if err != nil {
		return nil, keep, err
	}
	out := make([]store.Game, len(games))
	for i, g := range games {
		out[i] = store.Game{TitleID: g.TitleID, Name: g.Name, Platform: g.Platform, LastPlayed: g.LastPlayed}
	}
	return out, keep, nil
}

func toStore(l Link) (store.PSN, error) {
	data, err := json.Marshal(l)
	if err != nil {
		return store.PSN{}, fmt.Errorf("psn: keep the link: %w", err)
	}
	return store.PSN{AccountID: l.AccountID, Data: data}, nil
}

// fromStore reads the Link back. A stored link without one (an older or hand-edited file) must be linked again.
func fromStore(p store.PSN) (Link, error) {
	var l Link
	if len(p.Data) == 0 || json.Unmarshal(p.Data, &l) != nil {
		return Link{}, &ps5.UserError{Msg: "The saved PlayStation Network link is incomplete. " + npssoSetupHint}
	}
	if l.AccountID == "" {
		l.AccountID = p.AccountID
	}
	return l, nil
}

// sameLink compares links by value; the times by instant, as JSON does not keep their location.
func sameLink(a, b Link) bool {
	return a.AccountID == b.AccountID && a.NumericID == b.NumericID &&
		a.Tokens.Access == b.Tokens.Access && a.Tokens.Refresh == b.Tokens.Refresh &&
		a.Tokens.AccessExpires.Equal(b.Tokens.AccessExpires) && a.Tokens.RefreshExpires.Equal(b.Tokens.RefreshExpires)
}
