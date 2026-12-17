// Package tools is the MCP server: the tools AI apps call to read the
// Telegram chats a user checked on the web page. Every chat goes through the
// user's allow list; other chats can be neither read nor found.
package tools

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/nicklasos/telegram-mcp/config"
	"github.com/nicklasos/telegram-mcp/internal/accounts"
	"github.com/nicklasos/telegram-mcp/internal/telegram"
)

// Telegram reads from linked accounts (telegram.Pool).
type Telegram interface {
	Dialogs(ctx context.Context, accountID int64, fresh bool) ([]telegram.Dialog, error)
	History(ctx context.Context, accountID int64, chat accounts.Chat, q telegram.HistoryQuery) ([]telegram.Message, error)
	Search(ctx context.Context, accountID int64, chat accounts.Chat, q telegram.SearchQuery) ([]telegram.Message, error)
	SearchAll(ctx context.Context, accountID int64, q telegram.SearchQuery, pages int, keep func(telegram.Message) bool) ([]telegram.Message, error)
	UnreadMentions(ctx context.Context, accountID int64, chat accounts.Chat, limit int) ([]telegram.Message, error)
}

// Accounts lists a user's accounts and their allowed chats (accounts.Service).
type Accounts interface {
	List(ctx context.Context, userID int64) ([]accounts.Account, error)
	AllowedChats(ctx context.Context, accountID int64) ([]accounts.Chat, error)
}

// UserFunc says which user a tool call acts for.
type UserFunc func(ctx context.Context, req *mcp.CallToolRequest) (int64, error)

// Deps is what the tools need.
type Deps struct {
	Telegram  Telegram
	Accounts  Accounts
	User      UserFunc
	PublicURL string // for "fix it on the web page" hints
	Log       *slog.Logger
}

// Limits.
const (
	searchPages     = 5 // global search pages per account (100 messages each)
	maxSearch       = 50
	maxNewChats     = 30
	maxPerChat      = 50
	defaultPerChat  = 10
	defaultNewChats = 10
)

const instructions = `Reads the user's Telegram chats, read-only. Only the chats the user checked
on the server's web page are visible; others cannot be read or found. Nothing
is marked as read.

Start with list_chats (or whats_new / aimed_at_me). Chats are named by the id
list_chats gives ("channel:123"), an @username, or their title. Users may link
several Telegram accounts: tools look at all of them unless "account" names
one. Messages are text only; attachments are named ("photo", "voice message").
Times are UTC.`

// New returns the MCP server.
func New(d Deps) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "telegram-mcp", Title: "Telegram", Version: config.AppVersion},
		&mcp.ServerOptions{Instructions: instructions})
	t := &tools{Deps: d}
	ro := func(title string) *mcp.ToolAnnotations {
		open := true
		return &mcp.ToolAnnotations{Title: title, ReadOnlyHint: true, IdempotentHint: true, OpenWorldHint: &open}
	}
	mcp.AddTool(s, &mcp.Tool{
		Name:        "list_accounts",
		Description: "List the user's linked Telegram accounts and how many chats each lets you read.",
		Annotations: ro("List Telegram accounts"),
	}, t.listAccounts)
	mcp.AddTool(s, &mcp.Tool{
		Name: "list_chats",
		Description: "List the chats you may read, with unread counts and when the last message came. " +
			"Use the id from here to name a chat in other tools.",
		Annotations: ro("List chats"),
	}, t.listChats)
	mcp.AddTool(s, &mcp.Tool{
		Name: "read_messages",
		Description: "Read messages of one chat, oldest first. Without before_id/after_id/around_id it returns the latest. " +
			"To page back, pass next_before_id from the previous result as before_id.",
		Annotations: ro("Read messages"),
	}, t.readMessages)
	mcp.AddTool(s, &mcp.Tool{
		Name: "search_messages",
		Description: "Search message text, in one chat or in all chats you may read (newest first). " +
			"Telegram matches whole words and word starts.",
		Annotations: ro("Search messages"),
	}, t.searchMessages)
	mcp.AddTool(s, &mcp.Tool{
		Name: "whats_new",
		Description: "Unread messages in the chats you may read, most recently active chats first. " +
			"Does not mark anything as read.",
		Annotations: ro("What's new"),
	}, t.whatsNew)
	mcp.AddTool(s, &mcp.Tool{
		Name: "aimed_at_me",
		Description: "Unread messages aimed at the user: direct messages, and messages in groups that mention " +
			"the user or reply to them. Does not mark anything as read.",
		Annotations: ro("Messages for me"),
	}, t.aimedAtMe)
	return s
}

