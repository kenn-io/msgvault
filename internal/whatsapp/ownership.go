package whatsapp

import (
	"context"
	"database/sql"
	"fmt"
	"slices"

	"go.kenn.io/msgvault/internal/store"
)

// resolvedChatGroup groups one or more visible Android chats that resolve to
// the same msgvault conversation (for example, a direct phone-JID chat and its
// mapped @lid alias chat). Phone-JID chats are ordered before @lid chats so
// primary metadata and --limit behavior stay deterministic.
type resolvedChatGroup struct {
	sourceConvID string
	convType     string
	title        string
	primaryChat  waChat
	chats        []waChat
	chatRowIDs   []int64
}

// androidOwnershipPlan captures chat and message ownership resolved before any
// archive writes begin. Hidden chats are included in chatToConv and
// sharedMessages so hiding a chat never moves shared messages to another chat
// or strands their replies, while groups contains only visible chats so hidden
// chat contents are never imported.
type androidOwnershipPlan struct {
	groups         []resolvedChatGroup
	chatToConv     map[int64]string
	phoneAliases   map[string][]string
	sharedMessages map[messageKey]struct{}
}

func planAndroidOwnership(
	ctx context.Context,
	st *store.Store,
	sourceID int64,
	waDB *sql.DB,
	allChats []waChat,
	lidMap map[int64]waLidMapping,
) (*androidOwnershipPlan, error) {
	visiblePhoneChats := make(map[string]bool)
	phoneAliases := make(map[string][]string)
	addPhoneAlias := func(phoneConvID, alias string) {
		if phoneConvID == "" || alias == "" || alias == phoneConvID {
			return
		}
		if !slices.Contains(phoneAliases[phoneConvID], alias) {
			phoneAliases[phoneConvID] = append(phoneAliases[phoneConvID], alias)
		}
	}
	for lidRowID, mapping := range lidMap {
		if phoneConvID := resolveLidConversationID(lidRowID, lidMap); phoneConvID != "" {
			addPhoneAlias(phoneConvID, mapping.LidRawString)
		}
	}
	for _, chat := range allChats {
		if !isGroupChat(chat) && chat.Server != lidServer && chat.RawString != "" {
			if chat.Hidden == 0 {
				visiblePhoneChats[chat.RawString] = true
			}
		} else if !isGroupChat(chat) && chat.Server == lidServer && chat.RawString != "" {
			if phoneConvID := resolveLidConversationID(chat.JIDRowID, lidMap); phoneConvID != "" {
				addPhoneAlias(phoneConvID, chat.RawString)
			}
		}
	}
	for phoneConvID := range phoneAliases {
		slices.Sort(phoneAliases[phoneConvID])
	}

	archivedPhoneCache := make(map[string]bool)
	phoneConvArchived := func(phoneConvID string) (bool, error) {
		if exists, ok := archivedPhoneCache[phoneConvID]; ok {
			return exists, nil
		}
		_, exists, err := st.LookupConversationIDContext(ctx, sourceID, phoneConvID)
		if err != nil {
			return false, fmt.Errorf("lookup conversation %s: %w", phoneConvID, err)
		}
		archivedPhoneCache[phoneConvID] = exists
		return exists, nil
	}

	chatToConv := make(map[int64]string, len(allChats))
	groupIdxByConv := make(map[string]int)
	var groups []resolvedChatGroup

	for _, chat := range allChats {
		sourceConvID, convType, title := mapConversation(chat)
		if !isGroupChat(chat) && chat.Server == lidServer {
			if phoneConvID := resolveLidConversationID(chat.JIDRowID, lidMap); phoneConvID != "" {
				if visiblePhoneChats[phoneConvID] {
					sourceConvID = phoneConvID
				} else {
					exists, err := phoneConvArchived(phoneConvID)
					if err != nil {
						return nil, err
					}
					if exists {
						sourceConvID = phoneConvID
					}
				}
			}
		}
		// Count hidden chats for ownership, but never import their contents.
		chatToConv[chat.RowID] = sourceConvID
		if chat.Hidden != 0 {
			continue
		}

		idx, ok := groupIdxByConv[sourceConvID]
		if !ok {
			idx = len(groups)
			groupIdxByConv[sourceConvID] = idx
			groups = append(groups, resolvedChatGroup{
				sourceConvID: sourceConvID,
				convType:     convType,
				title:        title,
				primaryChat:  chat,
			})
		}
		g := &groups[idx]
		g.chats = append(g.chats, chat)
		if g.title == "" && title != "" {
			g.title = title
		}
		if g.primaryChat.Server == lidServer && chat.Server != lidServer {
			g.primaryChat = chat
			if title != "" {
				g.title = title
			}
		}
	}

	for i := range groups {
		g := &groups[i]
		// Order phone-JID chats before @lid chats within a group while keeping
		// sort_timestamp descending order within each tier.
		slices.SortStableFunc(g.chats, func(a, b waChat) int {
			aLid := a.Server == lidServer
			bLid := b.Server == lidServer
			if aLid != bLid {
				if aLid {
					return 1
				}
				return -1
			}
			return 0
		})
		g.primaryChat = g.chats[0]
		g.chatRowIDs = make([]int64, len(g.chats))
		for j, c := range g.chats {
			g.chatRowIDs[j] = c.RowID
		}
	}

	sharedMessages, err := fetchCrossConversationSharedMessages(ctx, waDB, chatToConv)
	if err != nil {
		return nil, err
	}

	return &androidOwnershipPlan{
		groups:         groups,
		chatToConv:     chatToConv,
		phoneAliases:   phoneAliases,
		sharedMessages: sharedMessages,
	}, nil
}

