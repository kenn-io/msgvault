package telegramsync

import (
	"fmt"
	"mime"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"go.kenn.io/msgvault/internal/telegram"
)

var rawPayloadFormat = fmt.Sprintf("telegram_tl_layer_%d", tg.Layer)

type names struct {
	users    map[int64]*tg.User
	chats    map[int64]string
	channels map[int64]string
}

func newNames(users []tg.UserClass, chats []tg.ChatClass) names {
	n := names{users: map[int64]*tg.User{}, chats: map[int64]string{}, channels: map[int64]string{}}
	for _, u := range users {
		if user, ok := u.(*tg.User); ok {
			n.users[user.ID] = user
		}
	}
	for _, c := range chats {
		switch chat := c.(type) {
		case *tg.Chat:
			n.chats[chat.ID] = chat.Title
		case *tg.ChatForbidden:
			n.chats[chat.ID] = chat.Title
		case *tg.Channel:
			n.channels[chat.ID] = chat.Title
		case *tg.ChannelForbidden:
			n.channels[chat.ID] = chat.Title
		}
	}
	return n
}

func peerKey(p tg.PeerClass) string {
	switch p := p.(type) {
	case *tg.PeerUser:
		return "user" + strconv.FormatInt(p.UserID, 10)
	case *tg.PeerChat:
		return "chat" + strconv.FormatInt(p.ChatID, 10)
	case *tg.PeerChannel:
		return "channel" + strconv.FormatInt(p.ChannelID, 10)
	default:
		return ""
	}
}

func (n names) of(p tg.PeerClass) string {
	switch p := p.(type) {
	case *tg.PeerUser:
		if u, ok := n.users[p.UserID]; ok {
			return strings.TrimSpace(u.FirstName + " " + u.LastName)
		}
	case *tg.PeerChat:
		return n.chats[p.ChatID]
	case *tg.PeerChannel:
		return n.channels[p.ChannelID]
	}
	return ""
}

func mapMessage(msg *tg.Message, dialog Dialog, ownerKey, ownerName string, n names) (telegram.Message, error) {
	clone := *msg
	var buf bin.Buffer
	if err := clone.Encode(&buf); err != nil {
		return telegram.Message{}, fmt.Errorf("encode raw Telegram message %d: %w", msg.ID, err)
	}
	m := telegram.Message{
		ID:           int64(msg.ID),
		Type:         "message",
		SentAt:       time.Unix(int64(msg.Date), 0).UTC(),
		Text:         messageText(msg.Message, msg.Entities),
		PendingMedia: pendingMedia(msg),
		RawPayload:   append([]byte(nil), buf.Raw()...),
		RawFormat:    rawPayloadFormat,
	}
	switch {
	case msg.FromID != nil:
		m.FromID, m.FromName = peerKey(msg.FromID), n.of(msg.FromID)
	case msg.Out:
		m.FromID, m.FromName = ownerKey, ownerName
	default:
		m.FromID, m.FromName = dialog.Key, dialog.Title
	}
	if reply, ok := msg.ReplyTo.(*tg.MessageReplyHeader); ok && reply.ReplyToMsgID != 0 {
		m.ReplyTo = int64(reply.ReplyToMsgID)
		if reply.ReplyToPeerID != nil {
			m.ReplyToPeerID = peerKey(reply.ReplyToPeerID)
		}
	}
	if fwd, ok := msg.GetFwdFrom(); ok {
		m.ForwardedFrom = fwd.FromName
		if m.ForwardedFrom == "" && fwd.FromID != nil {
			m.ForwardedFrom = n.of(fwd.FromID)
		}
	}
	if msg.EditDate != 0 && !msg.EditHide {
		m.EditedUnixtime = strconv.Itoa(msg.EditDate)
	}
	return m, nil
}

func pendingMedia(msg *tg.Message) *telegram.PendingMedia {
	pm := mediaSlot(msg.Media)
	if pm != nil && pm.Filename == "" {
		pm.Filename = mediaFilename(pm, msg)
	}
	return pm
}

