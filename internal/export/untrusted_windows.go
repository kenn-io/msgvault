//go:build windows

package export

import "os"

// MarkUntrusted applies Windows Mark-of-the-Web through the NTFS
// Zone.Identifier alternate data stream before the platform handler sees the
// file.
func MarkUntrusted(path string) error {
	return os.WriteFile(path+":Zone.Identifier", []byte("[ZoneTransfer]\r\nZoneId=3\r\n"), 0o600)
}
