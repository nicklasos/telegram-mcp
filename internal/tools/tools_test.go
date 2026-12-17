package tools

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nicklasos/telegram-mcp/internal/accounts"
	"github.com/nicklasos/telegram-mcp/internal/telegram"
)

var (
	anna     = accounts.Chat{PeerType: accounts.PeerUser, PeerID: 1, Kind: telegram.KindDM, Title: "Anna", Username: "anna"}
	news     = accounts.Chat{PeerType: accounts.PeerChannel, PeerID: 5, Kind: telegram.KindChannel, Title: "News"}
	team     = accounts.Chat{PeerType: accounts.PeerChat, PeerID: 7, Kind: telegram.KindGroup, Title: "Team chat"}
	teamDev  = accounts.Chat{PeerType: accounts.PeerChannel, PeerID: 8, Kind: telegram.KindSupergroup, Title: "Team dev"}
	secret   = accounts.Chat{PeerType: accounts.PeerChannel, PeerID: 99, Kind: telegram.KindSupergroup, Title: "Secret plans", Username: "secret"}
	t0       = time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	mainAcct = accounts.Account{ID: 10, Username: "nick", DisplayName: "Nick", IsDefault: true, Status: accounts.StatusOK}
	oldAcct  = accounts.Account{ID: 20, DisplayName: "Old", Status: accounts.StatusNeedsRelink}
)

type fakeAccounts struct{}

func (fakeAccounts) List(_ context.Context, userID int64) ([]accounts.Account, error) {
	if userID != 1 {
		return nil, nil
	}
	return []accounts.Account{mainAcct, oldAcct}, nil
}

func (fakeAccounts) AllowedChats(_ context.Context, accountID int64) ([]accounts.Chat, error) {
	if accountID == mainAcct.ID {
		return []accounts.Chat{anna, news, team, teamDev}, nil // not secret
	}
	return nil, nil
}

type call struct {
	method string
	chat   string
	query  telegram.HistoryQuery
}

type fakeTelegram struct {
	mu    sync.Mutex
	calls []call
}

func (f *fakeTelegram) record(c call) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, c)
}

func (f *fakeTelegram) Dialogs(context.Context, int64, bool) ([]telegram.Dialog, error) {
	return []telegram.Dialog{
		{Chat: anna, Unread: 2, ReadInboxMaxID: 40, LastActive: t0},
		{Chat: news, Unread: 5, ReadInboxMaxID: 300, LastActive: t0.Add(-time.Hour)},
		{Chat: team, Unread: 9, UnreadMentions: 1, ReadInboxMaxID: 70, LastActive: t0.Add(-2 * time.Hour)},
		{Chat: teamDev, LastActive: t0.Add(-3 * time.Hour)},
		{Chat: secret, Unread: 50, UnreadMentions: 3, LastActive: t0.Add(time.Hour)},
	}, nil
}

func msg(chat accounts.Chat, id int, text string) telegram.Message {
	return telegram.Message{ID: id, Chat: chat.Ref(), Date: t0.Add(time.Duration(id) * time.Minute), From: "Anna", Text: text}
}

func (f *fakeTelegram) History(_ context.Context, _ int64, chat accounts.Chat, q telegram.HistoryQuery) ([]telegram.Message, error) {
	f.record(call{method: "history", chat: chat.Ref(), query: q})
	return []telegram.Message{msg(chat, 41, "hi"), msg(chat, 42, "are you there?")}, nil
}

func (f *fakeTelegram) Search(_ context.Context, _ int64, chat accounts.Chat, _ telegram.SearchQuery) ([]telegram.Message, error) {
	f.record(call{method: "search", chat: chat.Ref()})
	return []telegram.Message{msg(chat, 7, "budget")}, nil
}

func (f *fakeTelegram) SearchAll(_ context.Context, _ int64, _ telegram.SearchQuery, _ int, keep func(telegram.Message) bool) ([]telegram.Message, error) {
	f.record(call{method: "search_all"})
	var out []telegram.Message
	for _, m := range []telegram.Message{msg(secret, 9, "budget secret"), msg(news, 8, "budget news"), msg(anna, 3, "budget anna")} {
		if keep(m) {
			out = append(out, m)
		}
	}
	return out, nil
}

func (f *fakeTelegram) UnreadMentions(_ context.Context, _ int64, chat accounts.Chat, _ int) ([]telegram.Message, error) {
	f.record(call{method: "mentions", chat: chat.Ref()})
	return []telegram.Message{msg(chat, 71, "@nick look")}, nil
}

