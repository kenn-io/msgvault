package mime

import "strconv"

// DeletedInThunderbird reports whether Thunderbird marked the message for
// removal on folder compaction. Only the first status header counts.
func DeletedInThunderbird(raw []byte) bool {
	const expunged = 0x0008 // nsMsgMessageFlags.Expunged
	value := firstHeader(tokenizeHeaders(raw), "x-mozilla-status")
	if len(value) != 4 {
		return false
	}
	flags, err := strconv.ParseUint(value, 16, 16)
	return err == nil && flags&expunged != 0
}
