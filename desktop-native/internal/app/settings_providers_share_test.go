package app

import (
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
)

const shareProviders = `[
{"id":"claude-code-acp","name":"Claude Code (ACP)","type":"acp","apiKey":"acp-provider","acpCommand":"claude-code-acp","acpArgs":[],"enabled":true,"models":["sonnet","opus"],"availableModels":[{"id":"sonnet","name":"Sonnet"},{"id":"opus","name":"Opus"},{"id":"haiku","name":"Haiku"}]},
{"id":"lent","name":"Claude Code · Studio","type":"acp","apiKey":"acp-provider","acpCommand":"alma-share","acpArgs":["/data/share/joined/secret-file.json"],"enabled":true,"models":["opus"],"availableModels":[{"id":"opus","name":"Opus"}]}
]`

const shareStateOn = `{"enabled":true,"listening":true,"port":23017,"members":[
{"id":"m1","name":"Ann","providerId":"claude-code-acp","models":[{"id":"opus","name":"Opus"},{"id":"sonnet","name":"Sonnet"}],"chats":1,"usage":{"input":1200000,"output":34567}},
{"id":"m2","name":"Bo","providerId":"claude-code-acp","models":[{"id":"sonnet","name":"Sonnet"}],"paused":true,"usage":{"input":0,"output":0}},
{"id":"m3","name":"Elsewhere","providerId":"other","models":[],"usage":{"input":0,"output":0}}],
"invites":[{"id":"i1","name":"Cleo","providerId":"claude-code-acp","expiresAt":"2099-01-01T00:00:00Z"}]}`

type shareCall struct{ method, path, body string }

func shareHarness(t *testing.T, state string) (*settingsHarness, chan shareCall) {
	prev := frQsProbe
	frQsProbe = func() []string { return nil }
	t.Cleanup(func() { frQsProbe = prev })
	calls := make(chan shareCall, 20)
	sh := newSettingsHarnessWith(t, "providers", 860, func(w http.ResponseWriter, r *http.Request) bool {
		p := strings.TrimSuffix(r.URL.Path, "/")
		switch {
		case r.Method == http.MethodGet && p == "/api/providers":
			_, _ = w.Write([]byte(shareProviders))
		case strings.HasPrefix(p, "/api/provider-share"):
			if r.Method != http.MethodGet {
				b, _ := io.ReadAll(r.Body)
				calls <- shareCall{r.Method, p, string(b)}
			}
			switch p {
			case "/api/provider-share/invites":
				_, _ = w.Write([]byte(`{"link":"alma-share://100.101.102.103:23017/#k3J9fQ.x7Pz,192.168.1.4:23017","invite":{}}`))
			case "/api/provider-share/join":
				_, _ = w.Write([]byte(`{"id":"lent","name":"Claude Code · Studio","type":"acp"}`))
			default:
				if state == "" {
					http.NotFound(w, r)
					return true
				}
				_, _ = w.Write([]byte(state))
			}
		default:
			return false
		}
		return true
	})
	if os.Getenv("ALMA_SETTINGS_SHOTS") != "" {
		sh.tt.SetScale(2)
	}
	return sh, calls
}

func (sh *settingsHarness) waitText(t *testing.T, s string) {
	t.Helper()
	for range 200 {
		if sh.tt.HasText(s) {
			sh.frames(25)
			return
		}
		sh.frames(1)
	}
	t.Fatalf("no %q in %q", s, sh.tt.Texts())
}

func shareNext(t *testing.T, sh *settingsHarness, calls chan shareCall) shareCall {
	t.Helper()
	for range 400 {
		select {
		case c := <-calls:
			return c
		default:
			sh.frames(1)
		}
	}
	t.Fatal("nothing was sent")
	return shareCall{}
}

func TestShareAClaudeCode(t *testing.T) {
	sh, calls := shareHarness(t, shareStateOn)
	st := sh.a.provState()
	st.active = "claude-code-acp"
	sh.waitText(t, "Ann")
	for _, s := range []string{"Share this Claude Code", "In use now · Opus, Sonnet · 1,234,567 tokens in 30 days", "Bo", "Cleo", "Create link"} {
		if !sh.tt.HasText(s) {
			t.Errorf("no %q in %q", s, sh.tt.Texts())
		}
	}
	if sh.tt.HasText("Elsewhere") {
		t.Error("a person of another provider is here")
	}
	voiceShot(t, sh, "share-on")

	if err := sh.tt.Click("Create link"); err != nil {
		t.Fatal(err)
	}
	sh.waitText(t, "Who is it for?")
	st.share.invite.name = "Dee"
	sh.frames(25)
	voiceShot(t, sh, "share-invite")
	sh.a.provShareInvite(st)
	if c := shareNext(t, sh, calls); c.path != "/api/provider-share/invites" || c.body != `{"models":["sonnet","opus"],"name":"Dee","providerId":"claude-code-acp"}` {
		t.Errorf("sent %+v", c)
	}
	sh.waitText(t, "Copy")
	voiceShot(t, sh, "share-link")
}

func TestShareIsOffAtFirst(t *testing.T) {
	sh, calls := shareHarness(t, `{"enabled":false,"members":[],"invites":[]}`)
	sh.a.provState().active = "claude-code-acp"
	sh.waitText(t, "Share this Claude Code")
	if sh.tt.HasText("Create link") {
		t.Error("a link can be made while sharing is off")
	}
	voiceShot(t, sh, "share-off")
	select {
	case c := <-calls:
		t.Errorf("sent %+v by itself", c)
	default:
	}
}

func TestAServerWithoutSharing(t *testing.T) {
	sh, _ := shareHarness(t, "")
	sh.a.provState().active = "claude-code-acp"
	sh.waitText(t, "Haiku")
	if sh.tt.HasText("Share with others") {
		t.Error("sharing is offered by a server that has none")
	}
}

func TestASharedProviderHasNoCommand(t *testing.T) {
	sh, _ := shareHarness(t, shareStateOn)
	st := sh.a.provState()
	st.active = "lent"
	sh.waitText(t, "Shared with you")
	for _, s := range sh.tt.Texts() {
		if strings.Contains(s, "secret-file") || s == "Command" || s == "Share with others" {
			t.Errorf("the page shows %q", s)
		}
	}
	voiceShot(t, sh, "share-lent")
	st.share.join.open = true
	sh.waitText(t, "Paste the link you were sent.")
	voiceShot(t, sh, "share-join")
}
