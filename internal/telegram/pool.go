package telegram

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"

	"github.com/nicklasos/telegram-mcp/internal/accounts"
)

// errNotAuthorized means the stored session is not logged in.
var errNotAuthorized = errors.New("session is not logged in")

// Store gives the pool each account's session and records broken accounts.
type Store interface {
	Storage(accountID int64) *accounts.SessionStorage
	SetStatus(ctx context.Context, accountID int64, status, reason string) error
}

// Pool keeps one connected client per linked account, started on first use
// and stopped after it has been idle for a while.
type Pool struct {
	cfg   Config
	store Store
	log   *slog.Logger
	idle  time.Duration

	base context.Context

	mu      sync.Mutex
	clients map[int64]*running

	dialogs dialogCache
}

type running struct {
	client   *telegram.Client
	cancel   context.CancelFunc
	ready    chan struct{}
	done     chan struct{}
	err      error // set before done is closed
	lastUsed atomic.Int64
}

// NewPool returns a pool. Clients live until ctx ends or they go idle.
func NewPool(ctx context.Context, cfg Config, store Store, log *slog.Logger) *Pool {
	return &Pool{cfg: cfg, store: store, log: log, idle: 10 * time.Minute, base: ctx, clients: map[int64]*running{}}
}

// Run stops idle clients until ctx ends, then stops all of them.
func (p *Pool) Run(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			p.StopAll()
			return
		case <-t.C:
			p.stopIdle()
		}
	}
}

// Do runs fn with a connected client for the account. A session that no
// longer works is recorded as needing a relink and returns ErrNeedsRelink.
func (p *Pool) Do(ctx context.Context, accountID int64, fn func(ctx context.Context, api *tg.Client) error) error {
	r, err := p.get(ctx, accountID)
	if err != nil {
		return p.fail(accountID, err)
	}
	r.lastUsed.Store(time.Now().UnixNano())
	if err := classify(fn(ctx, r.client.API())); err != nil {
		return p.fail(accountID, err)
	}
	return nil
}

// Logout ends the server's Telegram session for the account, so it leaves
// the user's device list, and stops its client. Best effort.
func (p *Pool) Logout(ctx context.Context, accountID int64) error {
	err := p.Do(ctx, accountID, func(ctx context.Context, api *tg.Client) error {
		_, err := api.AuthLogOut(ctx)
		return err
	})
	p.Stop(accountID)
	if errors.Is(err, ErrNeedsRelink) {
		return nil // already logged out
	}
	return err
}

// Stop disconnects the account's client, if running.
func (p *Pool) Stop(accountID int64) {
	p.mu.Lock()
	r := p.clients[accountID]
	delete(p.clients, accountID)
	p.mu.Unlock()
	if r != nil {
		r.cancel()
		<-r.done
	}
}

// StopAll disconnects every client.
func (p *Pool) StopAll() {
	p.mu.Lock()
	all := p.clients
	p.clients = map[int64]*running{}
	p.mu.Unlock()
	for _, r := range all {
		r.cancel()
	}
	for _, r := range all {
		<-r.done
	}
}

func (p *Pool) stopIdle() {
	cutoff := time.Now().Add(-p.idle).UnixNano()
	p.mu.Lock()
	var idle []*running
	for id, r := range p.clients {
		if r.lastUsed.Load() < cutoff {
			idle = append(idle, r)
			delete(p.clients, id)
		}
	}
	p.mu.Unlock()
	for _, r := range idle {
		r.cancel()
		<-r.done
	}
}

func (p *Pool) get(ctx context.Context, accountID int64) (*running, error) {
	p.mu.Lock()
	r := p.clients[accountID]
	if r != nil {
		select {
		case <-r.done:
			r = nil // stopped (e.g. network error): start again
		default:
		}
	}
	if r == nil {
		r = p.start(accountID)
		p.clients[accountID] = r
	}
	p.mu.Unlock()

	select {
	case <-r.ready:
		return r, nil
	case <-r.done:
		return nil, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (p *Pool) start(accountID int64) *running {
	runCtx, cancel := context.WithCancel(p.base)
	r := &running{cancel: cancel, ready: make(chan struct{}), done: make(chan struct{})}
	r.lastUsed.Store(time.Now().UnixNano())
	r.client = telegram.NewClient(p.cfg.AppID, p.cfg.APIHash, p.cfg.options(p.store.Storage(accountID), nil))

	go func() {
		defer close(r.done)
		err := r.client.Run(runCtx, func(ctx context.Context) error {
			status, err := r.client.Auth().Status(ctx)
			if err != nil {
				return err
			}
			if !status.Authorized {
				return errNotAuthorized
			}
			close(r.ready)
			<-ctx.Done()
			return nil
		})
		switch {
		case runCtx.Err() != nil:
			r.err = errors.New("telegram client stopped")
		case err != nil:
			r.err = classify(err)
		default:
			r.err = errors.New("telegram client stopped")
		}
		if err != nil && runCtx.Err() == nil {
			p.log.Warn("telegram client stopped", "account_id", accountID, "reason", reason(r.err))
		}
	}()
	return r
}

// fail records a session that no longer works and passes err on.
func (p *Pool) fail(accountID int64, err error) error {
	if errors.Is(err, ErrNeedsRelink) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if serr := p.store.SetStatus(ctx, accountID, accounts.StatusNeedsRelink, reason(err)); serr != nil {
			p.log.Error("save account status", "account_id", accountID, "error", serr)
		}
		go p.Stop(accountID)
	}
	return err
}