type tools struct{ Deps }

// --- outputs ---

// AccountOut is a linked account.
type AccountOut struct {
	ID           int64  `json:"id"`
	Name         string `json:"name"`
	Username     string `json:"username,omitempty"`
	Default      bool   `json:"default,omitempty"`
	Status       string `json:"status"`
	ChatsAllowed int    `json:"chats_allowed"`
}

// ChatOut is a chat you may read.
type ChatOut struct {
	ID             string `json:"id"`
	Title          string `json:"title"`
	Username       string `json:"username,omitempty"`
	Kind           string `json:"kind"`
	Account        string `json:"account"`
	Unread         int    `json:"unread,omitempty"`
	UnreadMentions int    `json:"unread_mentions,omitempty"`
	LastMessage    string `json:"last_message,omitempty"`
}

// MessageOut is one message.
type MessageOut struct {
	ID            int    `json:"id"`
	Date          string `json:"date"`
	From          string `json:"from"`
	Text          string `json:"text,omitempty"`
	Attachment    string `json:"attachment,omitempty"`
	ReplyTo       int    `json:"reply_to,omitempty"`
	ForwardedFrom string `json:"forwarded_from,omitempty"`
	MentionsMe    bool   `json:"mentions_me,omitempty"`
	Edited        bool   `json:"edited,omitempty"`
	Chat          string `json:"chat,omitempty"` // search results only
	ChatTitle     string `json:"chat_title,omitempty"`
}

// ChatMessages is a chat with some of its messages.
type ChatMessages struct {
	Chat     ChatOut      `json:"chat"`
	Messages []MessageOut `json:"messages"`
	More     bool         `json:"more,omitempty"` // there are more unread than shown
}

// --- list_accounts ---

type noInput struct{}

type accountsOut struct {
	Accounts []AccountOut `json:"accounts"`
}

func (t *tools) listAccounts(ctx context.Context, req *mcp.CallToolRequest, _ noInput) (*mcp.CallToolResult, accountsOut, error) {
	userID, err := t.User(ctx, req)
	if err != nil {
		return nil, accountsOut{}, err
	}
	list, err := t.Accounts.List(ctx, userID)
	if err != nil {
		return nil, accountsOut{}, err
	}
	out := accountsOut{Accounts: []AccountOut{}}
	for _, a := range list {
		chats, err := t.Accounts.AllowedChats(ctx, a.ID)
		if err != nil {
			return nil, accountsOut{}, err
		}
		out.Accounts = append(out.Accounts, AccountOut{
			ID: a.ID, Name: a.DisplayName, Username: a.Username, Default: a.IsDefault,
			Status: statusText(a), ChatsAllowed: len(chats),
		})
	}
	return nil, out, nil
}

// --- list_chats ---

type listChatsIn struct {
	Account    string `json:"account,omitempty" jsonschema:"only this account: its id, @username or name (default: all accounts)"`
	Query      string `json:"query,omitempty" jsonschema:"only chats whose title or @username contains this"`
	Kind       string `json:"kind,omitempty" jsonschema:"only this kind: dm, bot, saved, group, supergroup or channel"`
	OnlyUnread bool   `json:"only_unread,omitempty" jsonschema:"only chats with unread messages"`
}

type chatsOut struct {
	Chats []ChatOut `json:"chats"`
	Notes []string  `json:"notes,omitempty"`
}

func (t *tools) listChats(ctx context.Context, req *mcp.CallToolRequest, in listChatsIn) (*mcp.CallToolResult, chatsOut, error) {
	scopes, notes, err := t.scopes(ctx, req, in.Account)
	if err != nil {
		return nil, chatsOut{}, err
	}
	out := chatsOut{Chats: []ChatOut{}, Notes: notes}
	q := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(in.Query), "@"))
	for _, sc := range scopes {
		info, err := t.dialogInfo(ctx, sc.account, false)
		if err != nil {
			out.Notes = append(out.Notes, sc.account.Label()+": unread counts unavailable: "+t.explain(sc.account, err).Error())
		}
		for _, c := range sc.chats {
			co := chatOut(sc.account, c, info[c.Ref()])
			switch {
			case in.Kind != "" && c.Kind != in.Kind,
				in.OnlyUnread && co.Unread == 0,
				q != "" && !strings.Contains(strings.ToLower(c.Title), q) && !strings.Contains(strings.ToLower(c.Username), q):
				continue
			}
			out.Chats = append(out.Chats, co)
		}
	}
	slices.SortStableFunc(out.Chats, func(a, b ChatOut) int { return strings.Compare(b.LastMessage, a.LastMessage) })
	return nil, out, nil
}

