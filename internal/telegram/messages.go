package telegram

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"github.com/nicklasos/telegram-mcp/internal/accounts"
)

// MaxMessages caps how many messages one call returns.
const MaxMessages = 100

// Message is a message as the tools show it: text only, media named.
type Message struct {
	ID        int
	Chat      string // peer ref of the chat it is in ("channel:123")
	Date      time.Time
	Edited    bool
	From      string // sender's name
	FromRef   string // sender's peer ref, if known
	Out       bool   // sent by the account itself
	Mentioned bool   // mentions or replies to the account
	Text      string
	Media     string // "photo", "voice message", "file report.pdf", ...
	ReplyTo   int
	Forwarded string // original sender's name, if forwarded
}

// HistoryQuery selects messages of one chat. Zero values mean "no limit".
type HistoryQuery struct {
	Limit    int
	BeforeID int // only messages older than this ID
	AfterID  int // only messages newer than this ID
	AroundID int // messages around this ID (overrides BeforeID)
	Until    time.Time
}

// SearchQuery is a text search, in one chat or in all of them.
type SearchQuery struct {
	Text     string
	Limit    int
	Since    time.Time
	Until    time.Time
	BeforeID int // one chat only: continue below this message
}

// InputPeer builds the Telegram peer for a stored chat.
func InputPeer(c accounts.Chat) (tg.InputPeerClass, error) {
	switch c.PeerType {
	case accounts.PeerUser:
		return &tg.InputPeerUser{UserID: c.PeerID, AccessHash: c.AccessHash}, nil
	case accounts.PeerChat:
		return &tg.InputPeerChat{ChatID: c.PeerID}, nil
	case accounts.PeerChannel:
		return &tg.InputPeerChannel{ChannelID: c.PeerID, AccessHash: c.AccessHash}, nil
	}
	return nil, fmt.Errorf("unknown peer type %q", c.PeerType)
}

// History returns messages of one chat, oldest first. Reading does not mark
// anything as read.
func (p *Pool) History(ctx context.Context, accountID int64, chat accounts.Chat, q HistoryQuery) ([]Message, error) {
	in, err := InputPeer(chat)
	if err != nil {
		return nil, err
	}
	req := &tg.MessagesGetHistoryRequest{Peer: in, Limit: clampLimit(q.Limit, 30), MinID: q.AfterID}
	switch {
	case q.AroundID > 0:
		req.OffsetID, req.AddOffset = q.AroundID+1, -req.Limit/2
	case q.BeforeID > 0:
		req.OffsetID = q.BeforeID
	}
	if !q.Until.IsZero() {
		req.OffsetDate = int(q.Until.Unix())
	}
	var out []Message
	err = p.Do(ctx, accountID, func(ctx context.Context, api *tg.Client) error {
		res, err := api.MessagesGetHistory(ctx, req)
		if err != nil {
			return err
		}
		out = convert(res)
		return nil
	})
	if err != nil {
		return nil, chatErr(err)
	}
	reverse(out)
	return out, nil
}

// Search finds messages containing q.Text in one chat, newest first.
func (p *Pool) Search(ctx context.Context, accountID int64, chat accounts.Chat, q SearchQuery) ([]Message, error) {
	in, err := InputPeer(chat)
	if err != nil {
		return nil, err
	}
	req := &tg.MessagesSearchRequest{
		Peer: in, Q: q.Text, Filter: &tg.InputMessagesFilterEmpty{},
		Limit: clampLimit(q.Limit, 20), OffsetID: q.BeforeID,
	}
	setDates(&req.MinDate, &req.MaxDate, q.Since, q.Until)
	var out []Message
	err = p.Do(ctx, accountID, func(ctx context.Context, api *tg.Client) error {
		res, err := api.MessagesSearch(ctx, req)
		if err != nil {
			return err
		}
		out = convert(res)
		return nil
	})
	return out, chatErr(err)
}

// SearchAll searches every chat of the account, newest first, and keeps the
// messages for which keep returns true. It pages through at most pages
// result pages, so a search in a few chats out of many may find less.
func (p *Pool) SearchAll(ctx context.Context, accountID int64, q SearchQuery, pages int, keep func(Message) bool) ([]Message, error) {
	limit := clampLimit(q.Limit, 20)
	req := &tg.MessagesSearchGlobalRequest{
		Q: q.Text, Filter: &tg.InputMessagesFilterEmpty{}, Limit: MaxMessages,
		OffsetPeer: &tg.InputPeerEmpty{},
	}
	setDates(&req.MinDate, &req.MaxDate, q.Since, q.Until)
	var out []Message
	err := p.Do(ctx, accountID, func(ctx context.Context, api *tg.Client) error {
		for page := 0; page < pages && len(out) < limit; page++ {
			res, err := api.MessagesSearchGlobal(ctx, req)
			if err != nil {
				return err
			}
			msgs := convert(res)
			for _, m := range msgs {
				if keep(m) && len(out) < limit {
					out = append(out, m)
				}
			}
			next, ok := nextGlobalOffset(res, msgs)
			if !ok || len(msgs) < req.Limit {
				return nil
			}
			req.OffsetRate, req.OffsetPeer, req.OffsetID = next.rate, next.peer, next.id
		}
		return nil
	})
	return out, err
}