func connect(t *testing.T) (*mcp.ClientSession, *fakeTelegram) {
	t.Helper()
	ctx := context.Background()
	tg := &fakeTelegram{}
	srv := New(Deps{
		Telegram: tg, Accounts: fakeAccounts{}, PublicURL: "https://tg.example.com",
		Log:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		User: func(context.Context, *mcp.CallToolRequest) (int64, error) { return 1, nil },
	})
	st, ct := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(ctx, st, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, ct, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = cs.Close() })
	return cs, tg
}

// callTool calls a tool and decodes its result into out; it returns the
// error text for failed calls.
func callTool(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any, out any) string {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	require.NoError(t, err)
	require.NotEmpty(t, res.Content)
	text := res.Content[0].(*mcp.TextContent).Text
	if res.IsError {
		return text
	}
	require.NoError(t, json.Unmarshal([]byte(text), out), text)
	return ""
}

func TestToolsAreReadOnly(t *testing.T) {
	cs, _ := connect(t)
	res, err := cs.ListTools(context.Background(), nil)
	require.NoError(t, err)
	var names []string
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
		assert.True(t, tool.Annotations.ReadOnlyHint, tool.Name)
	}
	assert.ElementsMatch(t, []string{"list_accounts", "list_chats", "read_messages", "search_messages", "whats_new", "aimed_at_me"}, names)
}

func TestListAccounts(t *testing.T) {
	cs, _ := connect(t)
	var out accountsOut
	require.Empty(t, callTool(t, cs, "list_accounts", nil, &out))
	require.Len(t, out.Accounts, 2)
	assert.Equal(t, 4, out.Accounts[0].ChatsAllowed)
	assert.Equal(t, "working", out.Accounts[0].Status)
	assert.Contains(t, out.Accounts[1].Status, "linked again")
}

func TestListChatsShowsOnlyAllowed(t *testing.T) {
	cs, _ := connect(t)
	var out chatsOut
	require.Empty(t, callTool(t, cs, "list_chats", nil, &out))
	var titles []string
	for _, c := range out.Chats {
		titles = append(titles, c.Title)
	}
	assert.Equal(t, []string{"Anna", "News", "Team chat", "Team dev"}, titles, "newest first, Secret hidden")
	assert.Equal(t, 2, out.Chats[0].Unread)
	assert.Equal(t, "user:1", out.Chats[0].ID)
	require.Len(t, out.Notes, 1)
	assert.Contains(t, out.Notes[0], "Old")
	assert.Contains(t, out.Notes[0], "https://tg.example.com/accounts")

	require.Empty(t, callTool(t, cs, "list_chats", map[string]any{"query": "team", "kind": "group"}, &out))
	require.Len(t, out.Chats, 1)
	assert.Equal(t, "Team chat", out.Chats[0].Title)

	require.Empty(t, callTool(t, cs, "list_chats", map[string]any{"query": "secret"}, &out))
	assert.Empty(t, out.Chats)
}

func TestReadMessages(t *testing.T) {
	cs, tg := connect(t)
	for _, sel := range []string{"user:1", "@anna", "anna", "ANNA"} {
		var out readOut
		require.Empty(t, callTool(t, cs, "read_messages", map[string]any{"chat": sel, "limit": 2}, &out), sel)
		assert.Equal(t, "Anna", out.Chat.Title)
		require.Len(t, out.Messages, 2)
		assert.Equal(t, "are you there?", out.Messages[1].Text)
		assert.Equal(t, "2026-12-17 10:41 UTC", out.Messages[0].Date)
		assert.Equal(t, 41, out.NextBeforeID, "a full page offers the next one")
	}
	last := tg.calls[len(tg.calls)-1]
	assert.Equal(t, telegram.HistoryQuery{Limit: 2}, last.query)

	var out readOut
	require.Empty(t, callTool(t, cs, "read_messages", map[string]any{"chat": "news", "before_id": 300, "until": "2026-12-01"}, &out))
	last = tg.calls[len(tg.calls)-1]
	assert.Equal(t, 300, last.query.BeforeID)
	assert.Equal(t, time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC), last.query.Until, "a date as upper bound means its end")
}

