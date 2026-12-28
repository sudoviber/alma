package providershare

import (
	"errors"
	"net/netip"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
)

var errLink = errors.New("this is not a link from Alma's “Share Claude Code”")

func contains(list []string, s string) bool { return slices.Contains(list, s) }

func joinedFile(dir, id string) string { return filepath.Join(dir, "joined", id+".json") }

// validHost: an address on a private network or Tailscale, as ip:port. A
// link, or an owner, cannot send this computer's requests anywhere else.
func validHost(h string) bool {
	a, err := netip.ParseAddrPort(h)
	return err == nil && a.Port() != 0 && nearby(a.Addr())
}

// parseLink reads alma-share://<host>/#<code>.<pin>[,<host>...].
func parseLink(link string) (hosts []string, code, pin string, err error) {
	u, err := url.Parse(strings.TrimSpace(link))
	if err != nil || u.Scheme != "alma-share" || strings.Trim(u.Path, "/") != "" || u.User != nil {
		return nil, "", "", errLink
	}
	secret, rest, _ := strings.Cut(u.Fragment, ",")
	code, pin, _ = strings.Cut(secret, ".")
	for _, h := range append([]string{u.Host}, strings.Split(rest, ",")...) {
		if h != "" && validHost(h) && !contains(hosts, h) {
			hosts = append(hosts, h)
		}
	}
	if code == "" || pin == "" || len(hosts) == 0 {
		return nil, "", "", errLink
	}
	return hosts, code, pin, nil
}
