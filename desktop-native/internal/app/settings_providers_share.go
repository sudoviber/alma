package app

import (
	"context"
	"slices"
	"strings"

	"github.com/egoist/mygo/ui"

	"github.com/yetone/alma/desktop-native/internal/api"
	"github.com/yetone/alma/desktop-native/internal/i18n"
	"github.com/yetone/alma/desktop-native/internal/theme"
)

// Lending this computer's Claude Code to another Alma, and using one that is
// lent (server-go/internal/providershare).

// provSharedCommand is the acpCommand of a provider somebody else shares.
const provSharedCommand = "alma-share"

func shareT(key string, args ...any) string {
	return provT("settings.providersUi.share."+key, args...)
}

// provShare is the page's state of both.
type provShare struct {
	asked bool
	state *api.ShareState // nil until read, and on a server without sharing
	busy  bool

	invite struct {
		open     bool
		pres     presence
		provider string
		name     string
		models   []string
		busy     bool
		link     string // made: the dialog shows it
		seq      int    // which opening of the dialog this is
	}
	join struct {
		open bool
		pres presence
		link string
		busy bool
	}
	remove     string // the member asked about
	removeOpen bool
}

// provShareRun does a write in the background and shows what came of it.
func (a *App) provShareRun(st *provState, fn func(context.Context, *api.Client) (*api.ShareState, error)) {
	if a.client == nil || st.share.busy {
		return
	}
	st.share.busy = true
	client := a.client
	go func() {
		s, err := fn(a.ctx, client)
		a.update(func() {
			st.share.busy = false
			if err != nil {
				a.showError(d6ErrText(err))
				return
			}
			st.share.state = s
		})
	}()
}

func (a *App) provShareLoad(st *provState) {
	if a.client == nil {
		return
	}
	st.share.asked = true
	client := a.client
	go func() {
		s, err := client.Share(a.ctx)
		if err != nil {
			return // an older server: the page has no sharing
		}
		a.update(func() { st.share.state = s })
	}()
}

// provShareGroup is under a Claude Code: the switch, and the people it is
// shared with.
func (a *App) provShareGroup(c *ui.Context, p *theme.Palette, st *provState, prov *api.ProvConfig) {
	if prov.AcpCommand != "claude-code-acp" {
		return
	}
	if !st.share.asked {
		a.provShareLoad(st)
	}
	s := st.share.state
	if s == nil {
		return
	}
	sGroup(c.Key("share"), p, shareT("title"), func() {
		spec := sRowSpec{title: shareT("enable"), desc: shareT("enableDesc"), control: func() {
			if sSwitch(c.Key("share-on"), p, shareT("enable"), s.Enabled) && !st.share.busy {
				on := !s.Enabled
				a.provShareRun(st, func(ctx context.Context, cl *api.Client) (*api.ShareState, error) { return cl.ShareEnable(ctx, on) })
			}
		}}
		if s.Enabled && !s.Listening {
			spec.alert = shareT("notListening")
		}
		provRow(c, p, "share-on", spec)
		if !s.Enabled {
			return
		}
		for _, m := range s.Members {
			if m.ProviderID == prov.ID {
				a.provShareMember(c, p, st, m)
			}
		}
		for _, in := range s.Invites {
			if in.ProviderID != prov.ID {
				continue
			}
			provRow(c, p, "inv-"+in.ID, sRowSpec{title: in.Name, desc: shareT("pending"), control: func() {
				if sButton(c.Key("cancel"), p, btnOutline, shareT("cancelLink"), st.share.busy).Clicked() {
					a.provShareRun(st, func(ctx context.Context, cl *api.Client) (*api.ShareState, error) {
						return cl.ShareCancelInvite(ctx, in.ID)
					})
				}
			}})
		}
		provRow(c, p, "share-add", sRowSpec{title: shareT("invite"), desc: shareT("inviteDesc"), control: func() {
			if sButton(c.Key("invite"), p, btnOutline, shareT("createLink"), !s.Listening || !prov.Enabled || len(prov.Models) == 0).Clicked() {
				d := &st.share.invite
				d.open, d.provider, d.name, d.link = true, prov.ID, "", ""
				d.seq++
				d.models = slices.Clone(prov.Models)
			}
		}})
	})
}

