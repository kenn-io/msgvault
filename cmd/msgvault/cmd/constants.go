package cmd

import (
	"go.kenn.io/msgvault/internal/mscalendar"
	"go.kenn.io/msgvault/internal/msmail"
)

// Source-type identifiers stored in sources.source_type and matched against
// when dispatching sync/import logic per account kind.
const (
	sourceTypeGmail          = "gmail"
	sourceTypeIMAP           = "imap"
	sourceTypeMbox           = "mbox"
	sourceTypeTeams          = "teams"
	sourceTypeMSMail         = msmail.SourceType
	sourceTypeCalendar       = "gcal"
	sourceTypeICS            = "ics"
	sourceTypeMSCalendar     = mscalendar.SourceType
	sourceTypeBeeper         = "beeper"
	sourceTypeMatrix         = "matrix"
	sourceTypeSlack          = "slack"
	sourceTypeInline         = "inline"
	sourceTypeSlackdump      = "slackdump"
	sourceTypeGranola        = "granola"
	sourceTypeCircleback     = "circleback"
	sourceTypePlaud          = "plaud"
	sourceTypeNotionMeetings = "notion_meetings"
	sourceTypeTwilio         = "twilio"
	sourceTypeMuesli         = "muesli"
	sourceTypeHex            = "hex"
	sourceTypeTwenty         = "twenty"
	sourceTypeAppleMessages  = "apple_messages"
)

// flagJSON is the name of the boolean --json output flag. It is kept distinct
// from outputFormatJSON (the value accepted by --format) so the flag name and
// the format value can change independently.
const flagJSON = "json"

// cmdUseList is the shared Cobra use/name for list subcommands.
const cmdUseList = "list"

// cmdUseResume is the shared Cobra use/name for resume subcommands.
const cmdUseResume = "resume"

// cmdUseConsent is the shared Cobra use/name for consent subcommands.
const cmdUseConsent = "consent"

const localValue = "local"

const remoteFlag = "remote"

// outputFormatJSON is the "json" value accepted by the --format flag.
const outputFormatJSON = "json"

// keyEmail is the map/log field key carrying an account or address email.
const keyEmail = "email"
