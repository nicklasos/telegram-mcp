package telegram

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gotd/td/telegram/message/peer"
	"github.com/gotd/td/telegram/query/dialogs"
	"github.com/gotd/td/tg"

	"github.com/nicklasos/telegram-mcp/internal/accounts"
)

// Chat kinds.
const (
	KindDM         = "dm"
	KindBot        = "bot"
	KindSaved      = "saved"
	KindGroup      = "group"
	KindSupergroup = "supergroup"
	KindChannel    = "channel"
)

// MaxDialogs caps how many chats the picker loads per account.
const MaxDialogs = 2000

// dialogTTL is how long a loaded chat list is reused.
const dialogTTL = 2 * time.Minute

// Dialog is a chat in the account's chat list.
type Dialog struct {
	accounts.Chat
	Unread         int
	UnreadMentions int // unread messages that mention or reply to the account
	ReadInboxMaxID int // the last incoming message the account has read
	LastActive     time.Time
}

// Dialogs loads the account's chats, most recent first. A list loaded in the
// last few minutes is reused unless fresh is set.
func (p *Pool) Dialogs(ctx context.Context, accountID int64, fresh bool) ([]Dialog, error) {
	if !fresh {
		if d, ok := p.dialogs.get(accountID); ok {
			return d, nil
		}
	}
	var out []Dialog
	err := p.Do(ctx, accountID, func(ctx context.Context, api *tg.Client) error {
		out = out[:0]
		iter := dialogs.NewQueryBuilder(api).GetDialogs().BatchSize(100).Iter()
		for len(out) < MaxDialogs && iter.Next(ctx) {
			el := iter.Value()
			d, ok := dialogFrom(el.Dialog, el.Entities)
			if !ok {
				continue
			}
			if el.Last != nil {
				d.LastActive = time.Unix(int64(el.Last.GetDate()), 0)
			}
			out = append(out, d)
		}
		return iter.Err()
	})
	if err != nil {
		return nil, err
	}
	p.dialogs.put(accountID, out)
	return out, nil
}

// dialogFrom turns a Telegram dialog into a Dialog. Chats that cannot be read
// (left, deleted, migrated to a supergroup) are skipped.
func dialogFrom(dlg tg.DialogClass, ent peer.Entities) (Dialog, bool) {
	d, ok := dlg.(*tg.Dialog)
	if !ok {
		return Dialog{}, false // a folder entry, not a chat
	}
	out := Dialog{Unread: d.UnreadCount, UnreadMentions: d.UnreadMentionsCount, ReadInboxMaxID: d.ReadInboxMaxID}
	switch p := d.Peer.(type) {
	case *tg.PeerUser:
		u, ok := ent.User(p.UserID)
		if !ok {
			return Dialog{}, false
		}
		out.Chat = accounts.Chat{
			PeerType: accounts.PeerUser, PeerID: u.ID, AccessHash: u.AccessHash,
			Kind: KindDM, Title: userName(u), Username: u.Username,
		}
		switch {
		case u.Self:
			out.Kind, out.Title = KindSaved, "Saved Messages"
		case u.Bot:
			out.Kind = KindBot
		}
	case *tg.PeerChat:
		c, ok := ent.Chat(p.ChatID)
		if !ok || c.Deactivated || c.Left {
			return Dialog{}, false
		}
		out.Chat = accounts.Chat{PeerType: accounts.PeerChat, PeerID: c.ID, Kind: KindGroup, Title: c.Title}
	case *tg.PeerChannel:
		c, ok := ent.Channel(p.ChannelID)
		if !ok || c.Left {
			return Dialog{}, false
		}
		kind := KindSupergroup
		if c.Broadcast {
			kind = KindChannel
		}
		out.Chat = accounts.Chat{
			PeerType: accounts.PeerChannel, PeerID: c.ID, AccessHash: c.AccessHash,
			Kind: kind, Title: c.Title, Username: c.Username,
		}
	default:
		return Dialog{}, false
	}
	return out, true
}

func userName(u *tg.User) string {
	if u.Deleted {
		return "Deleted account"
	}
	name := strings.TrimSpace(u.FirstName + " " + u.LastName)
	switch {
	case name != "":
		return name
	case u.Username != "":
		return "@" + u.Username
	case u.Phone != "":
		return "+" + u.Phone
	}
	return "User " + strconv.FormatInt(u.ID, 10)
}

type dialogCache struct {
	mu    sync.Mutex
	items map[int64]cachedDialogs
}

type cachedDialogs struct {
	at      time.Time
	dialogs []Dialog
}

func (c *dialogCache) get(accountID int64) ([]Dialog, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.items[accountID]
	if !ok || time.Since(e.at) > dialogTTL {
		return nil, false
	}
	return e.dialogs, true
}

func (c *dialogCache) put(accountID int64, d []Dialog) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.items == nil {
		c.items = map[int64]cachedDialogs{}
	}
	c.items[accountID] = cachedDialogs{at: time.Now(), dialogs: d}
}

// Forget drops the account's cached chat list and disconnects its client, so
// the next use starts fresh (e.g. after the account was linked again).
func (p *Pool) Forget(accountID int64) {
	p.dialogs.drop(accountID)
	p.Stop(accountID)
}

func (c *dialogCache) drop(accountID int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.items, accountID)
}
