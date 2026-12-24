package meta

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"

	"go.kenn.io/msgvault/internal/store"
)

var (
	// ErrReplySent means this exact reply was already posted to the comment.
	ErrReplySent = errors.New("this reply was already posted to the comment")
	// ErrReplyUnknown means an earlier send of this exact reply may have been posted.
	ErrReplyUnknown = errors.New("an earlier send of this reply has an unknown outcome")
	// ErrReplyNotArchived means the reply was posted, but only a later sync
	// can archive it.
	ErrReplyNotArchived = errors.New("the reply was posted but is not archived yet; the next sync archives it")
)

// CheckReplyDelivery checks the account rule for previews and sends.
func CheckReplyDelivery(ctx context.Context, st *store.Store, sourceID int64) error {
	policy, err := st.GetDeliveryPolicyContext(ctx, store.DeliveryPolicyQuery{SourceID: sourceID})
	if err != nil {
		return err
	}
	if policy.Reason == "source_off" {
		return errors.New("account sending is off")
	}
	return nil
}

// ReplyToComment posts body as a public reply to target and archives the
// reply. The send is recorded before Meta is called, so when Meta's answer is
// lost an identical reply is refused until ClearUnknownReply.
func ReplyToComment(ctx context.Context, st *store.Store, client *Client, target CommentTarget, body string) (replyID string, retErr error) {
	platform, ok := commentPlatforms[target.SourceType]
	if !ok || !safeObjectID(target.CommentID) || body == "" {
		return "", errors.New("invalid comment reply")
	}
	execution, source, err := lockActiveSource(ctx, st, target.SourceID)
	if err != nil {
		return "", err
	}
	defer func() { retErr = errors.Join(retErr, execution.Release()) }()
	if err := CheckReplyDelivery(ctx, st, target.SourceID); err != nil {
		return "", err
	}
	prior, err := st.LatestMetaCommentReplyContext(ctx, target.SourceID, target.CommentID, body)
	switch {
	case err == nil && prior.State == store.MetaCommentReplySent:
		return "", ErrReplySent
	case err == nil:
		return "", ErrReplyUnknown
	case !errors.Is(err, sql.ErrNoRows):
		return "", err
	}
	record, err := st.StartMetaCommentReplyContext(ctx, target.SourceID, target.CommentID, body)
	if err != nil {
		return "", err
	}
	var posted struct {
		ID string `json:"id"`
	}
	err = client.post(ctx, url.PathEscape(target.CommentID)+"/"+platform.replyEdge, url.Values{"message": {body}}, &posted)
	// Record what Meta did even if the caller has gone away.
	local := context.WithoutCancel(ctx)
	if apiErr, ok := errors.AsType[*APIError](err); ok && apiErr.Status < 500 {
		// Meta refused the reply, so sending it again cannot duplicate it.
		return "", errors.Join(err, st.FinishMetaCommentReplyContext(local, record, store.MetaCommentReplyFailed, ""))
	}
	if err == nil && !safeObjectID(posted.ID) {
		err = errors.New("meta did not return the reply's ID")
	}
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrReplyUnknown, err)
	}
	if err := st.FinishMetaCommentReplyContext(local, record, store.MetaCommentReplySent, posted.ID); err != nil {
		// The open record still blocks a resend, which is what the owner needs.
		return posted.ID, fmt.Errorf("reply %s was posted, but msgvault could not record it; check the comment on %s before sending it again: %w",
			posted.ID, platform.name, err)
	}
	// Archive the reply as sync will see it. Meta decides its parent, which
	// may not be the target, for example for a Facebook reply to a reply.
	reply, err := client.readComment(local, target.SourceType, posted.ID)
	switch {
	case err != nil:
	case reply.ID != posted.ID:
		err = errors.New("meta returned a different comment")
	case reply.Parent == nil && target.SourceType == SourceType && target.metadata.ParentID != target.metadata.PostID:
		// Only Meta knows where a reply to a nested comment went. Guessing
		// would make every later sync of that thread fail.
		err = errors.New("meta did not say which comment the reply belongs to")
	default:
		err = archiveReply(local, st, source, target, reply)
	}
	if err != nil {
		return posted.ID, fmt.Errorf("%w: %w", ErrReplyNotArchived, err)
	}
	return posted.ID, nil
}

// ClearUnknownReply lets an identical reply be sent again after the owner
// has checked on Meta that the earlier send did not post.
func ClearUnknownReply(ctx context.Context, st *store.Store, target CommentTarget, body string) (retErr error) {
	execution, _, err := lockActiveSource(ctx, st, target.SourceID)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, execution.Release()) }()
	prior, err := st.LatestMetaCommentReplyContext(ctx, target.SourceID, target.CommentID, body)
	if errors.Is(err, sql.ErrNoRows) || err == nil && prior.State != store.MetaCommentReplySending {
		return errors.New("no reply with this text has an unknown outcome")
	}
	if err != nil {
		return err
	}
	return st.FinishMetaCommentReplyContext(ctx, prior.ID, store.MetaCommentReplyFailed, "")
}

// readComment reads one comment with the fields sync reads.
func (c *Client) readComment(ctx context.Context, sourceType, id string) (Object, error) {
	if !safeObjectID(id) {
		return Object{}, errors.New("invalid Graph object ID")
	}
	if sourceType == InstagramSourceType {
		var comment IGComment
		if err := c.get(ctx, url.PathEscape(id), url.Values{"fields": {instagramCommentFields}}, &comment); err != nil {
			return Object{}, err
		}
		return instagramCommentObject(&comment), nil
	}
	var comment Object
	err := c.get(ctx, url.PathEscape(id), url.Values{"fields": {facebookCommentFields}}, &comment)
	return comment, err
}

func archiveReply(ctx context.Context, st *store.Store, source *store.Source, target CommentTarget, reply Object) error {
	m := target.metadata
	root, edge := m.PostID, Posts
	switch {
	case m.InstagramAccountID != "":
		root, edge = m.MediaID, instagramMediaEdge
	case m.Visitor:
		edge = VisitorPosts
	case m.Ad && !m.Organic:
		edge = AdsPosts
	}
	run := &importRun{imp: &Importer{store: st, instagram: m.InstagramAccountID}, app: m.AppID, page: m.PageID, source: source, sum: &ImportSummary{}}
	return run.persist(ctx, reply, root, target.CommentID, edge)
}
