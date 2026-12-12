package whatsapp

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
)

func textHash(parts ...string) string {
	h := sha256.New()
	for _, part := range parts {
		_, _ = fmt.Fprintf(h, "%d:%s\x00", len(part), part)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func textChatKey(chatID string) string { return "whatsapp_txt:" + textHash(chatID) }

func textMessageKey(chatID string, row textRecord, occurrence int) string {
	payload := row.Body
	if row.Kind == "message" {
		payload = row.Sender + ": " + row.Body
	}
	return "whatsapp_txt:" + textHash(chatID, row.WallTime, row.Precision, payload) + ":" + strconv.Itoa(occurrence)
}
