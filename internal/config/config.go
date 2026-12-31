// Package config reads Postbox's settings from the environment.
package config

import (
	"encoding/base64"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strings"
)

// Config is everything `postbox serve` needs to start.
type Config struct {
	IMAPAddr       string
	SMTPAddr       string
	PublicURL      *url.URL
	State          string
	Listen         string
	ClientIPHeader string
	// TrustedProxy is the only peer whose ClientIPHeader is believed.
	TrustedProxy netip.Addr
	CAFile       string
	// PasskeyKey locks the password stored for a passkey that has no PRF output. Without it
	// such passkeys are refused.
	PasskeyKey []byte
	// AccountAPIURL is mailctl's account API, without a trailing slash. Empty turns off the
	// "App passwords" and "Change password" sections of Settings.
	AccountAPIURL string
	// AccountAPIKey is the shared key the account API expects as a bearer token.
	AccountAPIKey string
}

// DefaultState is the state directory when POSTBOX_STATE is unset.
const DefaultState = "/data/postbox"

// FromEnv builds a Config from getenv (os.Getenv in production). An unset variable and an
// empty one are the same. The error names the variable at fault; main prints it after "error: ".
func FromEnv(getenv func(string) string) (Config, error) {
	c := Config{
		State:          DefaultState,
		Listen:         ":8080",
		ClientIPHeader: getenv("POSTBOX_CLIENT_IP_HEADER"),
		CAFile:         getenv("POSTBOX_CA_FILE"),
	}
	var err error
	if c.IMAPAddr, err = HostPort("POSTBOX_IMAP_ADDR", getenv("POSTBOX_IMAP_ADDR")); err != nil {
		return Config{}, err
	}
	if c.SMTPAddr, err = HostPort("POSTBOX_SMTP_ADDR", getenv("POSTBOX_SMTP_ADDR")); err != nil {
		return Config{}, err
	}
	if c.PublicURL, err = PublicURL(getenv("POSTBOX_PUBLIC_URL")); err != nil {
		return Config{}, err
	}
	if v := getenv("POSTBOX_STATE"); v != "" {
		c.State = v
	}
	if v := getenv("POSTBOX_LISTEN"); v != "" {
		if _, port, err := net.SplitHostPort(v); err != nil || port == "" {
			return Config{}, fmt.Errorf("POSTBOX_LISTEN must be [host]:port, got %q", v)
		}
		c.Listen = v
	}
	if c.TrustedProxy, err = TrustedProxy(getenv, c.ClientIPHeader); err != nil {
		return Config{}, err
	}
	if v := getenv("POSTBOX_PASSKEY_KEY"); v != "" {
		key, err := base64.StdEncoding.DecodeString(v)
		if err != nil || len(key) != 32 {
			return Config{}, fmt.Errorf("POSTBOX_PASSKEY_KEY must be 32 random bytes in base64, as `openssl rand -base64 32` makes")
		}
		c.PasskeyKey = key
	}
	if v := getenv("POSTBOX_ACCOUNT_API_URL"); v != "" {
		var err error
		if c.AccountAPIURL, err = AccountAPIURL(v); err != nil {
			return Config{}, err
		}
		c.AccountAPIKey = strings.TrimSpace(getenv("POSTBOX_ACCOUNT_API_KEY"))
		if c.AccountAPIKey == "" {
			return Config{}, fmt.Errorf("POSTBOX_ACCOUNT_API_URL is set but POSTBOX_ACCOUNT_API_KEY is not; set it to the account API's shared key")
		}
	}
	return c, nil
}

// AccountAPIURL checks v, the value of POSTBOX_ACCOUNT_API_URL.
func AccountAPIURL(v string) (string, error) {
	u, err := url.Parse(v)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		// The value is left out: one with user info would put a credential in the log.
		return "", fmt.Errorf("POSTBOX_ACCOUNT_API_URL must be an http:// or https:// URL with no user info and no path, such as http://admin:8081")
	}
	return u.Scheme + "://" + u.Host, nil
}

var defaultPort = map[string]string{"http": "80", "https": "443"}

// TrustedProxy reads POSTBOX_TRUSTED_PROXY, which header (POSTBOX_CLIENT_IP_HEADER) needs.
func TrustedProxy(getenv func(string) string, header string) (netip.Addr, error) {
	var proxy netip.Addr
	if v := getenv("POSTBOX_TRUSTED_PROXY"); v != "" {
		ip, err := netip.ParseAddr(v)
		if err != nil {
			return netip.Addr{}, fmt.Errorf("POSTBOX_TRUSTED_PROXY must be one IP address, the reverse proxy's; a network is not accepted. Got %q", v)
		}
		proxy = ip.Unmap().WithZone("")
	}
	if header != "" && !proxy.IsValid() {
		return netip.Addr{}, fmt.Errorf("POSTBOX_CLIENT_IP_HEADER is set but POSTBOX_TRUSTED_PROXY is not; set it to the reverse proxy's IP address, the only peer whose header is believed")
	}
	return proxy, nil
}

// HostPort checks that v, the value of the variable name, is host:port.
func HostPort(name, v string) (string, error) {
	if v == "" {
		return "", fmt.Errorf("%s is required (host:port)", name)
	}
	host, port, err := net.SplitHostPort(v)
	if err != nil || host == "" || port == "" {
		return "", fmt.Errorf("%s must be host:port, got %q", name, v)
	}
	return v, nil
}

// PublicURL accepts an https:// origin. Plain http:// is accepted only for localhost and names
// under .localhost, which browsers treat as secure, so local runs and CI need no certificate.
// The result is spelled the way a browser spells an origin (lower-case host, no default port),
// because cookies and passkeys are checked against it.
func PublicURL(v string) (*url.URL, error) {
	if v == "" {
		return nil, fmt.Errorf("POSTBOX_PUBLIC_URL is required (https:// URL)")
	}
	malformed := fmt.Errorf("POSTBOX_PUBLIC_URL must be an https:// URL with no path (http:// is accepted only for localhost), got %q", v)
	u, err := url.Parse(v)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, malformed
	}
	if u.Path != "" && u.Path != "/" {
		return nil, malformed
	}
	host := strings.ToLower(u.Hostname())
	local := host == "localhost" || strings.HasSuffix(host, ".localhost")
	if u.Scheme != "https" && !(u.Scheme == "http" && local) {
		return nil, malformed
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]" // an IPv6 literal; Hostname() dropped the brackets
	}
	if port := u.Port(); port != "" && port != defaultPort[u.Scheme] {
		host += ":" + port
	}
	return &url.URL{Scheme: u.Scheme, Host: host}, nil
}
