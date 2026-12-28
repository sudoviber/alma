package api

import (
	"context"
	"net/http"
	"net/url"
)

// ShareState is GET /api/provider-share: who this computer lends its Claude
// Code to.
type ShareState struct {
	Enabled   bool          `json:"enabled"`
	Listening bool          `json:"listening"`
	Members   []ShareMember `json:"members"`
	Invites   []ShareInvite `json:"invites"`
}

// ShareMember is a person who has joined.
type ShareMember struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	ProviderID string `json:"providerId"`
	Models     []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"models"`
	Paused bool `json:"paused"`
	Chats  int  `json:"chats"`
	Usage  struct {
		Input  int64 `json:"input"`
		Output int64 `json:"output"`
	} `json:"usage"`
}

// ShareInvite is a link nobody has used yet.
type ShareInvite struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	ProviderID string `json:"providerId"`
}

func (c *Client) shareDo(ctx context.Context, method, path string, body any) (*ShareState, error) {
	var out ShareState
	if err := c.provDo(ctx, 0, method, "/api/provider-share"+path, body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Share reads the state.
func (c *Client) Share(ctx context.Context) (*ShareState, error) {
	return c.shareDo(ctx, http.MethodGet, "", nil)
}

// ShareEnable turns sharing on or off.
func (c *Client) ShareEnable(ctx context.Context, on bool) (*ShareState, error) {
	return c.shareDo(ctx, http.MethodPut, "", map[string]any{"enabled": on})
}

// ShareCreateInvite makes a link for one person.
func (c *Client) ShareCreateInvite(ctx context.Context, name, providerID string, models []string) (string, error) {
	var out struct {
		Link string `json:"link"`
	}
	err := c.provDo(ctx, 0, http.MethodPost, "/api/provider-share/invites", map[string]any{"name": name, "providerId": providerID, "models": models}, &out)
	return out.Link, err
}

// ShareCancelInvite takes a link back.
func (c *Client) ShareCancelInvite(ctx context.Context, id string) (*ShareState, error) {
	return c.shareDo(ctx, http.MethodDelete, "/invites/"+url.PathEscape(id), nil)
}

// SharePause stops a person for now, or lets him go on.
func (c *Client) SharePause(ctx context.Context, id string, paused bool) (*ShareState, error) {
	return c.shareDo(ctx, http.MethodPut, "/members/"+url.PathEscape(id), map[string]any{"paused": paused})
}

// ShareRemove ends a person's access.
func (c *Client) ShareRemove(ctx context.Context, id string) (*ShareState, error) {
	return c.shareDo(ctx, http.MethodDelete, "/members/"+url.PathEscape(id), nil)
}

// ShareJoin trades a link for a provider here.
func (c *Client) ShareJoin(ctx context.Context, link string) (*ProvConfig, error) {
	var out ProvConfig
	if err := c.provDo(ctx, 0, http.MethodPost, "/api/provider-share/join", map[string]any{"link": link}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