func (a *App) provShareMember(c *ui.Context, p *theme.Palette, st *provState, m api.ShareMember) {
	names := make([]string, len(m.Models))
	for i, x := range m.Models {
		names[i] = api.ShortModelName(x.Name)
	}
	parts := []string{strings.Join(names, ", ")}
	if n := m.Usage.Input + m.Usage.Output; n > 0 {
		parts = append(parts, shareT("tokens", "count", provGroup(n)))
	}
	switch {
	case m.Paused:
		parts = append([]string{shareT("paused")}, parts...)
	case m.Chats > 0:
		parts = append([]string{shareT("inUse")}, parts...)
	}
	provRow(c, p, "mem-"+m.ID, sRowSpec{title: m.Name, desc: strings.Join(parts, " · "), control: func() {
		ui.Row(c.Key("acts")).Gap(sgIconX).AlignItems(ui.Center).Children(func() {
			label := shareT("pause")
			if m.Paused {
				label = shareT("resume")
			}
			if sButton(c.Key("pause"), p, btnOutline, label, st.share.busy).Clicked() {
				a.provShareRun(st, func(ctx context.Context, cl *api.Client) (*api.ShareState, error) {
					return cl.SharePause(ctx, m.ID, !m.Paused)
				})
			}
			if sIconButton(c.Key("remove"), p, siProvTrash2, i18n.T("common.remove", "Remove"), swControlH, swControlH).Clicked() {
				st.share.remove, st.share.removeOpen = m.ID, true
			}
		})
	}})
}

// provShareDialogs are the page's dialogs of sharing.
func (a *App) provShareDialogs(c *ui.Context, p *theme.Palette, st *provState) {
	a.provInviteDialog(c, p, st)
	a.provJoinDialog(c, p, st)
	if st.share.removeOpen {
		id := st.share.remove
		if ui.AlertDialog(c, &st.share.removeOpen, shareT("removeConfirm"), shareT("removeDetail"), provT("settings.providersUi.cancel"), i18n.T("common.remove", "Remove")) == 1 {
			a.provShareRun(st, func(ctx context.Context, cl *api.Client) (*api.ShareState, error) { return cl.ShareRemove(ctx, id) })
		}
	}
}

func (a *App) provInviteDialog(c *ui.Context, p *theme.Palette, st *provState) {
	d := &st.share.invite
	a.provDialog(c, p, "prov-share-dialog", &d.pres, &d.open, 400, func() {
		provDialogTitle(c, p, shareT("inviteTitle"))
	}, func() {
		ui.Column(c.Key("body")).Padding(0, sgDialogPad).Gap(sgStackY).Children(func() {
			if d.link != "" {
				ui.Text(c.Key("ready"), shareT("linkReady", "name", d.name)).FontSize(textSm).LineHeight(lhSm).TextColor(p.Foreground)
				provCode(c.Key("link"), p, d.link)
				sHint(c.Key("how"), p, shareT("linkHow"), 0)
				return
			}
			ui.Column(c.Key("name")).Children(func() {
				provLabel(c, p, shareT("inviteName"))
				provInput(c.Key("sd-name"), p, &d.name, shareT("inviteNamePlaceholder"))
			})
			ui.Column(c.Key("models")).Children(func() {
				provLabel(c, p, shareT("inviteModels"))
				ui.Row(c.Key("list")).Wrap().Gap(sgIconX).Children(func() {
					prov := st.byID(d.provider)
					if prov == nil {
						return
					}
					for _, id := range prov.Models {
						name := id
						if m := st.provCapsFor(prov.ID, id); m != nil {
							name = provDisplayName(m)
						}
						if on := slices.Contains(d.models, id); sCheckChip(c.Key(id), p, name, on) {
							if on {
								d.models = slices.DeleteFunc(d.models, func(x string) bool { return x == id })
							} else {
								d.models = append(d.models, id)
							}
						}
					}
				})
			})
			sHint(c.Key("note"), p, shareT("inviteNote"), 0)
		})
	}, func() {
		if d.link != "" {
			if sButton(c.Key("sd-close"), p, btnOutline, i18n.T("common.close", "Close"), false).Clicked() {
				d.open = false
			}
			label := i18n.T("common.copy", "Copy")
			if st.copied == "share-link" {
				label = i18n.T("common.copied", "Copied")
			}
			if sButton(c.Key("sd-copy"), p, btnPrimary, label, false).Clicked() {
				a.provCopy(c, st, "share-link", d.link)
			}
			return
		}
		if sButton(c.Key("sd-cancel"), p, btnOutline, provT("settings.providersUi.cancel"), false).Clicked() {
			d.open = false
		}
		ok := strings.TrimSpace(d.name) != "" && len(d.models) > 0
		if sButton(c.Key("sd-create"), p, btnPrimary, shareT("createLink"), !ok || d.busy).Clicked() && ok {
			a.provShareInvite(st)
		}
	})
}

