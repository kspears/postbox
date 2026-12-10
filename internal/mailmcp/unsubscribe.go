package mailmcp

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/textproto"
	"net/url"
	"slices"
	"strings"
	"time"
)

// Reasons an unsubscribe could not be made (spec, "Unsubscribe").
const (
	reasonNoOneClick  = "no one-click unsubscribe"
	reasonNotVerified = "sender not verified"
	reasonUnreachable = "sender could not be reached"
)

// unsubscribeHeaders are the header fields the checks read.
var unsubscribeHeaders = []string{"List-Unsubscribe", "List-Unsubscribe-Post", "DKIM-Signature", "Authentication-Results"}

// oneClick checks a message's headers against every condition for a one-click unsubscribe
// and returns the address to send it to, or the reason it cannot be sent.
func oneClick(h textproto.MIMEHeader) (*url.URL, string) {
	// A second copy of either header could be prepended to a signed message: the signature
	// covers the bottom-most copy and Get returns the topmost.
	if len(h.Values("List-Unsubscribe")) != 1 || len(h.Values("List-Unsubscribe-Post")) != 1 ||
		strings.TrimSpace(h.Get("List-Unsubscribe-Post")) != "List-Unsubscribe=One-Click" {
		return nil, reasonNoOneClick
	}
	target := firstHTTPS(h.Get("List-Unsubscribe"))
	if target == nil || !publicHostForm(target) {
		return nil, reasonNoOneClick
	}
	ars := h.Values("Authentication-Results")
	if len(ars) == 0 {
		return nil, reasonNotVerified
	}
	results := parseAuthResults(ars[0]) // the topmost: the mail server's own
	var sigs []map[string]string
	for _, sig := range h.Values("DKIM-Signature") {
		sigs = append(sigs, dkimTags(sig))
	}
	for _, tags := range sigs {
		if tags["d"] == "" || !coversUnsubscribe(tags) || !dkimPass(results, tags["d"], tags["s"], tags["b"]) {
			continue
		}
		// Every signature that a pass for this domain and selector could belong to must
		// cover the headers, or an added signature could borrow another's pass.
		if !slices.ContainsFunc(sigs, func(o map[string]string) bool {
			return strings.EqualFold(o["d"], tags["d"]) && strings.EqualFold(o["s"], tags["s"]) && !coversUnsubscribe(o)
		}) {
			return target, ""
		}
	}
	return nil, reasonNotVerified
}

// firstHTTPS returns the first https address in a List-Unsubscribe value, or nil.
func firstHTTPS(v string) *url.URL {
	for {
		open := strings.IndexByte(v, '<')
		if open < 0 {
			return nil
		}
		end := strings.IndexByte(v[open:], '>')
		if end < 0 {
			return nil
		}
		raw := strings.TrimSpace(v[open+1 : open+end])
		v = v[open+end+1:]
		if u, err := url.Parse(raw); err == nil && strings.EqualFold(u.Scheme, "https") {
			return u
		}
	}
}

// publicHostForm reports whether an address names its host by name, not by IP address, and
// uses port 443.
func publicHostForm(u *url.URL) bool {
	host := u.Hostname()
	if host == "" || u.User != nil {
		return false
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return false
	}
	if strings.HasPrefix(u.Host, "[") {
		return false
	}
	return u.Port() == "" || u.Port() == "443"
}

// dkimTags reads a DKIM-Signature's tag list (RFC 6376 section 3.2), white space removed.
func dkimTags(v string) map[string]string {
	out := map[string]string{}
	v = strings.Map(func(r rune) rune {
		if r == ' ' || r == '\t' || r == '\r' || r == '\n' {
			return -1
		}
		return r
	}, v)
	for _, t := range strings.Split(v, ";") {
		if k, val, ok := strings.Cut(t, "="); ok {
			out[strings.ToLower(k)] = val
		}
	}
	return out
}

func coversUnsubscribe(tags map[string]string) bool {
	return signs(tags["h"], "List-Unsubscribe") && signs(tags["h"], "List-Unsubscribe-Post")
}

// signs reports whether a signature's h= list names field.
func signs(h, field string) bool {
	for _, f := range strings.Split(h, ":") {
		if strings.EqualFold(f, field) {
			return true
		}
	}
	return false
}

// refusedRanges are destinations the unsubscribe request may not go to.
var refusedRanges = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("::/96"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("2001::/32"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
}

// globalUnicast reports whether a is an address an unsubscribe request may go to: globally
// routable unicast, and none of the ranges above.
func globalUnicast(a netip.Addr) bool {
	a = a.Unmap()
	if !a.IsGlobalUnicast() || a.IsPrivate() {
		return false
	}
	for _, p := range refusedRanges {
		if p.Contains(a) {
			return false
		}
	}
	return true
}

// unsubscriber sends one-click unsubscribe requests.
type unsubscriber struct {
	ownName string
	lookup  func(ctx context.Context, host string) ([]netip.Addr, error)
	allow   func(netip.Addr) bool
	tls     *tls.Config
}

func newUnsubscriber(ownName string, roots *tls.Config) *unsubscriber {
	return &unsubscriber{
		ownName: ownName,
		lookup: func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		},
		allow: globalUnicast,
		tls:   roots,
	}
}

var errRefusedAddress = errors.New("the unsubscribe address is not a public host")

// checkedAddrs resolves host and returns its addresses only when every one may be reached
// and none is the mail server's own.
func (u *unsubscriber) checkedAddrs(ctx context.Context, host string) ([]netip.Addr, error) {
	addrs, err := u.lookup(ctx, host)
	if err != nil || len(addrs) == 0 {
		return nil, errRefusedAddress
	}
	var own []netip.Addr
	if u.ownName != "" {
		if own, err = u.lookup(ctx, u.ownName); err != nil || len(own) == 0 {
			return nil, errRefusedAddress
		}
	}
	for _, a := range addrs {
		a = a.Unmap()
		if !u.allow(a) {
			return nil, errRefusedAddress
		}
		for _, o := range own {
			if o.Unmap() == a {
				return nil, errRefusedAddress
			}
		}
	}
	return addrs, nil
}

// send makes the one POST. The answer is "" on a 2xx, otherwise the reason.
func (u *unsubscriber) send(ctx context.Context, target *url.URL) string {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	dialer := &net.Dialer{}
	client := &http.Client{
		Transport: &http.Transport{
			Proxy: nil,
			// Connect to an address that passed the check; it is never resolved a second time.
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				host, port, err := net.SplitHostPort(addr)
				if err != nil {
					return nil, err
				}
				addrs, err := u.checkedAddrs(ctx, host)
				if err != nil {
					return nil, err
				}
				var last error
				for _, a := range addrs {
					c, err := dialer.DialContext(ctx, "tcp", netip.AddrPortFrom(a.Unmap(), mustPort(port)).String())
					if err == nil {
						return c, nil
					}
					last = err
				}
				return nil, last
			},
			TLSClientConfig:   u.tls,
			DisableKeepAlives: true,
			ForceAttemptHTTP2: true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.String(), strings.NewReader("List-Unsubscribe=One-Click"))
	if err != nil {
		return reasonNoOneClick
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client.Do(req)
	if err != nil {
		return reasonUnreachable
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode/100 == 2 {
		return ""
	}
	return fmt.Sprintf("sender answered %d", resp.StatusCode)
}

func mustPort(p string) uint16 {
	var n uint16
	fmt.Sscan(p, &n)
	return n
}
