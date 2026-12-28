package providershare

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/yetone/alma/server-go/ai/acp"
)

// DefaultPort is where a share listens unless it is taken.
const DefaultPort = 23017

const (
	maxPerMember = 8
	maxSessions  = 24

	headerLink = "X-Alma-Share-Link" // the guest's name for the link
	headerSeen = "X-Alma-Share-Seen" // the last message this end has

	// Close codes the guest does not come back after.
	closeTakenBack = 4001
	closeAgentGone = 4002
)

// Config is what sharing needs from the server.
type Config struct {
	// Dir is where the shares and the guests' chats are kept.
	Dir  string
	Home string
	// Owner is this computer's name, as guests see it.
	Owner func() string
	// Launch is how Alma starts the provider's Claude Code here.
	Launch func(ctx context.Context, providerID string) (Launch, error)
	// Provider says whether a provider can be shared now: nil, ErrProviderOff,
	// ErrNoProvider, or that it could not be found out.
	Provider func(ctx context.Context, providerID string) error
	// Dispose ends an agent and what it started.
	Dispose func(*acp.AgentProcess)
	// Changed tells the settings page that something changed.
	Changed func()
	// Addresses are the ones a link carries (nil: Addresses).
	Addresses func() []Address
}

var (
	ErrProviderOff = errors.New("only a Claude Code provider that is on can be shared")
	ErrNoProvider  = errors.New("this provider was deleted")
)

// Host shares this computer's Claude Code.
type Host struct {
	cfg   Config
	store *store

	mu       sync.Mutex
	srv      *http.Server
	port     int
	pin      string
	sessions map[string]*session // by member id + link name
	closed   bool
}

// NewHost opens the shares kept in cfg.Dir; Start begins to listen.
func NewHost(cfg Config) *Host {
	if cfg.Changed == nil {
		cfg.Changed = func() {}
	}
	if cfg.Addresses == nil {
		cfg.Addresses = Addresses
	}
	if cfg.Provider == nil {
		cfg.Provider = func(context.Context, string) error { return nil }
	}
	if cfg.Dispose == nil {
		cfg.Dispose = func(p *acp.AgentProcess) { _ = p.Kill() }
	}
	return &Host{cfg: cfg, store: openStore(cfg.Dir), sessions: map[string]*session{}}
}

// Start listens if sharing is on.
func (h *Host) Start() error {
	var on bool
	var port int
	h.store.view(func(st *state) { on, port = st.Enabled, st.Port })
	if !on {
		return nil
	}
	return h.listen(port)
}

func (h *Host) listen(port int) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.srv != nil || h.closed {
		return nil
	}
	cert, pin, err := h.store.identity(time.Now())
	if err != nil {
		return err
	}
	// A saved port stays: the links and the guests have it.
	tries := 1
	if port == 0 {
		port, tries = DefaultPort, 20
	}
	var ln net.Listener
	for i := range tries {
		if ln, err = net.Listen("tcp4", ":"+strconv.Itoa(port+i)); err == nil {
			port += i
			break
		}
	}
	if err != nil {
		return fmt.Errorf("port %d is in use: %w", port, err)
	}
	h.port, h.pin = port, pin
	// ReadTimeout is for the handshake and the request; a chat's WebSocket is
	// free of it.
	h.srv = &http.Server{Handler: http.HandlerFunc(h.serve), ReadTimeout: 15 * time.Second, IdleTimeout: time.Minute, ErrorLog: log.New(io.Discard, "", 0)}
	ln = tls.NewListener(&nearListener{Listener: ln, open: map[netip.Addr]int{}},
		&tls.Config{MinVersion: tls.VersionTLS13, NextProtos: []string{"http/1.1"}, Certificates: []tls.Certificate{cert}})
	go func(s *http.Server) { _ = s.Serve(ln) }(h.srv)
	log.Printf("[provider-share] listening on port %d", port)
	return nil
}