func (a *App) provShareInvite(st *provState) {
	d := &st.share.invite
	if a.client == nil {
		return
	}
	d.busy = true
	d.name = strings.TrimSpace(d.name)
	seq := d.seq
	client, name, provider, models := a.client, d.name, d.provider, slices.Clone(d.models)
	go func() {
		link, err := client.ShareCreateInvite(a.ctx, name, provider, models)
		a.update(func() {
			d.busy = false
			if err != nil {
				a.showError(d6ErrText(err))
				return
			}
			if d.seq == seq { // not the link of somebody it was opened for before
				d.link = link
			}
			a.provShareLoad(st)
		})
	}()
}

// provJoinDialog takes the link somebody sent.
func (a *App) provJoinDialog(c *ui.Context, p *theme.Palette, st *provState) {
	d := &st.share.join
	a.provDialog(c, p, "prov-join-dialog", &d.pres, &d.open, 400, func() {
		provDialogTitle(c, p, shareT("joinTitle"))
		provDialogDesc(c, p, shareT("joinDesc"))
	}, func() {
		ui.Column(c.Key("body")).Padding(0, sgDialogPad).Gap(sgStackY).Children(func() {
			provInput(c.Key("jd-link"), p, &d.link, "alma-share://100.64.0.1:23017/#…").Label(shareT("joinLink"))
			sHint(c.Key("note"), p, shareT("sharedDesc"), 0)
		})
	}, func() {
		if sButton(c.Key("jd-cancel"), p, btnOutline, provT("settings.providersUi.cancel"), false).Clicked() {
			d.open = false
		}
		ok := strings.TrimSpace(d.link) != ""
		if sButton(c.Key("jd-add"), p, btnPrimary, provT("settings.providersUi.addProvider"), !ok || d.busy).Clicked() && ok && a.client != nil {
			d.busy = true
			client, link := a.client, strings.TrimSpace(d.link)
			go func() {
				pr, err := client.ShareJoin(a.ctx, link)
				a.update(func() {
					d.busy = false
					if err != nil {
						a.showError(d6ErrText(err))
						return
					}
					d.open, d.link = false, ""
					st.active = pr.ID
					a.provLoad(st)
					a.provModelsChanged()
				})
			}()
		}
	})
}

// provSharedCard is a provider somebody else shares: there is no command,
// key or environment here to set.
func (a *App) provSharedCard(c *ui.Context, p *theme.Palette, st *provState, prov *api.ProvConfig) {
	h := provHeading{name: prov.Name, ptype: "acp", icon: provIconFor("claude-code-acp", prov.Icon, ""), test: prov.ID, acts: func() {
		a.provOwnActs(c, p, st, prov, false)
	}}
	a.provFrame(c, p, st, h, func() {
		sGroup(c.Key("connection"), p, provT("settings.providersUi.connection"), func() {
			provRow(c, p, "shared", sRowSpec{title: shareT("shared"), desc: shareT("sharedDesc")})
			a.provNameRow(c, p, st, prov)
		})
		a.provModelsSection(c, p, st, prov, provModelsCfg{title: provT("settings.providersUi.models"), fetch: true})
	})
}
