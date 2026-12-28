// Package providershare lends this computer's Claude Code to another Alma, over
// the local network or Tailscale.
//
// The agent runs on the computer that shares it (host.go, session.go), signed
// in as its owner, in an empty folder and with none of its own file or shell
// tools. The tools it has are the ones mcp.go offers, and every call goes to
// the other computer, whose bridge (bridge.go) runs it in that person's
// project and asks that person first. To their Alma the bridge is one more
// ACP agent, so the chat, the tool cards and the approvals are the usual ones.
//
// What crosses the network is a handful of messages of our own (session.go
// lists them), never ACP: a guest who sends his own frames can start a chat,
// talk, stop, and pick a model, and has no field to put a command, a path or
// an option for this computer in.
package providershare

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

const (
	inviteLife    = 24 * time.Hour
	sessionKept   = 30 * 24 * time.Hour
	usageDaysKept = 30
)

// Model is one model a share offers.
type Model struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	// Capabilities is what the owner's Alma knows of the model (its thinking
	// depths and so on), as it stores it.
	Capabilities json.RawMessage `json:"capabilities,omitempty"`
}

// Grant is what an invite gives: which of the owner's providers, and which
// of its models.
type Grant struct {
	Name       string  `json:"name"` // who it is for
	ProviderID string  `json:"providerId"`
	Models     []Model `json:"models"`
}

type invite struct {
	Grant
	ID        string    `json:"id"`
	CodeHash  string    `json:"codeHash"`
	CreatedAt time.Time `json:"createdAt"`
	ExpiresAt time.Time `json:"expiresAt"`
}

type member struct {
	Grant
	ID        string    `json:"id"`
	TokenHash string    `json:"tokenHash"`
	Paused    bool      `json:"paused,omitempty"`
	JoinedAt  time.Time `json:"joinedAt"`
	LastSeen  time.Time `json:"lastSeen,omitzero"`
	// Usage is tokens by day (UTC, 2006-01-02).
	Usage map[string]Usage `json:"usage,omitempty"`
}

// Usage is input (without what came from the cache) and output tokens.
type Usage struct {
	Input  int64 `json:"input"`
	Output int64 `json:"output"`
}

// savedSession lets a guest go on with a chat, and only with his own.
type savedSession struct {
	Member string    `json:"member"`
	Dir    string    `json:"dir"`
	UsedAt time.Time `json:"usedAt"`
}

type state struct {
	Enabled  bool                    `json:"enabled"`
	Port     int                     `json:"port,omitempty"`
	Invites  []invite                `json:"invites,omitempty"`
	Members  []member                `json:"members,omitempty"`
	Sessions map[string]savedSession `json:"sessions,omitempty"`
	// Cert and Key are who this computer is to its guests (DER).
	Cert []byte `json:"cert,omitempty"`
	Key  []byte `json:"key,omitempty"`
}

// store is share/host.json. It holds hashes, never a code or a token, and the
// key of this computer's certificate.
type store struct {
	dir string
	mu  sync.Mutex
	st  state
	err error // the file is there and could not be read: never overwritten
}

func openStore(dir string) *store {
	s := &store{dir: dir}
	b, err := os.ReadFile(s.file())
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		s.err = err
	default:
		s.err = json.Unmarshal(b, &s.st)
	}
	return s
}

func (s *store) file() string { return filepath.Join(s.dir, "host.json") }

// view reads the state under the lock.
func (s *store) view(f func(*state)) { s.mu.Lock(); defer s.mu.Unlock(); f(&s.st) }

// change edits the state and saves it; an error from f, or from the disk,
// leaves it as it was.
func (s *store) change(f func(*state) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	before, err := json.Marshal(s.st)
	if err != nil {
		return err
	}
	if err = f(&s.st); err == nil {
		var b []byte
		if b, err = json.MarshalIndent(s.st, "", "  "); err == nil {
			err = writePrivate(s.file(), b)
		}
	}
	if err != nil {
		s.st = state{}
		_ = json.Unmarshal(before, &s.st)
	}
	return err
}

// writePrivate replaces a file only its owner can read.
func writePrivate(file string, b []byte) error {
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(file), ".tmp-*") // 0600
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(f.Name(), file)
	}
	if err != nil {
		_ = os.Remove(f.Name())
	}
	return err
}

