package server

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/yetone/alma/server-go/ai/acp"
	"github.com/yetone/alma/server-go/internal/acpsession"
	"github.com/yetone/alma/server-go/internal/health"
	"github.com/yetone/alma/server-go/internal/httpx"
	"github.com/yetone/alma/server-go/internal/jsonx"
	"github.com/yetone/alma/server-go/internal/providers"
	"github.com/yetone/alma/server-go/internal/providershare"
	"github.com/yetone/alma/server-go/internal/router"
)

// Sharing this computer's Claude Code, and using one somebody else shares
// (internal/providershare). There is no Node counterpart: with the group off
// the routes are 404.

const providerShareGroup = "provider-share"

func (s *Server) registerProviderShare(r *router.Registry) {
	if !r.Enabled(providerShareGroup) || s.cfg.DataDir == "" {
		return
	}
	s.Share = providershare.NewHost(providershare.Config{
		Dir:    s.shareDir(),
		Home:   acpPrepHost().Home,
		Owner:  s.shareOwner,
		Launch: s.shareLaunch,
		Provider: func(ctx context.Context, id string) error {
			_, err := s.shareable(ctx, id)
			return err
		},
		Dispose: func(p *acp.AgentProcess) {
			acpsession.DisposeAgent(p.PID, func() { _ = p.Kill() }, acpsession.DisposeDeps{})
		},
		Changed: func() { s.Settings.Broadcast("provider_share_changed", jsonx.NewObject()) },
	})
	r.Handle(http.MethodGet, "/api/provider-share", providerShareGroup, false, s.shareGet)
	r.Handle(http.MethodPut, "/api/provider-share", providerShareGroup, true, s.sharePut)
	r.Handle(http.MethodPost, "/api/provider-share/invites", providerShareGroup, true, s.shareInvite)
	r.Handle(http.MethodDelete, "/api/provider-share/invites/:id", providerShareGroup, false, s.shareInviteDelete)
	r.Handle(http.MethodPut, "/api/provider-share/members/:id", providerShareGroup, true, s.shareMemberPut)
	r.Handle(http.MethodDelete, "/api/provider-share/members/:id", providerShareGroup, false, s.shareMemberDelete)
	r.Handle(http.MethodPost, "/api/provider-share/join", providerShareGroup, true, s.shareJoin)
}

func (s *Server) shareDir() string { return filepath.Join(s.cfg.DataDir, "share") }

func (s *Server) shareOwner() string {
	var custom any
	if st, err := s.Settings.Stored(context.Background()); err == nil && st != nil {
		custom = st.Val("deviceName")
	}
	return health.ResolveDeviceName(custom, health.AutoDeviceName())
}

func (s *Server) startProviderShare(ctx context.Context) {
	if s.Share == nil || s.goReady(ctx) != nil {
		return
	}
	s.sweepJoined(ctx)
	if err := s.Share.Start(); err != nil {
		log.Printf("[provider-share] %v", err)
	}
}

// shareLaunch is how a chat on this computer would start the provider's
// Claude Code: the same command, key and settings.
func (s *Server) shareLaunch(ctx context.Context, providerID string) (providershare.Launch, error) {
	var none providershare.Launch
	row, err := s.shareable(ctx, providerID)
	if err != nil {
		return none, err
	}
	cfg, why := s.acpSessionConfig(ctx, s.DB(), row, "", "")
	if why != "" {
		return none, errors.New("Claude Code cannot be started: " + why)
	}
	if s.ACP == nil || s.ACP.Manager() == nil {
		return none, errors.New("Claude Code cannot be started: this server does not run agents")
	}
	return providershare.Launch{Command: cfg.Command, Args: cfg.Args, Env: s.ACP.Manager().LaunchEnv(cfg.Command, cfg.Args, cfg.APIProviderEnv)}, nil
}

// shareable is the row of a provider that can be shared: a Claude Code of
// this computer's own, not one somebody else shares.
func (s *Server) shareable(ctx context.Context, id string) (*jsonx.Object, error) {
	db := s.DB()
	if db == nil {
		return nil, errors.New("the database is not open yet")
	}
	row, err := providers.ByID(ctx, db, id)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, providershare.ErrNoProvider
	}
	if row.Val("type") != "acp" || row.Val("acpCommand") != "claude-code-acp" || !jsonx.Truthy(row.Val("enabled")) {
		return nil, providershare.ErrProviderOff
	}
	return row, nil
}

// shareModels are the provider's stored entries for ids.
func shareModels(row *jsonx.Object, ids []string) ([]providershare.Model, error) {
	out := make([]providershare.Model, 0, len(ids))
	for _, id := range ids {
		m := providershare.Model{ID: id, Name: id}
		if e := acpStoredModel(row, id); e != nil {
			_ = json.Unmarshal(jsonx.Marshal(e), &m)
		}
		if id == "" || m.ID != id {
			return nil, errors.New("unknown model")
		}
		if m.Name == "" {
			m.Name = id
		}
		out = append(out, m)
	}
	if len(out) == 0 {
		return nil, errors.New("choose at least one model")
	}
	return out, nil
}

func readShareBody(w http.ResponseWriter, r *http.Request, body []byte, over bool, v any) bool {
	if over || json.Unmarshal(body, v) != nil {
		httpx.Error(w, r, 400, "Invalid request")
		return false
	}
	return true
}

