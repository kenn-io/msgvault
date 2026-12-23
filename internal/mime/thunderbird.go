package mime

import "regexp"

// thunderbirdExpunged matches the status lines that Thunderbird writes at the
// top of a message in its folder file, with the Expunged flag (0x0008) set.
var thunderbirdExpunged = regexp.MustCompile(
	`\AX-Mozilla-Status: [0-9A-Fa-f]{3}[89A-Fa-f]\r?\nX-Mozilla-Status2: [0-9A-Fa-f]{8}\r?\n`,
)

// DeletedInThunderbird reports whether Thunderbird marked the message for
// removal on folder compaction. Status lines anywhere but the top do not count:
// a sender can add them, and other mail programs keep them.
func DeletedInThunderbird(raw []byte) bool {
	return thunderbirdExpunged.Match(raw)
}
