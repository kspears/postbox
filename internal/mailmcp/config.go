// Package mailmcp is postbox-mcp: an MCP server over Streamable HTTP that reads and tidies one
// mailstack mailbox per connector, signed in with an app password (docs/specs/mail-mcp.md).
package mailmcp

import (
	"cmp"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"

	"github.com/kspears/postbox/internal/config"
)

// Config is everything postbox-mcp needs to start.
type Config struct {
	IMAPAddr       string
	Listen         string
	ClientIPHeader string
	// TrustedProxy is the only peer whose ClientIPHeader is believed.
	TrustedProxy netip.Addr
	CAFile       string
	// DailyLimit is how many counted actions one mailbox may take per UTC day.
	DailyLimit int
	// Folder is the name of the server's own folder in each mailbox.
	Folder string
	// OwnName is the mail server's public host name. Unsubscribe requests never go to an
	// address it resolves to. Empty means none is known.
	OwnName string
	// AccountAPIURL is mailctl's account API, which says whose daily triage is on. Empty leaves
	// triage out, and the settings below unset.
	AccountAPIURL string
	// WebmailURL is Postbox's address, for links to it in the messages about instructions. Empty
	// leaves the link out.
	WebmailURL   string
	TriageKey    string
	AnthropicKey string
	// TriageModel is the model asked, or empty for the default.
	TriageModel string
	TriageAt    TimeOfDay
}

// Defaults for the optional settings.
const (
	DefaultListen     = ":8080"
	DefaultDailyLimit = 200
	DefaultFolder     = "Claude"
	DefaultTriageTime = "14:00 UTC"
)

// specialNames are folder names the server's folder may not take: the Inbox and the usual names
// of the special folders, compared without regard to case.
var specialNames = []string{
	"INBOX", "Drafts", "Sent", "Sent Items", "Sent Messages", "Archive", "Archives",
	"Junk", "Spam", "Junk E-mail", "Trash", "Deleted Items", "Deleted Messages",
}

// FromEnv builds a Config from getenv (os.Getenv in production). An unset variable and an
// empty one are the same. The error names the variable at fault; main prints it after "error: ".
func FromEnv(getenv func(string) string) (Config, error) {
	c := Config{
		Listen:         DefaultListen,
		ClientIPHeader: getenv("POSTBOX_CLIENT_IP_HEADER"),
		CAFile:         getenv("POSTBOX_CA_FILE"),
		DailyLimit:     DefaultDailyLimit,
		Folder:         DefaultFolder,
		OwnName:        strings.ToLower(strings.TrimSpace(getenv("POSTBOX_MCP_OWN_NAME"))),
	}
	var err error
	if c.IMAPAddr, err = config.HostPort("POSTBOX_IMAP_ADDR", getenv("POSTBOX_IMAP_ADDR")); err != nil {
		return Config{}, err
	}
	if v := getenv("POSTBOX_LISTEN"); v != "" {
		if _, port, err := net.SplitHostPort(v); err != nil || port == "" {
			return Config{}, fmt.Errorf("POSTBOX_LISTEN must be [host]:port, got %q", v)
		}
		c.Listen = v
	}
	if c.TrustedProxy, err = config.TrustedProxy(getenv, c.ClientIPHeader); err != nil {
		return Config{}, err
	}
	if v := getenv("POSTBOX_MCP_DAILY_LIMIT"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return Config{}, fmt.Errorf("POSTBOX_MCP_DAILY_LIMIT must be a whole number of 1 or more, got %q", v)
		}
		c.DailyLimit = n
	}
	if v := getenv("POSTBOX_MCP_FOLDER"); v != "" {
		if err := checkFolderName(v); err != nil {
			return Config{}, err
		}
		c.Folder = v
	}
	if c.OwnName != "" && strings.ContainsAny(c.OwnName, "/: ") {
		return Config{}, fmt.Errorf("POSTBOX_MCP_OWN_NAME must be a host name, such as mail.example.com, got %q", c.OwnName)
	}
	if v := getenv("POSTBOX_ACCOUNT_API_URL"); v != "" {
		if c.AccountAPIURL, err = config.AccountAPIURL(v); err != nil {
			return Config{}, err
		}
		for name, into := range map[string]*string{"POSTBOX_TRIAGE_API_KEY": &c.TriageKey, "POSTBOX_ANTHROPIC_API_KEY": &c.AnthropicKey} {
			if *into = strings.TrimSpace(getenv(name)); *into == "" {
				return Config{}, fmt.Errorf("POSTBOX_ACCOUNT_API_URL is set but %s is not; daily triage needs it", name)
			}
		}
		if v := getenv("POSTBOX_PUBLIC_URL"); v != "" {
			u, err := config.PublicURL(v)
			if err != nil {
				return Config{}, err
			}
			c.WebmailURL = u.String()
		}
		c.TriageModel = getenv("POSTBOX_TRIAGE_MODEL")
		if c.TriageAt, err = ParseTimeOfDay(cmp.Or(getenv("POSTBOX_TRIAGE_TIME"), DefaultTriageTime)); err != nil {
			return Config{}, fmt.Errorf("POSTBOX_TRIAGE_TIME: %w", err)
		}
	}
	return c, nil
}

// checkFolderName refuses a name for the server's folder that is not one plain top-level
// folder. The hierarchy separator is not known before the first sign-in, so both of the usual
// ones are refused.
func checkFolderName(v string) error {
	bad := fmt.Errorf("POSTBOX_MCP_FOLDER must be a top-level folder name: no / or ., not INBOX and not a special folder's name; got %q", v)
	if strings.TrimSpace(v) != v || strings.ContainsAny(v, "/.*%\"\\") {
		return bad
	}
	for _, r := range v {
		if r < 0x20 || r == 0x7f {
			return bad
		}
	}
	for _, s := range specialNames {
		if strings.EqualFold(v, s) {
			return bad
		}
	}
	return nil
}