// --- read_messages ---

type readIn struct {
	Chat     string `json:"chat" jsonschema:"the chat: its id from list_chats, its @username or its title"`
	Account  string `json:"account,omitempty" jsonschema:"the account, if the chat is in several (default: the default account)"`
	Limit    int    `json:"limit,omitempty" jsonschema:"how many messages (default 30, at most 100)"`
	BeforeID int    `json:"before_id,omitempty" jsonschema:"only messages older than this message id"`
	AfterID  int    `json:"after_id,omitempty" jsonschema:"only messages newer than this message id"`
	AroundID int    `json:"around_id,omitempty" jsonschema:"messages around this message id, to see its context"`
	Until    string `json:"until,omitempty" jsonschema:"only messages sent before this time (2026-01-31 or RFC 3339)"`
}

type readOut struct {
	ChatMessages
	NextBeforeID int `json:"next_before_id,omitempty"`
}

func (t *tools) readMessages(ctx context.Context, req *mcp.CallToolRequest, in readIn) (*mcp.CallToolResult, readOut, error) {
	until, err := parseTime(in.Until, true)
	if err != nil {
		return nil, readOut{}, err
	}
	sc, chat, err := t.findChat(ctx, req, in.Account, in.Chat)
	if err != nil {
		return nil, readOut{}, err
	}
	limit := clamp(in.Limit, 30, telegram.MaxMessages)
	msgs, err := t.Telegram.History(ctx, sc.account.ID, chat, telegram.HistoryQuery{
		Limit: limit, BeforeID: in.BeforeID, AfterID: in.AfterID, AroundID: in.AroundID, Until: until,
	})
	if err != nil {
		return nil, readOut{}, t.explain(sc.account, err)
	}
	out := readOut{ChatMessages: ChatMessages{Chat: chatOut(sc.account, chat, telegram.Dialog{}), Messages: messagesOut(msgs, nil)}}
	if len(msgs) == limit && in.AroundID == 0 {
		out.NextBeforeID = msgs[0].ID
	}
	return nil, out, nil
}

// --- search_messages ---

type searchIn struct {
	Query   string `json:"query" jsonschema:"the words to find"`
	Chat    string `json:"chat,omitempty" jsonschema:"only this chat (default: all chats you may read)"`
	Account string `json:"account,omitempty" jsonschema:"only this account (default: all)"`
	Limit   int    `json:"limit,omitempty" jsonschema:"how many results (default 20, at most 50)"`
	Since   string `json:"since,omitempty" jsonschema:"only messages sent from this time on (2026-01-31 or RFC 3339)"`
	Until   string `json:"until,omitempty" jsonschema:"only messages sent before this time (2026-01-31 or RFC 3339)"`
}

type searchOut struct {
	Results []MessageOut `json:"results"`
	Notes   []string     `json:"notes,omitempty"`
}