// SetEnabled turns sharing on or off. Off ends the guests' chats.
func (h *Host) SetEnabled(on bool) error {
	if on {
		var port int
		h.store.view(func(st *state) { port = st.Port })
		if err := h.listen(port); err != nil {
			return err
		}
		h.mu.Lock()
		port = h.port
		h.mu.Unlock()
		if err := h.store.change(func(st *state) error { st.Enabled, st.Port = true, port; return nil }); err != nil {
			h.stop()
			return err
		}
		return nil
	}
	err := h.store.change(func(st *state) error { st.Enabled = false; return nil })
	h.stop()
	return err
}

func (h *Host) stop() {
	h.mu.Lock()
	srv := h.srv
	h.srv = nil
	h.mu.Unlock()
	if srv != nil {
		_ = srv.Close()
	}
	h.closeSessions(func(*session) bool { return true }, "sharing is off")
}

// Close ends everything, when the server stops.
func (h *Host) Close() {
	h.mu.Lock()
	h.closed = true
	h.mu.Unlock()
	h.stop()
}

func (h *Host) closeSessions(which func(*session) bool, why string) {
	h.mu.Lock()
	var list []*session
	for _, s := range h.sessions {
		if which(s) {
			list = append(list, s)
		}
	}
	h.mu.Unlock()
	var wg sync.WaitGroup
	for _, s := range list {
		wg.Go(func() { s.close(closeTakenBack, why) })
	}
	wg.Wait()
}

func (h *Host) forget(s *session) {
	h.mu.Lock()
	for k, x := range h.sessions {
		if x == s {
			delete(h.sessions, k)
		}
	}
	h.mu.Unlock()
	h.cfg.Changed()
}

// claimResume reports whether s may go on with a chat: no other session has
// it, and one whose guest has gone is ended first, so that two agents never
// write one transcript.
func (h *Host) claimResume(id string, s *session) bool {
	h.mu.Lock()
	var other *session
	for _, x := range h.sessions {
		x.mu.Lock()
		if x != s && (x.id == id || x.resuming == id) {
			other = x
		}
		x.mu.Unlock()
	}
	if other != nil && other.link.down() == 0 {
		h.mu.Unlock()
		return false
	}
	// Taken before the lock goes: of two that ask at once, one gets it.
	s.mu.Lock()
	s.resuming = id
	s.mu.Unlock()
	h.mu.Unlock()
	if other == nil {
		return true
	}
	other.close(closeAgentGone, "opened again")
	return true
}

func (h *Host) saveSession(id string, v savedSession) error {
	var stale []string
	err := h.store.change(func(st *state) error {
		if st.Sessions == nil {
			st.Sessions = map[string]savedSession{}
		}
		for k, x := range st.Sessions {
			if k != id && time.Since(x.UsedAt) > sessionKept {
				stale = append(stale, x.Dir)
				delete(st.Sessions, k)
			}
		}
		st.Sessions[id] = v
		return nil
	})
	if err == nil {
		for _, d := range stale {
			_ = os.RemoveAll(filepath.Join(h.store.dir, "s", d))
		}
	}
	return err
}

// ---- the port ----

// nearby reports whether an address is this computer's, a private network's
// or Tailscale's.
func nearby(a netip.Addr) bool {
	a = a.Unmap()
	return a.IsLoopback() || a.IsPrivate() || a.IsLinkLocalUnicast() || tailscale4.Contains(a)
}

var tailscale4 = netip.MustParsePrefix("100.64.0.0/10")

