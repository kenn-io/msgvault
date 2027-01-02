package telegramsync

import (
	"cmp"
	"fmt"
	"log/slog"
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
	text := messageText(msg.Message, msg.Entities)
	if rm, ok := msg.GetRichMessage(); ok {
		if rich := richMessageText(rm); rich != "" {
			if text == "" {
				text = rich
			} else if text != rich {
				text += "\n\n" + rich
			}
		}
	}
	m := telegram.Message{
		ID:           int64(msg.ID),
		Type:         "message",
		SentAt:       time.Unix(int64(msg.Date), 0).UTC(),
		Text:         text,
		Out:          msg.Out,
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
	if fwd, ok := msg.GetFwdFrom(); ok && !fwd.Imported {
		// Both source fields are optional, but the header still marks a forward.
		m.ForwardedFrom = cmp.Or(fwd.FromName, n.of(fwd.FromID), peerKey(fwd.FromID), "Unknown")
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

// richMessageText extracts plain searchable text from a Telegram RichMessage's
// page blocks so rich bot and formatted-block messages are archived with their
// words intact.
func richMessageText(rm tg.RichMessage) string {
	return renderPageBlocks(rm.Blocks)
}

func renderPageBlocks(blocks []tg.PageBlockClass) string {
	var parts []string
	for _, block := range blocks {
		if s := strings.TrimSpace(renderPageBlock(block)); s != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, "\n\n")
}

func renderPageCaption(c tg.PageCaption) string {
	text := strings.TrimSpace(renderRichText(c.Text))
	credit := strings.TrimSpace(renderRichText(c.Credit))
	switch {
	case text != "" && credit != "":
		return text + "\n" + credit
	case text != "":
		return text
	default:
		return credit
	}
}

func renderPageBlock(block tg.PageBlockClass) string {
	switch b := block.(type) {
	case *tg.PageBlockTitle:
		return renderRichText(b.Text)
	case *tg.PageBlockSubtitle:
		return renderRichText(b.Text)
	case *tg.PageBlockAuthorDate:
		return renderRichText(b.Author)
	case *tg.PageBlockHeader:
		return renderRichText(b.Text)
	case *tg.PageBlockSubheader:
		return renderRichText(b.Text)
	case *tg.PageBlockParagraph:
		return renderRichText(b.Text)
	case *tg.PageBlockPreformatted:
		return renderRichText(b.Text)
	case *tg.PageBlockFooter:
		return renderRichText(b.Text)
	case *tg.PageBlockKicker:
		return renderRichText(b.Text)
	case *tg.PageBlockHeading1:
		return renderRichText(b.Text)
	case *tg.PageBlockHeading2:
		return renderRichText(b.Text)
	case *tg.PageBlockHeading3:
		return renderRichText(b.Text)
	case *tg.PageBlockHeading4:
		return renderRichText(b.Text)
	case *tg.PageBlockHeading5:
		return renderRichText(b.Text)
	case *tg.PageBlockHeading6:
		return renderRichText(b.Text)
	case *tg.PageBlockThinking:
		return renderRichText(b.Text)
	case *tg.PageBlockMath:
		return strings.TrimSpace(b.Source)
	case *tg.PageBlockBlockquote:
		return joinNonEmpty("\n", renderRichText(b.Text), renderRichText(b.Caption))
	case *tg.PageBlockPullquote:
		return joinNonEmpty("\n", renderRichText(b.Text), renderRichText(b.Caption))
	case *tg.PageBlockBlockquoteBlocks:
		return joinNonEmpty("\n", renderPageBlocks(b.Blocks), renderRichText(b.Caption))
	case *tg.PageBlockList:
		var lines []string
		for _, item := range b.Items {
			var text string
			switch it := item.(type) {
			case *tg.PageListItemText:
				text = strings.TrimSpace(renderRichText(it.Text))
			case *tg.PageListItemBlocks:
				text = strings.TrimSpace(renderPageBlocks(it.Blocks))
			}
			if text != "" {
				lines = append(lines, "- "+text)
			}
		}
		return strings.Join(lines, "\n")
	case *tg.PageBlockOrderedList:
		var lines []string
		for i, item := range b.Items {
			var num, text string
			switch it := item.(type) {
			case *tg.PageListOrderedItemText:
				num, text = it.Num, strings.TrimSpace(renderRichText(it.Text))
			case *tg.PageListOrderedItemBlocks:
				num, text = it.Num, strings.TrimSpace(renderPageBlocks(it.Blocks))
			}
			if text != "" {
				if num == "" {
					num = strconv.Itoa(i + 1)
				}
				lines = append(lines, num+". "+text)
			}
		}
		return strings.Join(lines, "\n")
	case *tg.PageBlockTable:
		var lines []string
		if title := strings.TrimSpace(renderRichText(b.Title)); title != "" {
			lines = append(lines, title)
		}
		for _, row := range b.Rows {
			var cells []string
			for _, cell := range row.Cells {
				if c := strings.TrimSpace(renderRichText(cell.Text)); c != "" {
					cells = append(cells, c)
				}
			}
			if len(cells) > 0 {
				lines = append(lines, strings.Join(cells, " | "))
			}
		}
		return strings.Join(lines, "\n")
	case *tg.PageBlockDetails:
		return joinNonEmpty("\n", renderRichText(b.Title), renderPageBlocks(b.Blocks))
	case *tg.PageBlockRelatedArticles:
		var lines []string
		if title := strings.TrimSpace(renderRichText(b.Title)); title != "" {
			lines = append(lines, title)
		}
		for _, art := range b.Articles {
			line := joinNonEmpty(" — ", strings.TrimSpace(art.Title), strings.TrimSpace(art.Description))
			if art.URL != "" && !strings.Contains(line, art.URL) {
				line = joinNonEmpty(" ", line, "("+art.URL+")")
			}
			if line != "" {
				lines = append(lines, line)
			}
		}
		return strings.Join(lines, "\n")
	case *tg.PageBlockCover:
		return renderPageBlock(b.Cover)
	case *tg.PageBlockPhoto:
		return renderPageCaption(b.Caption)
	case *tg.PageBlockVideo:
		return renderPageCaption(b.Caption)
	case *tg.PageBlockAudio:
		return renderPageCaption(b.Caption)
	case *tg.PageBlockDocument:
		return renderPageCaption(b.Caption)
	case *tg.PageBlockMap:
		return renderPageCaption(b.Caption)
	case *tg.PageBlockEmbed:
		return renderPageCaption(b.Caption)
	case *tg.PageBlockEmbedPost:
		return joinNonEmpty("\n", strings.TrimSpace(b.Author), renderPageBlocks(b.Blocks), renderPageCaption(b.Caption))
	case *tg.PageBlockCollage:
		return joinNonEmpty("\n", renderPageBlocks(b.Items), renderPageCaption(b.Caption))
	case *tg.PageBlockSlideshow:
		return joinNonEmpty("\n", renderPageBlocks(b.Items), renderPageCaption(b.Caption))
	case *tg.PageBlockButtonRow:
		var labels []string
		for _, btn := range b.Buttons {
			if rendered := renderRichButton(btn.Text, btn.Type); rendered != "" {
				labels = append(labels, rendered)
			}
		}
		return strings.Join(labels, " | ")
	default:
		slog.Warn("telegramsync: skipping unknown rich-message page block", "type", fmt.Sprintf("%T", block))
		return ""
	}
}

func renderRichText(rt tg.RichTextClass) string {
	switch t := rt.(type) {
	case nil, *tg.TextEmpty, *tg.TextImage:
		return ""
	case *tg.TextPlain:
		return t.Text
	case *tg.TextBold:
		return renderRichText(t.Text)
	case *tg.TextItalic:
		return renderRichText(t.Text)
	case *tg.TextUnderline:
		return renderRichText(t.Text)
	case *tg.TextStrike:
		return renderRichText(t.Text)
	case *tg.TextFixed:
		return renderRichText(t.Text)
	case *tg.TextSubscript:
		return renderRichText(t.Text)
	case *tg.TextSuperscript:
		return renderRichText(t.Text)
	case *tg.TextMarked:
		return renderRichText(t.Text)
	case *tg.TextSpoiler:
		return renderRichText(t.Text)
	case *tg.TextMention:
		return renderRichText(t.Text)
	case *tg.TextMentionName:
		return renderRichText(t.Text)
	case *tg.TextHashtag:
		return renderRichText(t.Text)
	case *tg.TextBotCommand:
		return renderRichText(t.Text)
	case *tg.TextCashtag:
		return renderRichText(t.Text)
	case *tg.TextAutoURL:
		return renderRichText(t.Text)
	case *tg.TextAutoEmail:
		return renderRichText(t.Text)
	case *tg.TextAutoPhone:
		return renderRichText(t.Text)
	case *tg.TextBankCard:
		return renderRichText(t.Text)
	case *tg.TextTonAddress:
		return renderRichText(t.Text)
	case *tg.TextAnchor:
		return renderRichText(t.Text)
	case *tg.TextDate:
		return renderRichText(t.Text)
	case *tg.TextButton:
		return renderRichButton(t.Text, t.Type)
	case *tg.TextDiff:
		return renderRichText(t.Text)
	case *tg.TextMath:
		return t.Source
	case *tg.TextCustomEmoji:
		return t.Alt
	case *tg.TextURL:
		label := renderRichText(t.Text)
		if t.URL != "" && t.URL != label {
			if label == "" {
				return t.URL
			}
			return label + " (" + t.URL + ")"
		}
		return label
	case *tg.TextEmail:
		label := renderRichText(t.Text)
		if t.Email != "" && t.Email != label {
			if label == "" {
				return t.Email
			}
			return label + " (" + t.Email + ")"
		}
		return label
	case *tg.TextPhone:
		label := renderRichText(t.Text)
		if t.Phone != "" && t.Phone != label {
			if label == "" {
				return t.Phone
			}
			return label + " (" + t.Phone + ")"
		}
		return label
	case *tg.TextConcat:
		var b strings.Builder
		for _, child := range t.Texts {
			b.WriteString(renderRichText(child))
		}
		return b.String()
	default:
		slog.Warn("telegramsync: skipping unknown rich-text node", "type", fmt.Sprintf("%T", rt))
		return ""
	}
}

func renderRichButton(text tg.RichTextClass, btnType tg.InlineButtonTypeClass) string {
	label := strings.TrimSpace(renderRichText(text))
	var targetURL string
	switch v := btnType.(type) {
	case *tg.InlineButtonTypeURL:
		targetURL = strings.TrimSpace(v.URL)
	case *tg.InlineButtonTypeURLAuth:
		targetURL = strings.TrimSpace(v.URL)
	case *tg.InputInlineButtonTypeURLAuth:
		targetURL = strings.TrimSpace(v.URL)
	case *tg.InlineButtonTypeWebView:
		targetURL = strings.TrimSpace(v.URL)
	}
	if targetURL != "" && targetURL != label {
		if label == "" {
			return targetURL
		}
		return label + " (" + targetURL + ")"
	}
	return label
}

func joinNonEmpty(sep string, parts ...string) string {
	var nonEmpty []string
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			nonEmpty = append(nonEmpty, trimmed)
		}
	}
	return strings.Join(nonEmpty, sep)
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
	date := time.Unix(int64(msg.Date), 0).UTC().Format("02-01-2006_15-04-05")
	return prefix + "_" + strconv.Itoa(msg.ID) + "@" + date + mediaFileExtensions[pm.MIMEType]
}