// UnreadMentions returns unread messages that mention or reply to the
// account in one chat, oldest first. It does not mark them as read.
func (p *Pool) UnreadMentions(ctx context.Context, accountID int64, chat accounts.Chat, limit int) ([]Message, error) {
	in, err := InputPeer(chat)
	if err != nil {
		return nil, err
	}
	var out []Message
	err = p.Do(ctx, accountID, func(ctx context.Context, api *tg.Client) error {
		res, err := api.MessagesGetUnreadMentions(ctx, &tg.MessagesGetUnreadMentionsRequest{
			Peer: in, Limit: clampLimit(limit, 20),
		})
		if err != nil {
			return err
		}
		out = convert(res)
		return nil
	})
	if err != nil {
		return nil, chatErr(err)
	}
	reverse(out)
	return out, nil
}

type globalOffset struct {
	rate int
	peer tg.InputPeerClass
	id   int
}

// nextGlobalOffset works out where the next page of a global search starts.
func nextGlobalOffset(res tg.MessagesMessagesClass, msgs []Message) (globalOffset, bool) {
	if len(msgs) == 0 {
		return globalOffset{}, false
	}
	last := msgs[len(msgs)-1]
	m, ok := res.AsModified()
	if !ok {
		return globalOffset{}, false
	}
	rate := 0
	if s, ok := res.(*tg.MessagesMessagesSlice); ok {
		rate = s.NextRate
	}
	peer, ok := inputPeerOf(last.Chat, m.GetUsers(), m.GetChats())
	if !ok {
		return globalOffset{}, false
	}
	return globalOffset{rate: rate, peer: peer, id: last.ID}, true
}

func inputPeerOf(ref string, users []tg.UserClass, chats []tg.ChatClass) (tg.InputPeerClass, bool) {
	kind, idStr, _ := strings.Cut(ref, ":")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		return nil, false
	}
	switch kind {
	case accounts.PeerUser:
		for _, u := range users {
			if u, ok := u.(*tg.User); ok && u.ID == id {
				return &tg.InputPeerUser{UserID: id, AccessHash: u.AccessHash}, true
			}
		}
	case accounts.PeerChat:
		return &tg.InputPeerChat{ChatID: id}, true
	case accounts.PeerChannel:
		for _, c := range chats {
			if c, ok := c.(*tg.Channel); ok && c.ID == id {
				return &tg.InputPeerChannel{ChannelID: id, AccessHash: c.AccessHash}, true
			}
		}
	}
	return nil, false
}

// convert turns a Telegram message list into Messages, in the order Telegram
// sent them (newest first). Service messages (joins, pins, ...) are skipped.
func convert(res tg.MessagesMessagesClass) []Message {
	m, ok := res.AsModified()
	if !ok {
		return nil
	}
	names := nameIndex(m.GetUsers(), m.GetChats())
	var out []Message
	for _, raw := range m.GetMessages() {
		msg, ok := raw.(*tg.Message)
		if !ok {
			continue
		}
		out = append(out, convertOne(msg, names))
	}
	return out
}

func convertOne(msg *tg.Message, names map[string]string) Message {
	out := Message{
		ID: msg.ID, Chat: PeerRef(msg.PeerID), Date: time.Unix(int64(msg.Date), 0).UTC(),
		Edited: msg.EditDate != 0 && !msg.EditHide, Out: msg.Out, Mentioned: msg.Mentioned,
		Text: msg.Message, Media: mediaLabel(msg.Media),
	}
	// In a private chat or a channel post there may be no sender: it is the
	// chat itself.
	from := msg.FromID
	if from == nil && !msg.Out {
		from = msg.PeerID
	}
	if from != nil {
		out.FromRef = PeerRef(from)
		out.From = names[out.FromRef]
	}
	if msg.Out {
		out.From = "me"
	}
	if r, ok := msg.ReplyTo.(*tg.MessageReplyHeader); ok {
		out.ReplyTo = r.ReplyToMsgID
	}
	if fwd, ok := msg.GetFwdFrom(); ok {
		switch {
		case fwd.FromName != "":
			out.Forwarded = fwd.FromName
		case fwd.FromID != nil:
			out.Forwarded = names[PeerRef(fwd.FromID)]
		}
		if out.Forwarded == "" {
			out.Forwarded = "someone"
		}
	}
	return out
}