// foldedAndroidMessage holds the combined fields of one Android message after
// folding its sibling visible @lid alias rows within the same conversation.
type foldedAndroidMessage struct {
	msg        waMessage
	bodyText   sql.NullString
	caption    sql.NullString
	media      []waMedia
	quoted     waQuoted
	hasQuoted  bool
	reactions  []waReaction
	senderRows []waMessage
}

func foldAndroidAliasMessages(
	primary waMessage,
	aliases []waMessage,
	mediaMap map[int64]waMedia,
	quotedMap map[int64]waQuoted,
	reactionMap map[int64][]waReaction,
) foldedAndroidMessage {
	folded := foldedAndroidMessage{
		msg:        primary,
		senderRows: make([]waMessage, 0, 1+len(aliases)),
	}
	folded.senderRows = append(folded.senderRows, primary)

	primaryText := ""
	if primary.TextData.Valid {
		primaryText = primary.TextData.String
	}
	primaryMedia, hasPrimaryMedia := mediaMap[primary.RowID]
	primaryCaption := ""
	if hasPrimaryMedia {
		folded.media = append(folded.media, primaryMedia)
		if primaryMedia.MediaCaption.Valid {
			primaryCaption = primaryMedia.MediaCaption.String
		}
	}

	quoted, hasQuoted := quotedMap[primary.RowID]
	reactions := append([]waReaction(nil), reactionMap[primary.RowID]...)

	aliasText := ""
	aliasCaption := ""
	for _, alias := range aliases {
		folded.senderRows = append(folded.senderRows, alias)
		if alias.Starred != 0 {
			folded.msg.Starred = 1
		}
		if aliasText == "" && alias.TextData.Valid && alias.TextData.String != "" {
			aliasText = alias.TextData.String
		}
		if aMedia, ok := mediaMap[alias.RowID]; ok {
			folded.media = append(folded.media, aMedia)
			if aliasCaption == "" && aMedia.MediaCaption.Valid && aMedia.MediaCaption.String != "" {
				aliasCaption = aMedia.MediaCaption.String
			}
		}
		if !hasQuoted {
			if aq, ok := quotedMap[alias.RowID]; ok {
				quoted, hasQuoted = aq, true
			}
		}
		if aRx := reactionMap[alias.RowID]; len(aRx) > 0 {
			reactions = append(reactions, aRx...)
		}
	}

	caption := primaryCaption
	if caption == "" {
		caption = aliasCaption
	}
	text := primaryText
	if text == "" && primaryCaption == "" {
		text = aliasText
	}
	if text != "" {
		folded.msg.TextData = sql.NullString{String: text, Valid: true}
	}
	if caption != "" {
		folded.caption = sql.NullString{String: caption, Valid: true}
	}

	switch {
	case text != "" && caption != "" && text != caption:
		folded.bodyText = sql.NullString{String: text + "\n\n" + caption, Valid: true}
	case text != "":
		folded.bodyText = sql.NullString{String: text, Valid: true}
	case caption != "":
		folded.bodyText = sql.NullString{String: caption, Valid: true}
	}

	folded.quoted = quoted
	folded.hasQuoted = hasQuoted
	folded.reactions = reactions
	return folded
}
