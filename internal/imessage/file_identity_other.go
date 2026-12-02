//go:build !darwin && !linux

package imessage

import "os"

func fileIdentity(os.FileInfo) string { return "" }