func (h *Host) serve(w http.ResponseWriter, r *http.Request) {
	addr, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil || !nearby(addr.Addr()) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	// A proxy or a tunnel (Tailscale Funnel) on this computer would bring the
	// whole internet in as 127.0.0.1.
	for _, k := range []string{"X-Forwarded-For", "Forwarded", "Tailscale-Funnel-Request", "Cf-Connecting-Ip"} {
		if r.Header.Get(k) != "" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	switch r.Method + " " + r.URL.Path {
	case "POST /share/v1/join":
		h.join(w, r)
	case "GET /share/v1/me":
		if m, ok := h.auth(w, r); ok {
			answer(w, 200, map[string]any{"owner": h.cfg.Owner(), "paused": m.Paused, "models": m.Models})
		}
	case "GET /share/v1/session":
		if m, ok := h.auth(w, r); ok {
			h.session(w, r, m)
		}
	default:
		http.NotFound(w, r)
	}
}

func answer(w http.ResponseWriter, status int, v any) {
	b, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

func refuse(w http.ResponseWriter, status int, msg string) {
	answer(w, status, map[string]any{"error": msg})
}

func (h *Host) auth(w http.ResponseWriter, r *http.Request) (member, bool) {
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	m, ok := h.store.byToken(token)
	if !ok || r.Header.Get("Origin") != "" {
		refuse(w, http.StatusUnauthorized, "this share has been taken back")
		return m, false
	}
	return m, true
}

func (h *Host) join(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&b); err != nil || b.Code == "" || r.Header.Get("Origin") != "" {
		refuse(w, http.StatusBadRequest, "code required")
		return
	}
	m, token, err := h.store.redeem(b.Code, time.Now())
	if errors.Is(err, errInvite) {
		refuse(w, http.StatusGone, err.Error())
		return
	}
	if err != nil {
		log.Printf("[provider-share] join: %v", err)
		refuse(w, http.StatusInternalServerError, "the share could not be saved")
		return
	}
	h.cfg.Changed()
	h.mu.Lock()
	port := h.port
	h.mu.Unlock()
	answer(w, 200, map[string]any{"token": token, "owner": h.cfg.Owner(), "models": m.Models, "hosts": hostPorts(h.cfg.Addresses(), port)})
}

func (h *Host) session(w http.ResponseWriter, r *http.Request, m member) {
	name := r.Header.Get(headerLink)
	seen, err := strconv.ParseUint(r.Header.Get(headerSeen), 10, 64)
	if name == "" || len(name) > 64 || err != nil {
		refuse(w, http.StatusBadRequest, "bad request")
		return
	}
	if m.Paused {
		refuse(w, http.StatusForbidden, "this share is paused by its owner")
		return
	}
	key := m.ID + "/" + name
	h.mu.Lock()
	s := h.sessions[key]
	switch {
	case s != nil:
	case seen > 0: // the owner's Alma was restarted, or gave up waiting
		h.mu.Unlock()
		refuse(w, http.StatusGone, "the chat has ended on the computer that shares it")
		return
	default:
		n := 0
		for k := range h.sessions {
			if strings.HasPrefix(k, m.ID+"/") {
				n++
			}
		}
		if h.closed || h.srv == nil || n >= maxPerMember || len(h.sessions) >= maxSessions {
			h.mu.Unlock()
			refuse(w, http.StatusTooManyRequests, "too many chats are open on this share; close one and try again")
			return
		}
		s = h.newSession(m.ID)
		h.sessions[key] = s
	}
	h.mu.Unlock()

	w.Header().Set(headerSeen, strconv.FormatUint(s.link.received(), 10))
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionContextTakeover})
	if err != nil {
		if s.link.received() == 0 {
			s.close(closeAgentGone, "")
		}
		return
	}
	_ = h.store.changeMember(m.ID, func(x *member) { x.LastSeen = time.Now() })
	h.cfg.Changed()
	err = s.link.serve(conn, seen)
	if websocket.CloseStatus(err) == websocket.StatusNormalClosure {
		s.close(websocket.StatusNormalClosure, "") // the guest is done with the chat
		return
	}
	time.AfterFunc(reconnectGrace, func() {
		if s.link.down() >= reconnectGrace {
			s.close(closeAgentGone, "the connection was lost")
		}
	})
}

// ---- for the settings page ----

// Address is one way to reach this computer.
type Address struct {
	IP        string `json:"ip"`
	Tailscale bool   `json:"tailscale"`
}