func (t *tools) searchMessages(ctx context.Context, req *mcp.CallToolRequest, in searchIn) (*mcp.CallToolResult, searchOut, error) {
	if strings.TrimSpace(in.Query) == "" {
		return nil, searchOut{}, errors.New("query is empty")
	}
	since, err := parseTime(in.Since, false)
	if err != nil {
		return nil, searchOut{}, err
	}
	until, err := parseTime(in.Until, true)
	if err != nil {
		return nil, searchOut{}, err
	}
	q := telegram.SearchQuery{Text: in.Query, Limit: clamp(in.Limit, 20, maxSearch), Since: since, Until: until}
	out := searchOut{Results: []MessageOut{}}

	if in.Chat != "" {
		sc, chat, err := t.findChat(ctx, req, in.Account, in.Chat)
		if err != nil {
			return nil, searchOut{}, err
		}
		msgs, err := t.Telegram.Search(ctx, sc.account.ID, chat, q)
		if err != nil {
			return nil, searchOut{}, t.explain(sc.account, err)
		}
		out.Results = messagesOut(msgs, map[string]accounts.Chat{chat.Ref(): chat})
		return nil, out, nil
	}

	scopes, notes, err := t.scopes(ctx, req, in.Account)
	if err != nil {
		return nil, searchOut{}, err
	}
	out.Notes = notes
	var all []telegram.Message
	titles := map[string]accounts.Chat{}
	for _, sc := range scopes {
		allowed := map[string]accounts.Chat{}
		for _, c := range sc.chats {
			allowed[c.Ref()], titles[c.Ref()] = c, c
		}
		if len(allowed) == 0 {
			continue
		}
		msgs, err := t.Telegram.SearchAll(ctx, sc.account.ID, q, searchPages, func(m telegram.Message) bool {
			_, ok := allowed[m.Chat]
			return ok
		})
		if err != nil {
			out.Notes = append(out.Notes, sc.account.Label()+": "+t.explain(sc.account, err).Error())
			continue
		}
		all = append(all, msgs...)
	}
	slices.SortStableFunc(all, func(a, b telegram.Message) int { return b.Date.Compare(a.Date) })
	if len(all) > q.Limit {
		all = all[:q.Limit]
	}
	out.Results = messagesOut(all, titles)
	if len(out.Results) < q.Limit {
		out.Notes = append(out.Notes, "Searching all chats looks through Telegram's latest matches only; for older messages in a chat, search that chat.")
	}
	return nil, out, nil
}

// --- whats_new / aimed_at_me ---

type newIn struct {
	Account  string `json:"account,omitempty" jsonschema:"only this account (default: all)"`
	MaxChats int    `json:"max_chats,omitempty" jsonschema:"at most this many chats (default 10, at most 30)"`
	PerChat  int    `json:"per_chat,omitempty" jsonschema:"at most this many messages per chat, newest kept (default 10, at most 50)"`
}

type newOut struct {
	Chats []ChatMessages `json:"chats"`
	// Unshown counts chats with unread messages beyond max_chats.
	Unshown int      `json:"unshown_chats,omitempty"`
	Notes   []string `json:"notes,omitempty"`
}

func (t *tools) whatsNew(ctx context.Context, req *mcp.CallToolRequest, in newIn) (*mcp.CallToolResult, newOut, error) {
	return t.unread(ctx, req, in, func(c accounts.Chat, d telegram.Dialog) bool { return d.Unread > 0 }, false)
}

func (t *tools) aimedAtMe(ctx context.Context, req *mcp.CallToolRequest, in newIn) (*mcp.CallToolResult, newOut, error) {
	return t.unread(ctx, req, in, func(c accounts.Chat, d telegram.Dialog) bool {
		switch c.Kind {
		case telegram.KindDM:
			return d.Unread > 0
		case telegram.KindGroup, telegram.KindSupergroup:
			return d.UnreadMentions > 0
		}
		return false
	}, true)
}

type pending struct {
	sc     scope
	chat   accounts.Chat
	dialog telegram.Dialog
}

func (t *tools) unread(ctx context.Context, req *mcp.CallToolRequest, in newIn, want func(accounts.Chat, telegram.Dialog) bool, mentionsOnly bool) (*mcp.CallToolResult, newOut, error) {
	scopes, notes, err := t.scopes(ctx, req, in.Account)
	if err != nil {
		return nil, newOut{}, err
	}
	out := newOut{Chats: []ChatMessages{}, Notes: notes}
	var todo []pending
	for _, sc := range scopes {
		info, err := t.dialogInfo(ctx, sc.account, true)
		if err != nil {
			out.Notes = append(out.Notes, sc.account.Label()+": "+t.explain(sc.account, err).Error())
			continue
		}
		for _, c := range sc.chats {
			if d, ok := info[c.Ref()]; ok && want(c, d) {
				todo = append(todo, pending{sc: sc, chat: c, dialog: d})
			}
		}
	}
	slices.SortStableFunc(todo, func(a, b pending) int { return b.dialog.LastActive.Compare(a.dialog.LastActive) })
	maxChats := clamp(in.MaxChats, defaultNewChats, maxNewChats)
	if len(todo) > maxChats {
		out.Unshown = len(todo) - maxChats
		todo = todo[:maxChats]
	}
	perChat := clamp(in.PerChat, defaultPerChat, maxPerChat)
	for _, p := range todo {
		var (
			msgs []telegram.Message
			err  error
		)
		unread := p.dialog.Unread
		if mentionsOnly && p.chat.Kind != telegram.KindDM {
			unread = p.dialog.UnreadMentions
			msgs, err = t.Telegram.UnreadMentions(ctx, p.sc.account.ID, p.chat, perChat)
		} else {
			msgs, err = t.Telegram.History(ctx, p.sc.account.ID, p.chat, telegram.HistoryQuery{
				Limit: perChat, AfterID: p.dialog.ReadInboxMaxID,
			})
		}
		if err != nil {
			out.Notes = append(out.Notes, p.chat.Title+": "+t.explain(p.sc.account, err).Error())
			continue
		}
		out.Chats = append(out.Chats, ChatMessages{
			Chat: chatOut(p.sc.account, p.chat, p.dialog), Messages: messagesOut(msgs, nil), More: unread > len(msgs),
		})
	}
	return nil, out, nil
}

