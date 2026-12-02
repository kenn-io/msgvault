package microsoft

import (
	"strings"

	imapclient "go.kenn.io/msgvault/internal/imap"
)

// MatchesIMAPMailbox reports whether an IMAP identifier names a Microsoft mailbox.
func MatchesIMAPMailbox(identifier, email string) bool {
	cfg, err := imapclient.ParseIdentifier(identifier)
	return err == nil && cfg.TLS && cfg.Port == 993 && strings.EqualFold(cfg.Username, email) && (strings.EqualFold(cfg.Host, "outlook.office365.com") || strings.EqualFold(cfg.Host, "outlook.office.com"))
}