func TestReadMessagesRefusesOtherChats(t *testing.T) {
	cs, tg := connect(t)
	for _, sel := range []string{"channel:99", "@secret", "Secret plans", "secret"} {
		var out readOut
		msg := callTool(t, cs, "read_messages", map[string]any{"chat": sel}, &out)
		assert.Contains(t, msg, "among the chats you may read", sel)
	}
	assert.Empty(t, tg.calls, "Telegram is never asked about a chat that is not allowed")

	var out readOut
	msg := callTool(t, cs, "read_messages", map[string]any{"chat": "team"}, &out)
	assert.Contains(t, msg, "matches several chats")
	assert.Contains(t, msg, "chat:7")

	msg = callTool(t, cs, "read_messages", map[string]any{"chat": "anna", "account": "Old"}, &out)
	assert.Contains(t, msg, "needs to be linked again")
	msg = callTool(t, cs, "read_messages", map[string]any{"chat": "anna", "account": "nobody"}, &out)
	assert.Contains(t, msg, "no linked account")
	msg = callTool(t, cs, "read_messages", map[string]any{"chat": "anna", "until": "yesterday"}, &out)
	assert.Contains(t, msg, "cannot read the time")
}

func TestSearchKeepsToAllowedChats(t *testing.T) {
	cs, _ := connect(t)
	var out searchOut
	require.Empty(t, callTool(t, cs, "search_messages", map[string]any{"query": "budget"}, &out))
	require.Len(t, out.Results, 2)
	assert.Equal(t, "budget news", out.Results[0].Text, "newest first")
	assert.Equal(t, "News", out.Results[0].ChatTitle)
	assert.Equal(t, "budget anna", out.Results[1].Text)
	for _, r := range out.Results {
		assert.NotContains(t, r.Text, "secret")
	}

	require.Empty(t, callTool(t, cs, "search_messages", map[string]any{"query": "budget", "chat": "news"}, &out))
	require.Len(t, out.Results, 1)
	assert.Equal(t, "channel:5", out.Results[0].Chat)

	msg := callTool(t, cs, "search_messages", map[string]any{"query": "budget", "chat": "@secret"}, &out)
	assert.Contains(t, msg, "among the chats you may read")
	msg = callTool(t, cs, "search_messages", map[string]any{"query": "  "}, &out)
	assert.Contains(t, msg, "empty")
}

func TestWhatsNew(t *testing.T) {
	cs, tg := connect(t)
	var out newOut
	require.Empty(t, callTool(t, cs, "whats_new", map[string]any{"max_chats": 2, "per_chat": 5}, &out))
	require.Len(t, out.Chats, 2)
	assert.Equal(t, "Anna", out.Chats[0].Chat.Title)
	assert.Equal(t, "News", out.Chats[1].Chat.Title)
	assert.True(t, out.Chats[1].More, "5 unread, 2 shown")
	assert.Equal(t, 1, out.Unshown, "Team chat did not fit; Secret is never counted")
	assert.Equal(t, telegram.HistoryQuery{Limit: 5, AfterID: 40}, tg.calls[0].query, "only messages after the last read one")
	for _, c := range tg.calls {
		assert.NotEqual(t, secret.Ref(), c.chat)
	}
}

func TestAimedAtMe(t *testing.T) {
	cs, tg := connect(t)
	var out newOut
	require.Empty(t, callTool(t, cs, "aimed_at_me", nil, &out))
	require.Len(t, out.Chats, 2)
	assert.Equal(t, "Anna", out.Chats[0].Chat.Title) // unread DM
	assert.Equal(t, "Team chat", out.Chats[1].Chat.Title)
	assert.Equal(t, "@nick look", out.Chats[1].Messages[0].Text)
	var methods []string
	for _, c := range tg.calls {
		methods = append(methods, c.method+" "+c.chat)
	}
	assert.Equal(t, []string{"history user:1", "mentions chat:7"}, methods, "channels and the hidden chat are left out")
}

func TestParseTime(t *testing.T) {
	cases := map[string]time.Time{
		"2026-01-31":                time.Date(2026, 1, 31, 0, 0, 0, 0, time.UTC),
		"2026-01-31 15:04":          time.Date(2026, 1, 31, 15, 4, 0, 0, time.UTC),
		"2026-01-31T15:04:05+02:00": time.Date(2026, 1, 31, 13, 4, 5, 0, time.UTC),
	}
	for in, want := range cases {
		got, err := parseTime(in, false)
		require.NoError(t, err, in)
		assert.True(t, want.Equal(got), "%s: %s", in, got)
	}
	got, err := parseTime("", true)
	require.NoError(t, err)
	assert.True(t, got.IsZero())
	_, err = parseTime("31.01.2026", false)
	assert.True(t, err != nil && strings.Contains(err.Error(), "2026-01-31"))
}