// Addresses are this computer's, Tailscale's first: it works from anywhere
// and is encrypted.
func Addresses() []Address {
	var out []Address
	ifs, _ := net.Interfaces()
	for _, i := range ifs {
		if i.Flags&net.FlagUp == 0 || i.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := i.Addrs()
		for _, a := range addrs {
			p, err := netip.ParsePrefix(a.String())
			if err != nil || !p.Addr().Is4() || p.Addr().IsLinkLocalUnicast() || !nearby(p.Addr()) {
				continue
			}
			out = append(out, Address{IP: p.Addr().String(), Tailscale: tailscale4.Contains(p.Addr())})
		}
	}
	slices.SortStableFunc(out, func(a, b Address) int {
		switch {
		case a.Tailscale == b.Tailscale:
			return 0
		case a.Tailscale:
			return -1
		}
		return 1
	})
	return out
}

func hostPorts(as []Address, port int) []string {
	out := make([]string, len(as))
	for i, a := range as {
		out[i] = net.JoinHostPort(a.IP, strconv.Itoa(port))
	}
	return out
}

// MemberView is a person as the settings page shows him.
type MemberView struct {
	ID         string  `json:"id"`
	Name       string  `json:"name"`
	ProviderID string  `json:"providerId"`
	Models     []Model `json:"models"`
	Paused     bool    `json:"paused"`
	Chats      int     `json:"chats"` // open now
	JoinedAt   string  `json:"joinedAt"`
	LastSeen   string  `json:"lastSeen,omitempty"`
	Usage      Usage   `json:"usage"` // of the last 30 days
}

// InviteView is a link nobody has used yet.
type InviteView struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	ProviderID string `json:"providerId"`
	ExpiresAt  string `json:"expiresAt"`
}

// View is GET /api/provider-share.
type View struct {
	Enabled   bool         `json:"enabled"`
	Listening bool         `json:"listening"`
	Port      int          `json:"port"`
	Addresses []Address    `json:"addresses"`
	Members   []MemberView `json:"members"`
	Invites   []InviteView `json:"invites"`
}

// View reads the state.
func (h *Host) View(now time.Time) View {
	v := View{Addresses: h.cfg.Addresses(), Members: []MemberView{}, Invites: []InviteView{}}
	open := map[string]int{}
	h.mu.Lock()
	v.Listening, v.Port = h.srv != nil, h.port
	for k := range h.sessions {
		id, _, _ := strings.Cut(k, "/")
		open[id]++
	}
	h.mu.Unlock()
	h.store.view(func(st *state) {
		v.Enabled = st.Enabled
		for _, m := range st.Members {
			x := MemberView{ID: m.ID, Name: m.Name, ProviderID: m.ProviderID, Models: m.Models, Paused: m.Paused, Chats: open[m.ID],
				JoinedAt: m.JoinedAt.UTC().Format(time.RFC3339), Usage: m.usage(now)}
			if !m.LastSeen.IsZero() {
				x.LastSeen = m.LastSeen.UTC().Format(time.RFC3339)
			}
			v.Members = append(v.Members, x)
		}
		for _, i := range st.Invites {
			if now.Before(i.ExpiresAt) {
				v.Invites = append(v.Invites, InviteView{ID: i.ID, Name: i.Name, ProviderID: i.ProviderID, ExpiresAt: i.ExpiresAt.UTC().Format(time.RFC3339)})
			}
		}
	})
	return v
}

