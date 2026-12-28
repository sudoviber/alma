package providershare

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"sync"
	"time"
)

// The connection is TLS with a certificate of the owner's own making. No
// authority vouches for it: the link carries its fingerprint, and the guest
// talks to nobody else. A private address is not an identity, on the next
// network 192.168.1.20 is a stranger, and whoever answers there would get the
// token and could ask for tools to run.

// pinOf is a certificate's fingerprint as a link has it.
func pinOf(der []byte) string {
	h := sha256.Sum256(der)
	return base64.RawURLEncoding.EncodeToString(h[:])
}

// identity is this computer's certificate, made the first time.
func (s *store) identity(now time.Time) (cert tls.Certificate, pin string, err error) {
	var der, key []byte
	s.view(func(st *state) { der, key = st.Cert, st.Key })
	if len(der) == 0 || len(key) == 0 {
		priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return cert, "", err
		}
		tpl := &x509.Certificate{SerialNumber: big.NewInt(now.UnixNano()), Subject: pkix.Name{CommonName: "Alma"},
			NotBefore: now.Add(-24 * time.Hour), NotAfter: now.AddDate(100, 0, 0)}
		if der, err = x509.CreateCertificate(rand.Reader, tpl, tpl, &priv.PublicKey, priv); err != nil {
			return cert, "", err
		}
		if key, err = x509.MarshalPKCS8PrivateKey(priv); err != nil {
			return cert, "", err
		}
		if err = s.change(func(st *state) error { st.Cert, st.Key = der, key; return nil }); err != nil {
			return cert, "", err
		}
	}
	priv, err := x509.ParsePKCS8PrivateKey(key)
	if err != nil {
		return cert, "", err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv}, pinOf(der), nil
}

var errStranger = errors.New("another computer answers at this address")

// pinned is a client that talks to the computer with this fingerprint only,
// straight, whatever proxy is set, and is not sent anywhere else by it.
func pinned(pin string) *http.Client {
	return &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{Proxy: nil, TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS13,
			// Verified below, against the link instead of an authority.
			InsecureSkipVerify: true,
			VerifyConnection: func(cs tls.ConnectionState) error {
				if pin == "" || len(cs.PeerCertificates) == 0 || pinOf(cs.PeerCertificates[0].Raw) != pin {
					return errStranger
				}
				return nil
			},
		}},
	}
}

const (
	maxConns        = 256
	maxConnsPerAddr = 32
)

// nearListener lets in computers of the private networks only, and none of
// them more than its part: a connection costs a file descriptor of Alma's
// before anybody has shown a token.
type nearListener struct {
	net.Listener
	mu    sync.Mutex
	open  map[netip.Addr]int
	total int
}

func (l *nearListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		ap, err := netip.ParseAddrPort(c.RemoteAddr().String())
		if a := ap.Addr().Unmap(); err == nil && nearby(a) && l.take(a) {
			return &nearConn{Conn: c, free: sync.OnceFunc(func() { l.give(a) })}, nil
		}
		_ = c.Close()
	}
}

func (l *nearListener) take(a netip.Addr) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.total >= maxConns || l.open[a] >= maxConnsPerAddr {
		return false
	}
	l.total++
	l.open[a]++
	return true
}

func (l *nearListener) give(a netip.Addr) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.total--
	if l.open[a]--; l.open[a] == 0 {
		delete(l.open, a)
	}
}

type nearConn struct {
	net.Conn
	free func()
}

func (c *nearConn) Close() error { c.free(); return c.Conn.Close() }