func (s *Server) shareGet(w http.ResponseWriter, r *http.Request, _ []byte, _ bool) error {
	httpx.JSON(w, r, 200, s.Share.View(time.Now()))
	return nil
}

func (s *Server) shareDone(w http.ResponseWriter, r *http.Request, err error) error {
	if err != nil {
		httpx.Error(w, r, 400, err.Error())
		return nil
	}
	return s.shareGet(w, r, nil, false)
}

func (s *Server) sharePut(w http.ResponseWriter, r *http.Request, body []byte, over bool) error {
	var b struct {
		Enabled *bool `json:"enabled"`
	}
	if !readShareBody(w, r, body, over, &b) {
		return nil
	}
	if b.Enabled == nil {
		httpx.Error(w, r, 400, "enabled required")
		return nil
	}
	return s.shareDone(w, r, s.Share.SetEnabled(*b.Enabled))
}

func (s *Server) shareInvite(w http.ResponseWriter, r *http.Request, body []byte, over bool) error {
	var b struct {
		Name       string   `json:"name"`
		ProviderID string   `json:"providerId"`
		Models     []string `json:"models"`
	}
	if !readShareBody(w, r, body, over, &b) {
		return nil
	}
	if b.Name = strings.TrimSpace(b.Name); b.Name == "" || len(b.Name) > 200 {
		httpx.Error(w, r, 400, "name required")
		return nil
	}
	row, err := s.shareable(r.Context(), b.ProviderID)
	if err != nil {
		return s.shareDone(w, r, err)
	}
	models, err := shareModels(row, b.Models)
	if err != nil {
		return s.shareDone(w, r, err)
	}
	link, in, err := s.Share.Invite(providershare.Grant{Name: b.Name, ProviderID: b.ProviderID, Models: models})
	if err != nil {
		return s.shareDone(w, r, err)
	}
	httpx.JSON(w, r, 201, map[string]any{"link": link, "invite": in})
	return nil
}

func (s *Server) shareInviteDelete(w http.ResponseWriter, r *http.Request, _ []byte, _ bool) error {
	return s.shareDone(w, r, s.Share.CancelInvite(router.Param(r, "id")))
}

func (s *Server) shareMemberPut(w http.ResponseWriter, r *http.Request, body []byte, over bool) error {
	var b struct {
		Paused *bool    `json:"paused"`
		Models []string `json:"models"`
	}
	if !readShareBody(w, r, body, over, &b) {
		return nil
	}
	id := router.Param(r, "id")
	var models []providershare.Model
	if b.Models != nil {
		provider := ""
		for _, m := range s.Share.View(time.Now()).Members {
			if m.ID == id {
				provider = m.ProviderID
			}
		}
		row, err := s.shareable(r.Context(), provider)
		if err == nil {
			models, err = shareModels(row, b.Models)
		}
		if err != nil {
			return s.shareDone(w, r, err)
		}
	}
	return s.shareDone(w, r, s.Share.UpdateMember(id, b.Paused, models))
}

func (s *Server) shareMemberDelete(w http.ResponseWriter, r *http.Request, _ []byte, _ bool) error {
	return s.shareDone(w, r, s.Share.RemoveMember(router.Param(r, "id")))
}

// shareJoin trades a link for a provider here. It answers with the new
// provider's row.
func (s *Server) shareJoin(w http.ResponseWriter, r *http.Request, body []byte, over bool) error {
	var b struct {
		Link string `json:"link"`
	}
	if !readShareBody(w, r, body, over, &b) {
		return nil
	}
	if s.DB() == nil {
		httpx.Error(w, r, 503, "the database is not open yet")
		return nil
	}
	j, file, models, err := providershare.Join(r.Context(), s.shareDir(), b.Link)
	if err != nil {
		return s.shareDone(w, r, err)
	}
	ids := make([]string, len(models))
	for i, m := range models {
		ids[i] = m.ID
	}
	name := "Claude Code"
	if j.Owner != "" {
		name += " · " + j.Owner
	}
	stored, _ := json.Marshal(models)
	available, err := jsonx.Parse(stored)
	if err != nil {
		return err
	}
	row, err := s.Providers.CreateShared(r.Context(), name, acpsession.ShareCommand, []string{file}, ids, available)
	if err != nil {
		_ = os.Remove(file)
		return err
	}
	httpx.JSON(w, r, 201, row)
	return nil
}

// sweepJoined deletes the tokens of shares whose provider was deleted.
func (s *Server) sweepJoined(ctx context.Context) {
	files, _ := filepath.Glob(filepath.Join(s.shareDir(), "joined", "*.json"))
	db := s.DB()
	if len(files) == 0 || db == nil {
		return
	}
	rows, err := db.QueryContext(ctx, `SELECT "acp_args" FROM "providers" WHERE "acp_command" = ?`, acpsession.ShareCommand)
	if err != nil {
		return
	}
	defer rows.Close()
	used := map[string]bool{}
	for rows.Next() {
		var raw string
		var args []string
		if rows.Scan(&raw) != nil || json.Unmarshal([]byte(raw), &args) != nil {
			return // not sure what is in use: keep them all
		}
		for _, a := range args {
			used[filepath.Base(a)] = true
		}
	}
	if rows.Err() != nil {
		return
	}
	for _, f := range files {
		if !used[filepath.Base(f)] {
			_ = os.Remove(f)
		}
	}
}