// Invite makes a link that lets one person in, once, within a day.
func (h *Host) Invite(g Grant) (string, InviteView, error) {
	h.mu.Lock()
	port, pin, on := h.port, h.pin, h.srv != nil
	h.mu.Unlock()
	if !on {
		return "", InviteView{}, errors.New("sharing is off")
	}
	hosts := hostPorts(h.cfg.Addresses(), port)
	if len(hosts) == 0 {
		return "", InviteView{}, errors.New("this computer is on no local network and not on Tailscale")
	}
	code, in, err := h.store.createInvite(g, time.Now())
	if err != nil {
		return "", InviteView{}, err
	}
	// The other addresses come along for a guest who cannot reach the first.
	link := "alma-share://" + hosts[0] + "/#" + code + "." + pin
	if len(hosts) > 1 {
		link += "," + strings.Join(hosts[1:], ",")
	}
	return link, InviteView{ID: in.ID, Name: in.Name, ProviderID: in.ProviderID, ExpiresAt: in.ExpiresAt.UTC().Format(time.RFC3339)}, nil
}

// CancelInvite takes a link back.
func (h *Host) CancelInvite(id string) error {
	return h.store.change(func(st *state) error {
		st.Invites = slices.DeleteFunc(st.Invites, func(x invite) bool { return x.ID == id })
		return nil
	})
}

// UpdateMember pauses a person or changes the models he may use. Both end his
// open chats: a running agent has the models it was started with.
func (h *Host) UpdateMember(id string, paused *bool, models []Model) error {
	err := h.store.changeMember(id, func(m *member) {
		if paused != nil {
			m.Paused = *paused
		}
		if models != nil {
			m.Models = models
		}
	})
	if err != nil {
		return err
	}
	if models != nil || paused != nil && *paused {
		h.closeSessions(func(s *session) bool { return s.member == id }, "the owner changed this share")
	}
	return nil
}

// ProvidersChanged ends the chats on a provider that was turned off, and takes
// back the shares of one that was deleted: its page, where they could be
// removed, is gone with it.
func (h *Host) ProvidersChanged(ctx context.Context) {
	used := map[string]bool{}
	h.store.view(func(st *state) {
		for _, m := range st.Members {
			used[m.ProviderID] = true
		}
		for _, i := range st.Invites {
			used[i.ProviderID] = true
		}
	})
	for id := range used {
		err := h.cfg.Provider(ctx, id)
		if !errors.Is(err, ErrProviderOff) && !errors.Is(err, ErrNoProvider) {
			continue
		}
		var members []string
		h.store.view(func(st *state) {
			for _, m := range st.Members {
				if m.ProviderID == id {
					members = append(members, m.ID)
				}
			}
		})
		if errors.Is(err, ErrProviderOff) {
			h.closeSessions(func(s *session) bool { return slices.Contains(members, s.member) }, errOff.Error())
			continue
		}
		err = h.store.change(func(st *state) error {
			st.Invites = slices.DeleteFunc(st.Invites, func(i invite) bool { return i.ProviderID == id })
			return nil
		})
		for _, m := range members {
			if e := h.RemoveMember(m); err == nil {
				err = e
			}
		}
		if err != nil {
			log.Printf("[provider-share] a deleted provider: %v", err)
		}
		h.cfg.Changed()
	}
}

// RemoveMember ends a person's access and deletes his chats here.
func (h *Host) RemoveMember(id string) error {
	err := h.store.change(func(st *state) error {
		i := slices.IndexFunc(st.Members, func(m member) bool { return m.ID == id })
		if i < 0 {
			return errNoMember
		}
		st.Members = slices.Delete(st.Members, i, i+1)
		for k, s := range st.Sessions {
			if s.Member == id {
				delete(st.Sessions, k)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	h.closeSessions(func(s *session) bool { return s.member == id }, "this share has been taken back")
	removeFolder(filepath.Join(h.store.dir, "s", id))
	return nil
}

// removeFolder deletes the folder of an agent that was just ended. Windows
// keeps it for as long as the process is not quite gone.
func removeFolder(dir string) {
	for wait := 50 * time.Millisecond; ; wait *= 2 {
		err := os.RemoveAll(dir)
		if err == nil {
			return
		}
		if wait > 4*time.Second {
			log.Printf("[provider-share] a chat folder was not deleted: %v", err)
			return
		}
		time.Sleep(wait)
	}
}
