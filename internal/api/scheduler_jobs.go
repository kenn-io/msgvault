package api

import (
	"fmt"
	"slices"
	"strings"

	"go.kenn.io/msgvault/internal/bland"
	"go.kenn.io/msgvault/internal/caldav"
	"go.kenn.io/msgvault/internal/chatwoot"
	"go.kenn.io/msgvault/internal/circleback"
	"go.kenn.io/msgvault/internal/feeds"
	"go.kenn.io/msgvault/internal/gcal"
	"go.kenn.io/msgvault/internal/granola"
	"go.kenn.io/msgvault/internal/hex"
	"go.kenn.io/msgvault/internal/meetingimport"
	"go.kenn.io/msgvault/internal/messageimport"
	"go.kenn.io/msgvault/internal/meta"
	"go.kenn.io/msgvault/internal/mscalendar"
	"go.kenn.io/msgvault/internal/muesli"
	"go.kenn.io/msgvault/internal/notionmeetings"
	"go.kenn.io/msgvault/internal/omi"
	"go.kenn.io/msgvault/internal/plaud"
	"go.kenn.io/msgvault/internal/pocket"
	"go.kenn.io/msgvault/internal/synctechsms"
	"go.kenn.io/msgvault/internal/twenty"
	"go.kenn.io/msgvault/internal/twilio"
)

type sourceScheduleKind uint8

const (
	sourceScheduleNonSchedulable sourceScheduleKind = iota
	sourceScheduleAccount
	sourceScheduleGeneric
)

type sourceScheduleClassification struct {
	kind    sourceScheduleKind
	jobName string
}

// sourceTypeBeeper mirrors the unexported sourceTypeBeeper constant in
// internal/beeper (and cmd/msgvault/cmd/constants.go); it can't be imported
// because it isn't exported, so the literal is duplicated here.
const (
	sourceTypeBeeper       = "beeper"
	sourceTypeGmail        = "gmail"
	sourceTypeMatrix       = "matrix"
	sourceTypeSlack        = "slack"
	sourceTypeTelegram     = "telegram"
	sourceTypeTelegramSync = "telegram_sync"
	sourceTypeInline       = "inline"
)

// BeeperJobName is the single generic-job name that drives every beeper
// store source. cmd/msgvault/cmd/attachment_maintenance.go registers the
// beeper sync job under this exact name.
const BeeperJobName = sourceTypeBeeper

// MatrixJobName is the singleton scheduler job for all Matrix accounts.
const MatrixJobName = sourceTypeMatrix

// TelegramSyncJobName is the singleton scheduler job for all Telegram accounts.
const TelegramSyncJobName = "telegram-sync"

// SlackJobName is the single generic-job name that drives the configured
// Slack workspace source.
const SlackJobName = sourceTypeSlack

// InlineJobName drives every configured Inline account and its chat selection.
const InlineJobName = sourceTypeInline

// FeedsJobName drives every followed feed; all feeds share one source.
const FeedsJobName = "feeds"

// GitHubJobName drives the GitHub source.
const GitHubJobName = "github"

// ParcelJobName identifies the scheduled Parcel sync.
const ParcelJobName = "parcel"

// IMessageJobName drives the selected Apple Messages source.
const IMessageJobName = "apple-messages"

// WhatsAppAppleJobName identifies a native WhatsApp store by its owner phone.
func WhatsAppAppleJobName(phone string) string {
	return "whatsapp:" + phone
}

// CardDAVJobName is the scheduler identity for the default CardDAV connection.
const CardDAVJobName = "carddav"

// CardDAVJobNameForConnection keeps the legacy default job and gives named
// connections independent scheduler identities. Names are validated on setup.
func CardDAVJobNameForConnection(name string) string {
	if name == "" || name == "default" {
		return CardDAVJobName
	}
	return CardDAVJobName + ":" + name
}

// classifySourceScheduling determines which scheduler, if any, may operate a
// store source. Account scheduling is opt-in so imported or unknown source
// types cannot borrow a scheduled account merely by sharing its identifier.
func classifySourceScheduling(sourceType, identifier string) sourceScheduleClassification {
	switch sourceType {
	case "", sourceTypeGmail, "imap", "msmail", "teams", "discord":
		return sourceScheduleClassification{kind: sourceScheduleAccount}
	case meetingimport.SourceType, messageimport.SourceType:
		return sourceScheduleClassification{kind: sourceScheduleNonSchedulable}
	default:
		jobName, ok := SchedulerJobNameForSource(sourceType, identifier)
		if !ok {
			return sourceScheduleClassification{kind: sourceScheduleNonSchedulable}
		}
		return sourceScheduleClassification{
			kind:    sourceScheduleGeneric,
			jobName: jobName,
		}
	}
}