// --- accounts and chats ---

type scope struct {
	account accounts.Account
	chats   []accounts.Chat
}

// scopes returns the accounts a call looks at, with their allowed chats.
// Accounts that need relinking are left out with a note.
func (t *tools) scopes(ctx context.Context, req *mcp.CallToolRequest, sel string) ([]scope, []string, error) {
	userID, err := t.User(ctx, req)
	if err != nil {
		return nil, nil, err
	}
	list, err := t.Accounts.List(ctx, userID)
	if err != nil {
		return nil, nil, err
	}
	if len(list) == 0 {
		return nil, nil, fmt.Errorf("no Telegram account is linked yet: link one at %s/accounts", t.PublicURL)
	}
	if sel != "" {
		a, err := pickAccount(list, sel)
		if err != nil {
			return nil, nil, err
		}
		list = []accounts.Account{a}
	}
	var (
		out   []scope
		notes []string
	)
	for _, a := range list {
		if a.Status != accounts.StatusOK {
			msg := t.relinkHint(a)
			if sel != "" {
				return nil, nil, errors.New(msg)
			}
			notes = append(notes, msg)
			continue
		}
		chats, err := t.Accounts.AllowedChats(ctx, a.ID)
		if err != nil {
			return nil, nil, err
		}
		out = append(out, scope{account: a, chats: chats})
	}
	return out, notes, nil
}

// findChat finds an allowed chat by id, @username or title. Chats that are not
// allowed are reported as not found, whether or not they exist.
func (t *tools) findChat(ctx context.Context, req *mcp.CallToolRequest, accountSel, chatSel string) (scope, accounts.Chat, error) {
	chatSel = strings.TrimSpace(chatSel)
	if chatSel == "" {
		return scope{}, accounts.Chat{}, errors.New("name a chat: its id from list_chats, its @username or its title")
	}
	scopes, notes, err := t.scopes(ctx, req, accountSel)
	if err != nil {
		return scope{}, accounts.Chat{}, err
	}
	// Default account first, so it wins when several accounts have the chat.
	slices.SortStableFunc(scopes, func(a, b scope) int {
		switch {
		case a.account.IsDefault == b.account.IsDefault:
			return 0
		case a.account.IsDefault:
			return -1
		}
		return 1
	})
	type match struct {
		sc   scope
		chat accounts.Chat
	}
	var exact, partial []match
	sel := strings.ToLower(chatSel)
	user := strings.TrimPrefix(sel, "@")
	for _, sc := range scopes {
		for _, c := range sc.chats {
			switch {
			case c.Ref() == chatSel,
				strings.HasPrefix(chatSel, "@") && strings.EqualFold(c.Username, user),
				strings.EqualFold(c.Title, chatSel):
				exact = append(exact, match{sc, c})
			case strings.Contains(strings.ToLower(c.Title), sel):
				partial = append(partial, match{sc, c})
			}
		}
	}
	if len(exact) > 0 {
		return exact[0].sc, exact[0].chat, nil
	}
	if len(partial) == 1 {
		return partial[0].sc, partial[0].chat, nil
	}
	if len(partial) > 1 {
		var names []string
		for _, m := range partial[:min(len(partial), 10)] {
			names = append(names, fmt.Sprintf("%q (%s)", m.chat.Title, m.chat.Ref()))
		}
		return scope{}, accounts.Chat{}, fmt.Errorf("%q matches several chats: %s; use the id", chatSel, strings.Join(names, ", "))
	}
	msg := fmt.Sprintf("no chat %q among the chats you may read; list_chats shows them. The user can allow more chats at %s/accounts", chatSel, t.PublicURL)
	if len(notes) > 0 {
		msg += " (" + strings.Join(notes, "; ") + ")"
	}
	return scope{}, accounts.Chat{}, errors.New(msg)
}