// PeerRef is the "type:id" form used for chats everywhere in this server.
func PeerRef(p tg.PeerClass) string {
	switch p := p.(type) {
	case *tg.PeerUser:
		return accounts.PeerUser + ":" + strconv.FormatInt(p.UserID, 10)
	case *tg.PeerChat:
		return accounts.PeerChat + ":" + strconv.FormatInt(p.ChatID, 10)
	case *tg.PeerChannel:
		return accounts.PeerChannel + ":" + strconv.FormatInt(p.ChannelID, 10)
	}
	return ""
}

func nameIndex(users []tg.UserClass, chats []tg.ChatClass) map[string]string {
	names := make(map[string]string, len(users)+len(chats))
	for _, u := range users {
		if u, ok := u.(*tg.User); ok {
			names[accounts.PeerUser+":"+strconv.FormatInt(u.ID, 10)] = userName(u)
		}
	}
	for _, c := range chats {
		switch c := c.(type) {
		case *tg.Chat:
			names[accounts.PeerChat+":"+strconv.FormatInt(c.ID, 10)] = c.Title
		case *tg.ChatForbidden:
			names[accounts.PeerChat+":"+strconv.FormatInt(c.ID, 10)] = c.Title
		case *tg.Channel:
			names[accounts.PeerChannel+":"+strconv.FormatInt(c.ID, 10)] = c.Title
		case *tg.ChannelForbidden:
			names[accounts.PeerChannel+":"+strconv.FormatInt(c.ID, 10)] = c.Title
		}
	}
	return names
}

// mediaLabel names an attachment in a few words; empty for none.
func mediaLabel(m tg.MessageMediaClass) string {
	switch m := m.(type) {
	case nil, *tg.MessageMediaEmpty, *tg.MessageMediaWebPage:
		return "" // a link preview: the link is in the text
	case *tg.MessageMediaPhoto:
		return "photo"
	case *tg.MessageMediaDocument:
		return documentLabel(m)
	case *tg.MessageMediaGeo, *tg.MessageMediaGeoLive:
		return "location"
	case *tg.MessageMediaVenue:
		return "place: " + m.Title
	case *tg.MessageMediaContact:
		return "contact: " + strings.TrimSpace(m.FirstName+" "+m.LastName)
	case *tg.MessageMediaPoll:
		return "poll: " + m.Poll.Question.Text
	case *tg.MessageMediaDice:
		return "dice " + m.Emoticon
	case *tg.MessageMediaStory:
		return "story"
	}
	return "attachment"
}

func documentLabel(m *tg.MessageMediaDocument) string {
	doc, ok := m.Document.(*tg.Document)
	if !ok {
		return "file"
	}
	label, name := "file", ""
	for _, a := range doc.Attributes {
		switch a := a.(type) {
		case *tg.DocumentAttributeFilename:
			name = a.FileName
		case *tg.DocumentAttributeAudio:
			label = "audio"
			if a.Voice {
				return "voice message"
			}
		case *tg.DocumentAttributeVideo:
			label = "video"
			if a.RoundMessage {
				return "video message"
			}
		case *tg.DocumentAttributeSticker:
			return strings.TrimSpace("sticker " + a.Alt)
		case *tg.DocumentAttributeAnimated:
			return "GIF"
		}
	}
	if name != "" {
		return label + " " + name
	}
	return label
}

func clampLimit(n, def int) int {
	switch {
	case n <= 0:
		return def
	case n > MaxMessages:
		return MaxMessages
	}
	return n
}

func setDates(minDate, maxDate *int, since, until time.Time) {
	if !since.IsZero() {
		*minDate = int(since.Unix())
	}
	if !until.IsZero() {
		*maxDate = int(until.Unix())
	}
}

func reverse(m []Message) {
	for i, j := 0, len(m)-1; i < j; i, j = i+1, j-1 {
		m[i], m[j] = m[j], m[i]
	}
}

// ErrChatUnavailable means Telegram refused to show the chat (left, banned,
// private).
var ErrChatUnavailable = errors.New("telegram refused access to this chat: the account may have left it or been removed")

// chatErr turns Telegram's "no access to this chat" errors into
// ErrChatUnavailable.
func chatErr(err error) error {
	if tgerr.Is(err, "CHANNEL_PRIVATE", "CHAT_FORBIDDEN", "CHANNEL_INVALID", "PEER_ID_INVALID",
		"CHAT_ID_INVALID", "USER_BANNED_IN_CHANNEL", "CHANNEL_PUBLIC_GROUP_NA") {
		return fmt.Errorf("%w (%s)", ErrChatUnavailable, reason(err))
	}
	return err
}