func mediaSlot(media tg.MessageMediaClass) *telegram.PendingMedia {
	switch m := media.(type) {
	case *tg.MessageMediaPhoto:
		return &telegram.PendingMedia{
			Slot:      "photo",
			MediaType: "photo",
			MIMEType:  "image/jpeg",
		}
	case *tg.MessageMediaDocument:
		pm := &telegram.PendingMedia{
			Slot:      "file",
			MediaType: "document",
		}
		if m.Voice {
			pm.MediaType = "voice_message"
		} else if m.Round {
			pm.MediaType = "video_message"
		} else if m.Video {
			pm.MediaType = "video_file"
		}
		if doc, ok := m.Document.(*tg.Document); ok {
			pm.MIMEType = doc.MimeType
			for _, attr := range doc.Attributes {
				switch a := attr.(type) {
				case *tg.DocumentAttributeFilename:
					if pm.Filename == "" {
						pm.Filename = a.FileName
					}
				case *tg.DocumentAttributeSticker:
					pm.MediaType = "sticker"
				case *tg.DocumentAttributeAnimated:
					if pm.MediaType != "sticker" {
						pm.MediaType = "animation"
					}
				case *tg.DocumentAttributeVideo:
					if pm.MediaType == "document" {
						if a.RoundMessage {
							pm.MediaType = "video_message"
						} else {
							pm.MediaType = "video_file"
						}
					}
				case *tg.DocumentAttributeAudio:
					if pm.MediaType == "document" {
						if a.Voice {
							pm.MediaType = "voice_message"
						} else {
							pm.MediaType = "audio_file"
						}
					}
				}
			}
		}
		return pm
	case *tg.MessageMediaContact:
		return &telegram.PendingMedia{
			Slot:      "contact_vcard",
			MediaType: "contact_vcard",
			MIMEType:  "text/vcard",
		}
	default:
		return nil
	}
}

func messageText(text string, entities []tg.MessageEntityClass) string {
	type link struct {
		end int
		url string
	}
	var links []link
	units := utf16.Encode([]rune(text))
	for _, e := range entities {
		url, ok := e.(*tg.MessageEntityTextURL)
		if !ok || url.URL == "" {
			continue
		}
		end := url.Offset + url.Length
		if url.Offset < 0 || url.Length <= 0 || end > len(units) || string(utf16.Decode(units[url.Offset:end])) == url.URL {
			continue
		}
		links = append(links, link{end: end, url: url.URL})
	}
	if len(links) == 0 {
		return text
	}
	sort.SliceStable(links, func(i, j int) bool { return links[i].end < links[j].end })
	var b strings.Builder
	start := 0
	for _, l := range links {
		b.WriteString(string(utf16.Decode(units[start:l.end])))
		b.WriteString(" (" + l.url + ")")
		start = l.end
	}
	b.WriteString(string(utf16.Decode(units[start:])))
	return b.String()
}

var mediaFilePrefixes = map[string]string{
	"photo":         "photo",
	"voice_message": "voice_message",
	"video_message": "round_video_message",
	"video_file":    "video",
	"audio_file":    "audio",
	"animation":     "animation",
	"sticker":       "sticker",
	"contact_vcard": "contact",
}

var mediaFileExtensions = map[string]string{
	"image/jpeg":              ".jpg",
	"image/webp":              ".webp",
	"video/mp4":               ".mp4",
	"video/webm":              ".webm",
	"audio/ogg":               ".ogg",
	"audio/mpeg":              ".mp3",
	"text/vcard":              ".vcf",
	"application/x-tgsticker": ".tgs",
}

func mediaFilename(pm *telegram.PendingMedia, msg *tg.Message) string {
	prefix, ok := mediaFilePrefixes[pm.MediaType]
	if !ok {
		prefix = "file"
	}
	ext, ok := mediaFileExtensions[pm.MIMEType]
	if !ok {
		if exts, _ := mime.ExtensionsByType(pm.MIMEType); len(exts) > 0 {
			ext = exts[0]
		}
	}
	date := time.Unix(int64(msg.Date), 0).UTC().Format("02-01-2006_15-04-05")
	return prefix + "_" + strconv.Itoa(msg.ID) + "@" + date + ext
}
