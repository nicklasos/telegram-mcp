package telegram

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram/message/peer"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"

	"github.com/nicklasos/telegram-mcp/internal/accounts"
)

func TestClassify(t *testing.T) {
	assert.NoError(t, classify(nil))

	other := errors.New("network down")
	assert.Same(t, other, classify(other))

	for _, err := range []error{
		tgerr.New(401, "AUTH_KEY_UNREGISTERED"),
		tgerr.New(401, "SESSION_REVOKED"),
		fmt.Errorf("call: %w", tgerr.New(401, "SOMETHING_NEW")),
		fmt.Errorf("load: %w", accounts.ErrSessionUnreadable),
		errNotAuthorized,
	} {
		got := classify(err)
		assert.ErrorIs(t, got, ErrNeedsRelink, err.Error())
		var re *RelinkError
		require.ErrorAs(t, got, &re)
		assert.NotEmpty(t, re.Reason)
	}
	assert.Contains(t, reason(classify(tgerr.New(401, "SESSION_REVOKED"))), "SESSION_REVOKED")

	flood := tgerr.New(420, "FLOOD_WAIT_30")
	assert.NotErrorIs(t, classify(flood), ErrNeedsRelink)
}

func TestDialogFrom(t *testing.T) {
	ent := peer.NewEntities(
		map[int64]*tg.User{
			1: {ID: 1, AccessHash: 11, FirstName: "Dmytro", LastName: "K", Username: "dmytro"},
			2: {ID: 2, AccessHash: 22, Self: true, FirstName: "Me"},
			3: {ID: 3, AccessHash: 33, Bot: true, FirstName: "Helper", Username: "helper_bot"},
			4: {ID: 4, Deleted: true},
		},
		map[int64]*tg.Chat{
			10: {ID: 10, Title: "Old group"},
			11: {ID: 11, Title: "Migrated", Deactivated: true},
		},
		map[int64]*tg.Channel{
			20: {ID: 20, AccessHash: 2020, Title: "Team", Megagroup: true},
			21: {ID: 21, AccessHash: 2121, Title: "News", Broadcast: true, Username: "news"},
			22: {ID: 22, AccessHash: 2222, Title: "Left", Left: true},
		},
	)
	dlg := func(p tg.PeerClass, unread int) tg.DialogClass { return &tg.Dialog{Peer: p, UnreadCount: unread} }

	cases := []struct {
		dlg   tg.DialogClass
		ok    bool
		ref   string
		kind  string
		title string
		hash  int64
	}{
		{dlg(&tg.PeerUser{UserID: 1}, 3), true, "user:1", KindDM, "Dmytro K", 11},
		{dlg(&tg.PeerUser{UserID: 2}, 0), true, "user:2", KindSaved, "Saved Messages", 22},
		{dlg(&tg.PeerUser{UserID: 3}, 0), true, "user:3", KindBot, "Helper", 33},
		{dlg(&tg.PeerUser{UserID: 4}, 0), true, "user:4", KindDM, "Deleted account", 0},
		{dlg(&tg.PeerChat{ChatID: 10}, 0), true, "chat:10", KindGroup, "Old group", 0},
		{dlg(&tg.PeerChat{ChatID: 11}, 0), false, "", "", "", 0},
		{dlg(&tg.PeerChannel{ChannelID: 20}, 0), true, "channel:20", KindSupergroup, "Team", 2020},
		{dlg(&tg.PeerChannel{ChannelID: 21}, 0), true, "channel:21", KindChannel, "News", 2121},
		{dlg(&tg.PeerChannel{ChannelID: 22}, 0), false, "", "", "", 0},
		{dlg(&tg.PeerUser{UserID: 99}, 0), false, "", "", "", 0},
		{&tg.DialogFolder{}, false, "", "", "", 0},
	}
	for _, c := range cases {
		d, ok := dialogFrom(c.dlg, ent)
		require.Equal(t, c.ok, ok, c.ref)
		if !ok {
			continue
		}
		assert.Equal(t, c.ref, d.Ref())
		assert.Equal(t, c.kind, d.Kind, c.ref)
		assert.Equal(t, c.title, d.Title, c.ref)
		assert.Equal(t, c.hash, d.AccessHash, c.ref)
	}
	d, _ := dialogFrom(dlg(&tg.PeerUser{UserID: 1}, 3), ent)
	assert.Equal(t, 3, d.Unread)
	assert.Equal(t, "dmytro", d.Username)
}

type fakeInvoker struct {
	errs  []error
	calls int
}

func (f *fakeInvoker) Invoke(context.Context, bin.Encoder, bin.Decoder) error {
	f.calls++
	if len(f.errs) == 0 {
		return nil
	}
	err := f.errs[0]
	f.errs = f.errs[1:]
	return err
}

func TestRateLimitRetriesShortFloodWaitOnce(t *testing.T) {
	mw := rateLimit(rate.NewLimiter(rate.Inf, 1))

	inv := &fakeInvoker{errs: []error{tgerr.New(420, "FLOOD_WAIT_0")}}
	require.NoError(t, mw.Handle(inv)(context.Background(), nil, nil))
	assert.Equal(t, 2, inv.calls)

	inv = &fakeInvoker{errs: []error{tgerr.New(420, "FLOOD_WAIT_0"), tgerr.New(420, "FLOOD_WAIT_0")}}
	err := mw.Handle(inv)(context.Background(), nil, nil)
	_, isFlood := tgerr.AsFloodWait(err)
	assert.True(t, isFlood, "second flood wait is returned")
	assert.Equal(t, 2, inv.calls)

	inv = &fakeInvoker{errs: []error{tgerr.New(420, "FLOOD_WAIT_3600")}}
	err = mw.Handle(inv)(context.Background(), nil, nil)
	assert.Error(t, err)
	assert.Equal(t, 1, inv.calls, "long waits are not slept through")
}

func TestLoginMessage(t *testing.T) {
	assert.Contains(t, loginMessage(tgerr.New(400, "PHONE_NUMBER_INVALID")), "international format")
	assert.Contains(t, loginMessage(tgerr.New(420, "FLOOD_WAIT_120")), "2m0s")
	assert.Contains(t, loginMessage(context.DeadlineExceeded), "too long")
	assert.Equal(t, "custom", loginMessage(fmt.Errorf("x: %w", &userError{msg: "custom"})))
	assert.Contains(t, loginMessage(tgerr.New(400, "WEIRD_THING")), "WEIRD_THING")
}

func TestSubmitOnlyWhenAsked(t *testing.T) {
	l := NewLogins(context.Background(), Config{}, nil, nil, nil)
	assert.ErrorIs(t, l.Submit(1, "12345"), ErrNotWaiting)

	a := &attempt{state: LoginState{Step: StepQR}, input: make(chan string, 1), cancel: func() {}, done: make(chan struct{})}
	close(a.done)
	l.attempts[1] = a
	assert.ErrorIs(t, l.Submit(1, "12345"), ErrNotWaiting, "QR step takes no input")

	a.state.Step = StepCode
	require.NoError(t, l.Submit(1, "12345"))
	st, ok := l.State(1)
	require.True(t, ok)
	assert.Equal(t, StepWorking, st.Step)
	assert.ErrorIs(t, l.Submit(1, "again"), ErrNotWaiting, "busy until the login asks again")

	v, err := a.wait(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "12345", v)

	l.Cancel(1)
	_, ok = l.State(1)
	assert.False(t, ok)
	assert.ErrorIs(t, l.Submit(2, "x"), ErrNotWaiting, "other users have no login")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	_, err = a.wait(ctx)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
}
