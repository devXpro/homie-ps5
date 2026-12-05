package psn

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// gamesPage is the user played games response (psn-api models/user-played-games-response.model.ts).
type gamesPage struct {
	Titles []struct {
		TitleID            string `json:"titleId"`
		Name               string `json:"name"`
		Category           string `json:"category"`
		LastPlayedDateTime string `json:"lastPlayedDateTime"`
	} `json:"titles"`
	TotalItemCount int `json:"totalItemCount"`
	NextOffset     int `json:"nextOffset"`
}

// Games returns the PS5 and PS4 titles the account has played, newest first as Sony sorts them, and the link with
// refreshed tokens (store it again when it differs). On error the returned link is the best known one.
//
// Endpoint: GET {games}/users/{accountId}/titles?categories=ps4_game,ps5_native_game&limit=&offset=
// (psn-api getUserPlayedGames, PSNAWP TitleStatsIterator).
func (c *Client) Games(ctx context.Context, l Link) ([]Game, Link, error) {
	l, err := c.Refresh(ctx, l)
	if err != nil {
		return nil, l, err
	}
	id := l.NumericID
	if id == "" {
		id = "me"
	}
	var games []Game
	offset := 0
	for range maxPages {
		page, newLink, err := c.gamesPage(ctx, l, id, offset)
		l = newLink
		if err != nil {
			return nil, l, err
		}
		for _, t := range page.Titles {
			if t.TitleID == "" || t.Name == "" {
				continue
			}
			games = append(games, Game{
				TitleID:    t.TitleID,
				Name:       t.Name,
				Platform:   platformOf(t.Category),
				LastPlayed: parseTime(t.LastPlayedDateTime),
			})
		}
		// nextOffset is absent or 0 on the last page.
		if page.NextOffset <= offset || len(page.Titles) == 0 {
			break
		}
		offset = page.NextOffset
	}
	return games, l, nil
}

// gamesPage fetches one page; on a 401 it refreshes the tokens once and retries.
func (c *Client) gamesPage(ctx context.Context, l Link, id string, offset int) (gamesPage, Link, error) {
	url := c.gamesURL + "/users/" + id + "/titles?" + urlValues(
		"categories", "ps4_game,ps5_native_game",
		"limit", strconv.Itoa(pageSize),
		"offset", strconv.Itoa(offset),
	)
	var page gamesPage
	status, err := c.getJSON(ctx, url, l.Tokens.Access, &page)
	if err != nil {
		return page, l, err
	}
	if status == http.StatusUnauthorized {
		l, err = c.forceRefresh(ctx, l)
		if err != nil {
			return page, l, err
		}
		if status, err = c.getJSON(ctx, url, l.Tokens.Access, &page); err != nil {
			return page, l, err
		}
	}
	if status != http.StatusOK {
		return page, l, apiStatusError("game list", status)
	}
	return page, l, nil
}

func platformOf(category string) string {
	switch strings.ToLower(category) {
	case "ps5_native_game":
		return "PS5"
	case "ps4_game":
		return "PS4"
	case "pspc_game":
		return "PC"
	}
	return ""
}

func parseTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}
	}
	return t
}