func pickAccount(list []accounts.Account, sel string) (accounts.Account, error) {
	sel = strings.TrimSpace(sel)
	user := strings.TrimPrefix(sel, "@")
	for _, a := range list {
		switch {
		case strconv.FormatInt(a.ID, 10) == sel,
			a.Username != "" && strings.EqualFold(a.Username, user),
			strings.EqualFold(a.DisplayName, sel),
			a.Phone != "" && strings.TrimPrefix(sel, "+") == strings.TrimPrefix(a.Phone, "+"):
			return a, nil
		}
	}
	var names []string
	for _, a := range list {
		names = append(names, fmt.Sprintf("%s (id %d)", a.Label(), a.ID))
	}
	return accounts.Account{}, fmt.Errorf("no linked account %q; the accounts are: %s", sel, strings.Join(names, ", "))
}

// dialogInfo maps chat refs to the account's chat-list entries (unread
// counts, last activity).
func (t *tools) dialogInfo(ctx context.Context, a accounts.Account, fresh bool) (map[string]telegram.Dialog, error) {
	list, err := t.Telegram.Dialogs(ctx, a.ID, fresh)
	if err != nil {
		return nil, err
	}
	m := make(map[string]telegram.Dialog, len(list))
	for _, d := range list {
		m[d.Ref()] = d
	}
	return m, nil
}

// explain turns errors into words an AI app can pass on.
func (t *tools) explain(a accounts.Account, err error) error {
	switch {
	case errors.Is(err, telegram.ErrNeedsRelink):
		return errors.New(t.relinkHint(a))
	case errors.Is(err, context.DeadlineExceeded):
		return errors.New("telegram did not answer in time; try again")
	}
	return err
}

func (t *tools) relinkHint(a accounts.Account) string {
	return fmt.Sprintf("Telegram account %s needs to be linked again at %s/accounts", a.Label(), t.PublicURL)
}

func statusText(a accounts.Account) string {
	if a.Status == accounts.StatusOK {
		return "working"
	}
	return "needs to be linked again on the web page"
}

func chatOut(a accounts.Account, c accounts.Chat, d telegram.Dialog) ChatOut {
	out := ChatOut{
		ID: c.Ref(), Title: c.Title, Username: c.Username, Kind: c.Kind, Account: a.Label(),
		Unread: d.Unread, UnreadMentions: d.UnreadMentions,
	}
	if !d.LastActive.IsZero() {
		out.LastMessage = stamp(d.LastActive)
	}
	return out
}

// messagesOut converts messages; chats, if given, names the chat of each
// message (for search results across chats).
func messagesOut(msgs []telegram.Message, chats map[string]accounts.Chat) []MessageOut {
	out := make([]MessageOut, 0, len(msgs))
	for _, m := range msgs {
		mo := MessageOut{
			ID: m.ID, Date: stamp(m.Date), From: m.From, Text: m.Text, Attachment: m.Media,
			ReplyTo: m.ReplyTo, ForwardedFrom: m.Forwarded, MentionsMe: m.Mentioned, Edited: m.Edited,
		}
		if mo.From == "" {
			mo.From = "unknown"
		}
		if c, ok := chats[m.Chat]; ok && chats != nil {
			mo.Chat, mo.ChatTitle = c.Ref(), c.Title
		}
		out = append(out, mo)
	}
	return out
}

func stamp(t time.Time) string { return t.UTC().Format("2006-01-02 15:04 UTC") }

// parseTime reads "2026-01-31", "2026-01-31 15:04" or RFC 3339, in UTC. A
// bare date used as an upper bound means the end of that day.
func parseTime(s string, endOfDay bool) (time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	if t, err := time.Parse("2006-01-02 15:04", s); err == nil {
		return t, nil
	}
	if t, err := time.Parse("2006-01-02", s); err == nil {
		if endOfDay {
			t = t.Add(24 * time.Hour)
		}
		return t, nil
	}
	return time.Time{}, fmt.Errorf("cannot read the time %q: use 2026-01-31, 2026-01-31 15:04 or RFC 3339", s)
}

func clamp(n, def, max int) int {
	switch {
	case n <= 0:
		return def
	case n > max:
		return max
	}
	return n
}