// SchedulerJobNameForSource returns the scheduler generic-job name that
// drives syncing for a store source of the given type and identifier, and
// whether such a job governs this source type at all. It is the single
// source of truth shared by daemon job registration
// (cmd/msgvault/cmd/serve.go) and source-status reporting (sourceStatus in
// handlers.go), so the two can never drift apart.
//
// Account-scheduler source types (gmail, imap, ...) return ("", false):
// they are governed by the account scheduler, not a generic job.
func SchedulerJobNameForSource(sourceType, identifier string) (string, bool) {
	switch sourceType {
	case "whatsapp":
		return WhatsAppAppleJobName(identifier), true
	case "apple_messages":
		return IMessageJobName, true
	case meta.InstagramSourceType, meta.MentionsSourceType, meta.InstagramMessagesSourceType:
		if _, ok := meta.ParseInstagramSourceIdentifier(identifier); !ok {
			return "", false
		}
		return sourceType + ":" + identifier, true
	case meta.SourceType, meta.FacebookMessagesSourceType:
		if _, _, ok := meta.ParseSourceIdentifier(identifier); !ok {
			return "", false
		}
		return sourceType + ":" + identifier, true
	case chatwoot.SourceType:
		baseURL, accountID, _, ok := chatwoot.ParseSourceIdentifier(identifier)
		if !ok {
			return "", false
		}
		return ChatwootJobNameForAccount(baseURL, accountID)
	case synctechsms.SourceType:
		// Store identifier == config OwnerPhone (see
		// internal/synctechsms/importer.go GetOrCreateSource call).
		return "synctech-sms:" + identifier, true
	case gcal.SourceType, mscalendar.SourceType:
		// A [[gcal]] entry also schedules Microsoft calendars (see
		// runConfiguredGCalSync). Store identifier is "<accountEmail>/<calendarID>" (one store
		// source per calendar; see internal/calsync/calsync.go
		// sourceIdentifier). One scheduler job syncs every calendar for an
		// account, so the job name is keyed on the account-email prefix.
		email, _, found := strings.Cut(identifier, "/")
		if !found || email == "" {
			return "", false
		}
		return gcalJobName(email), true
	case caldav.SourceType:
		// Store identifier is "<account name>/<collection URL>"; one job
		// syncs every calendar of a [[caldav]] entry.
		name, _, found := strings.Cut(identifier, "/")
		if !found || name == "" {
			return "", false
		}
		return CalDAVJobName(name), true
	case omi.SourceType:
		return "omi:" + identifier, true
	case granola.SourceType:
		// Store identifier == config Identifier (see
		// internal/granola/importer.go GetOrCreateSource call).
		return "granola:" + identifier, true
	case plaud.SourceType:
		return "plaud:" + identifier, true
	case circleback.SourceType:
		// Store identifier == config Identifier (see
		// internal/circleback/importer.go GetOrCreateSource call).
		return "circleback:" + identifier, true
	case pocket.SourceType:
		return "pocket:" + identifier, true
	case notionmeetings.SourceType:
		return "notion-meetings:" + identifier, true
	case twilio.SourceType:
		return "twilio:" + identifier, true
	case bland.SourceType:
		return "bland:" + identifier, true
	case twenty.SourceType:
		return "twenty:" + identifier, true
	case hex.SourceType:
		return hex.SourceType + ":" + identifier, true
	case muesli.SourceType:
		// Store identifier == config Identifier (see
		// internal/muesli/importer.go GetSourceByTypeAndIdentifier call).
		return "muesli:" + identifier, true
	case sourceTypeBeeper:
		// One scheduler job syncs every beeper source (see
		// internal/beeper/importer.go GetOrCreateSource, one store source
		// per beeper AccountID, all driven by the singleton "beeper" job).
		return BeeperJobName, true
	case sourceTypeInline:
		return InlineJobName, true
	case "github":
		return GitHubJobName, true
	case "parcel":
		return ParcelJobName, true
	case feeds.SourceType:
		return FeedsJobName, true
	case sourceTypeMatrix:
		return MatrixJobName, true
	case sourceTypeTelegramSync:
		return TelegramSyncJobName, true
	case sourceTypeSlack:
		// One configured Slack workspace maps to one store source and one
		// singleton daemon job.
		return SlackJobName, true
	default:
		return "", false
	}
}

// isSourceSyncJobName reports whether a generic scheduler job syncs a source.
func isSourceSyncJobName(name string) bool {
	kind, identifier, _ := strings.Cut(name, ":")
	if kind == CardDAVJobName {
		return true
	}
	if slices.Contains([]string{meta.SourceType, meta.InstagramSourceType, meta.MentionsSourceType, meta.FacebookMessagesSourceType, meta.InstagramMessagesSourceType}, kind) {
		canonical, ok := SchedulerJobNameForSource(kind, identifier)
		return ok && canonical == name
	}
	_, ok := SchedulerJobNameForSource(strings.ReplaceAll(kind, "-", "_"), "source/calendar")
	return ok
}

// gcalJobName builds the scheduler job name for a gcal account from its
// normalized account email. Both SchedulerJobNameForSource (deriving the
// email from a calendar's store identifier) and GCalJobNameForAccountEmail
// (the registration-side entry point used by serve.go, which only has the
// account email) route through this single builder so the two can't drift.
func gcalJobName(normalizedEmail string) string {
	return "gcal:" + normalizedEmail
}

// GCalJobNameForAccountEmail returns the scheduler job name for the gcal
// account with the given (already normalized) email. serve.go registers one
// job per configured [[gcal]] account — covering every calendar under that
// account — under this exact name.
func GCalJobNameForAccountEmail(normalizedEmail string) string {
	return gcalJobName(normalizedEmail)
}

// CalDAVJobName is the scheduler job of one [[caldav]] entry.
func CalDAVJobName(name string) string {
	return caldav.SourceType + ":" + name
}

// ChatwootJobNameForAccount groups every registered inbox of one account under
// the same stable job, independently of the local configuration label.
func ChatwootJobNameForAccount(baseURL string, accountID int64) (string, bool) {
	canonical, err := chatwoot.CanonicalURL(baseURL)
	if err != nil || accountID <= 0 {
		return "", false
	}
	return fmt.Sprintf("chatwoot:%s/accounts/%d", canonical, accountID), true
}