func randomText(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func randomID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func hashOf(secret string) string {
	h := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(h[:])
}

func sameHash(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

func (s *store) createInvite(g Grant, now time.Time) (code string, in invite, err error) {
	code = randomText(24)
	in = invite{Grant: g, ID: randomID(), CodeHash: hashOf(code), CreatedAt: now, ExpiresAt: now.Add(inviteLife)}
	err = s.change(func(st *state) error {
		st.Invites = slices.DeleteFunc(st.Invites, func(x invite) bool { return !now.Before(x.ExpiresAt) })
		st.Invites = append(st.Invites, in)
		return nil
	})
	return code, in, err
}

var errInvite = errors.New("this link has expired or has already been used")

// redeem trades a code for a member and his token. A code works once.
func (s *store) redeem(code string, now time.Time) (m member, token string, err error) {
	token = randomText(32)
	h := hashOf(code)
	err = s.change(func(st *state) error {
		i := slices.IndexFunc(st.Invites, func(x invite) bool { return sameHash(x.CodeHash, h) && now.Before(x.ExpiresAt) })
		if i < 0 {
			return errInvite
		}
		m = member{Grant: st.Invites[i].Grant, ID: randomID(), TokenHash: hashOf(token), JoinedAt: now}
		st.Invites = slices.Delete(st.Invites, i, i+1)
		st.Members = append(st.Members, m)
		return nil
	})
	return m, token, err
}

// byToken is the member a token belongs to, paused or not.
func (s *store) byToken(token string) (m member, ok bool) {
	if token == "" {
		return m, false
	}
	h := hashOf(token)
	s.view(func(st *state) {
		for _, x := range st.Members {
			if sameHash(x.TokenHash, h) {
				m, ok = x, true
			}
		}
	})
	return m, ok
}

func (s *store) member(id string) (m member, ok bool) {
	s.view(func(st *state) {
		if i := slices.IndexFunc(st.Members, func(x member) bool { return x.ID == id }); i >= 0 {
			m, ok = st.Members[i], true
		}
	})
	return m, ok
}

var errNoMember = errors.New("no such person")

func (s *store) changeMember(id string, f func(*member)) error {
	return s.change(func(st *state) error {
		i := slices.IndexFunc(st.Members, func(x member) bool { return x.ID == id })
		if i < 0 {
			return errNoMember
		}
		f(&st.Members[i])
		return nil
	})
}

func (s *store) addUsage(id string, u Usage, now time.Time) error {
	return s.changeMember(id, func(m *member) {
		if m.Usage == nil {
			m.Usage = map[string]Usage{}
		}
		day := now.UTC().Format(time.DateOnly)
		x := m.Usage[day]
		m.Usage[day] = Usage{x.Input + u.Input, x.Output + u.Output}
		oldest := now.UTC().AddDate(0, 0, -usageDaysKept).Format(time.DateOnly)
		for d := range m.Usage {
			if d <= oldest {
				delete(m.Usage, d)
			}
		}
	})
}

// usage is the last 30 days' total.
func (m member) usage(now time.Time) (u Usage) {
	oldest := now.UTC().AddDate(0, 0, -usageDaysKept).Format(time.DateOnly)
	for d, x := range m.Usage {
		if d > oldest {
			u.Input, u.Output = u.Input+x.Input, u.Output+x.Output
		}
	}
	return u
}

func (m member) allows(model string) bool {
	return slices.ContainsFunc(m.Models, func(x Model) bool { return x.ID == model })
}

// Joined is what the guest keeps of a share: share/joined/<id>.json, read by
// the bridge. The token is in no command line and in no database row.
type Joined struct {
	ID    string `json:"id"`
	Owner string `json:"owner"`
	// Hosts are the owner's addresses (host:port), the one that worked first.
	Hosts []string `json:"hosts"`
	Token string   `json:"token"`
	// Pin is the fingerprint of the owner's certificate.
	Pin string `json:"pin"`
}

func readJoined(file string) (j Joined, err error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return j, err
	}
	return j, json.Unmarshal(b, &j)
}
