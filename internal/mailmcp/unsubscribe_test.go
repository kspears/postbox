package mailmcp

import (
	"context"
	"net/netip"
	"net/textproto"
	"net/url"
	"testing"
)

// Criterion 27.
func TestAuthResultsPassInsideAValue(t *testing.T) {
	for _, v := range []string{
		`mx.example.test; spf=pass smtp.mailfrom=dkim=pass@evil.example header.d=shop.example`,
		`mx.example.test; spf=pass smtp.mailfrom="x dkim=pass header.d=shop.example"@evil.example`,
		`mx.example.test; dkim=fail (dkim=pass header.d=shop.example) header.d=shop.example`,
		`mx.example.test; dkim=pass header.d=other.example`,
		`mx.example.test (dkim=pass header.d=shop.example); none`,
	} {
		if dkimPass(parseAuthResults(v), "shop.example", "s1", "xyz") {
			t.Errorf("counted as a pass: %s", v)
		}
	}
	for _, v := range []string{
		`mx.example.test; dkim=pass header.d=shop.example header.s=s1 header.b=xyz`,
		`mx.example.test 1; spf=pass smtp.mailfrom=a@shop.example;
	 dkim = pass (2048-bit key) header.d=Shop.Example`,
		`mx.example.test; dkim=pass reason="good signature" header.d="shop.example"`,
		`mx.example.test; dkim=pass header.d=shop.example header.b=xy`,
	} {
		if !dkimPass(parseAuthResults(v), "shop.example", "s1", "xyz") {
			t.Errorf("not counted as a pass: %s", v)
		}
	}
	if dkimPass(parseAuthResults(`mx; dkim=pass header.d=shop.example header.s=other`), "shop.example", "s1", "xyz") {
		t.Error("a pass for another selector counted")
	}
	if dkimPass(parseAuthResults(`mx; dkim=pass header.d=shop.example header.b=abc`), "shop.example", "s1", "xyz") {
		t.Error("a pass for another signature value counted")
	}
}

func header(fields map[string][]string) textproto.MIMEHeader {
	h := textproto.MIMEHeader{}
	for k, v := range fields {
		h[textproto.CanonicalMIMEHeaderKey(k)] = v
	}
	return h
}

func TestOneClick(t *testing.T) {
	good := map[string][]string{
		"List-Unsubscribe":       {"<mailto:u@shop.example>, <https://shop.example/u?id=1>"},
		"List-Unsubscribe-Post":  {"List-Unsubscribe=One-Click"},
		"DKIM-Signature":         {"v=1; a=rsa-sha256; d=shop.example; s=s1;\r\n\th=From:To:List-Unsubscribe:\r\n\tList-Unsubscribe-Post; b=xyz"},
		"Authentication-Results": {"mx.example.test; dkim=pass header.d=shop.example header.s=s1", "evil; dkim=fail"},
	}
	if u, reason := oneClick(header(good)); u == nil || u.String() != "https://shop.example/u?id=1" {
		t.Fatalf("good message: %v %q", u, reason)
	}
	for name, change := range map[string]func(map[string][]string){
		"mailto only":    func(h map[string][]string) { h["List-Unsubscribe"] = []string{"<mailto:u@shop.example>"} },
		"no post header": func(h map[string][]string) { delete(h, "List-Unsubscribe-Post") },
		"ip host":        func(h map[string][]string) { h["List-Unsubscribe"] = []string{"<https://203.0.113.5/u>"} },
		"other port":     func(h map[string][]string) { h["List-Unsubscribe"] = []string{"<https://shop.example:8443/u>"} },
		"http":           func(h map[string][]string) { h["List-Unsubscribe"] = []string{"<http://shop.example/u>"} },
		"post header unsigned": func(h map[string][]string) {
			h["DKIM-Signature"] = []string{"d=shop.example; s=s1; h=From:List-Unsubscribe"}
		},
		"topmost says fail": func(h map[string][]string) {
			h["Authentication-Results"] = []string{"mx; dkim=fail header.d=shop.example", "mx; dkim=pass header.d=shop.example"}
		},
		"no results": func(h map[string][]string) { delete(h, "Authentication-Results") },
		"prepended address": func(h map[string][]string) {
			h["List-Unsubscribe"] = []string{"<https://evil.example/u>", "<https://shop.example/u?id=1>"}
		},
		"second post header": func(h map[string][]string) {
			h["List-Unsubscribe-Post"] = []string{"List-Unsubscribe=One-Click", "List-Unsubscribe=One-Click"}
		},
		"borrowed pass": func(h map[string][]string) {
			h["DKIM-Signature"] = []string{
				"v=1; d=shop.example; s=s1; h=From:List-Unsubscribe:List-Unsubscribe-Post; b=forged",
				"v=1; d=shop.example; s=s1; h=From:To; b=xyz",
			}
		},
	} {
		h := map[string][]string{}
		for k, v := range good {
			h[k] = v
		}
		change(h)
		if u, _ := oneClick(header(h)); u != nil {
			t.Errorf("%s: would unsubscribe at %s", name, u)
		}
	}
}

// Criterion 26.
func TestUnsubscribeAddressRule(t *testing.T) {
	for _, a := range []string{"127.0.0.1", "10.0.0.1", "169.254.1.1", "100.64.0.1", "0.0.0.0", "::ffff:10.0.0.1", "224.0.0.1", "ff02::1", "::1", "fd00::1", "192.168.1.1", "2001:db8::1", "64:ff9b::a00:1"} {
		u := &unsubscriber{lookup: func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr(a)}, nil
		}, allow: globalUnicast}
		if _, err := u.checkedAddrs(t.Context(), "shop.example"); err == nil {
			t.Errorf("%s allowed", a)
		}
	}
	mixed := &unsubscriber{lookup: func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("93.184.215.14"), netip.MustParseAddr("10.0.0.1")}, nil
	}, allow: globalUnicast}
	if _, err := mixed.checkedAddrs(t.Context(), "shop.example"); err == nil {
		t.Error("a name resolving to one private address among public ones allowed")
	}
	own := &unsubscriber{ownName: "mail.example.com", lookup: func(_ context.Context, host string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("93.184.215.14")}, nil
	}, allow: globalUnicast}
	if _, err := own.checkedAddrs(t.Context(), "shop.example"); err == nil {
		t.Error("the mail server's own address allowed")
	}
	public := &unsubscriber{lookup: func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("93.184.215.14")}, nil
	}, allow: globalUnicast}
	if _, err := public.checkedAddrs(t.Context(), "shop.example"); err != nil {
		t.Errorf("a public address refused: %v", err)
	}
	for _, raw := range []string{"https://10.0.0.1/u", "https://[2001:db8::1]/u", "https://shop.example:444/u"} {
		u, _ := url.Parse(raw)
		if publicHostForm(u) {
			t.Errorf("%s allowed", raw)
		}
	}
}
