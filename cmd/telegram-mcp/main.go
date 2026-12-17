// Command telegram-mcp is an MCP server that reads the Telegram chats you
// choose, for several users and several Telegram accounts each.
//
// Usage:
//
//	telegram-mcp serve                 run the HTTP server (web pages, OAuth, MCP)
//	telegram-mcp mcp --user NAME       serve the MCP tools on stdin/stdout for one user
//	telegram-mcp health                check a running HTTP server
//	telegram-mcp user create NAME [--admin]  create a user (asks for a password)
//	telegram-mcp user promote NAME     make a user an admin
//	telegram-mcp user demote NAME      take admin rights away
//	telegram-mcp user passwd NAME      change a user's password
//	telegram-mcp user delete NAME      delete a user and log out their Telegram accounts
//	telegram-mcp user list             list users
package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/term"

	"github.com/nicklasos/telegram-mcp/config"
	"github.com/nicklasos/telegram-mcp/internal/accounts"
	"github.com/nicklasos/telegram-mcp/internal/db"
	"github.com/nicklasos/telegram-mcp/internal/httpserver"
	"github.com/nicklasos/telegram-mcp/internal/logger"
	"github.com/nicklasos/telegram-mcp/internal/oauth"
	"github.com/nicklasos/telegram-mcp/internal/secret"
	"github.com/nicklasos/telegram-mcp/internal/telegram"
	"github.com/nicklasos/telegram-mcp/internal/tools"
	"github.com/nicklasos/telegram-mcp/internal/users"
	"github.com/nicklasos/telegram-mcp/internal/web"
)

const usage = `telegram-mcp ` + config.AppVersion + `

Commands:
  serve               Run the HTTP server (HOST, PORT): web pages, OAuth and
                      the MCP endpoint at PUBLIC_URL/mcp
  mcp --user NAME     Serve the MCP tools over stdin/stdout for one user,
                      for local MCP clients on the server itself
  health              Check that the HTTP server on PORT is healthy
  user create NAME [--admin]
                      Create a user; asks for the password. Admins manage
                      users on the web page (/admin/users).
  user promote NAME   Make a user an admin
  user demote NAME    Take admin rights away (not from the last admin)
  user passwd NAME    Change a user's password (logs out their browsers)
  user delete NAME    Delete a user, logging out their Telegram accounts
  user list           List users

Passwords are read from the terminal, or from stdin when it is not a terminal
(one line), e.g. for scripts: echo "$PW" | telegram-mcp user create nick
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var err error
	switch os.Args[1] {
	case "serve":
		err = runServe(ctx)
	case "mcp":
		err = runStdio(ctx, os.Args[2:])
	case "health":
		err = runHealth(ctx)
	case "user":
		err = runUser(ctx, os.Args[2:])
	case "version", "--version":
		fmt.Println(config.AppVersion)
	case "-h", "--help", "help":
		fmt.Fprint(os.Stderr, usage)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", os.Args[1], usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

// app holds what the commands share.
type app struct {
	cfg      *config.Config
	log      *slog.Logger
	conn     *sql.DB
	users    *users.Service
	accounts *accounts.Service // nil without ENCRYPTION_KEY
}

func newApp(ctx context.Context, needTelegram bool) (*app, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	if needTelegram {
		if err := cfg.RequireTelegram(); err != nil {
			return nil, err
		}
	}
	conn, err := db.Open(ctx, cfg.DatabasePath)
	if err != nil {
		return nil, err
	}
	a := &app{cfg: cfg, log: logger.New(cfg.LogLevel, cfg.LogFormat), conn: conn, users: users.NewService(conn)}
	if len(cfg.EncryptionKey) > 0 {
		box, err := secret.NewBox(cfg.EncryptionKey)
		if err != nil {
			return nil, err
		}
		a.accounts = accounts.NewService(conn, box)
	}
	return a, nil
}

func (a *app) telegramConfig() telegram.Config {
	return telegram.Config{
		AppID: a.cfg.TelegramAppID, APIHash: a.cfg.TelegramAPIHash, AppVersion: config.AppVersion,
		RPS: a.cfg.TelegramRPS, Burst: a.cfg.TelegramBurst,
	}
}

func runServe(ctx context.Context) error {
	a, err := newApp(ctx, true)
	if err != nil {
		return err
	}
	defer func() { _ = a.conn.Close() }()

	pool := telegram.NewPool(ctx, a.telegramConfig(), a.accounts, a.log)
	go pool.Run(ctx)
	logins := telegram.NewLogins(ctx, a.telegramConfig(), a.accounts.Link, pool.Forget, a.log)

	// With no users yet, open the first-run setup page behind a one-time
	// token, so whoever finds the URL first cannot take the server.
	var setupToken string
	has, err := a.users.HasUsers(ctx)
	if err != nil {
		return err
	}
	if !has {
		buf := make([]byte, 24)
		if _, err := rand.Read(buf); err != nil {
			return err
		}
		setupToken = base64.RawURLEncoding.EncodeToString(buf)
		a.log.Warn("no users yet: create the admin at the setup link, or run `telegram-mcp user create NAME --admin`",
			"setup_url", web.SetupURL(a.cfg.PublicURL, setupToken))
	}

	oauthSvc := oauth.NewService(a.conn)
	go oauthSvc.RunCleanup(ctx, func(err error) { a.log.Error("oauth cleanup", "error", err) })
	oauthServer := oauth.NewServer(oauthSvc, a.cfg.PublicURL, web.ClientIP(a.cfg.TrustProxy), a.log)

	pages := web.New(web.Deps{
		Users: a.users, Accounts: a.accounts, Logins: logins, Telegram: pool, Log: a.log,
		PublicURL: a.cfg.PublicURL, TrustProxy: a.cfg.TrustProxy, SetupToken: setupToken,
		OAuth: oauthServer, Connections: oauthSvc,
	})

	mcpServer := tools.New(tools.Deps{
		Telegram: pool, Accounts: a.accounts, PublicURL: a.cfg.PublicURL, Log: a.log,
		User: func(_ context.Context, req *mcp.CallToolRequest) (int64, error) {
			if req.Extra != nil {
				if id, ok := oauth.UserID(req.Extra.TokenInfo); ok {
					return id, nil
				}
			}
			return 0, errors.New("not signed in")
		},
	})
	mcpHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return mcpServer },
		&mcp.StreamableHTTPOptions{
			// Each request carries its own access token; no sessions to keep.
			Stateless: true,
			// nginx connects from 127.0.0.1 with the public Host header; every
			// request needs a valid token anyway, which DNS rebinding can't get.
			DisableLocalhostProtection: true,
			Logger:                     a.log,
		})

	addr := net.JoinHostPort(a.cfg.Host, a.cfg.Port)
	a.log.Info("web pages", "url", a.cfg.PublicURL, "mcp", oauthServer.Resource())
	err = httpserver.Run(ctx, addr, httpserver.New(a.conn, pages, oauthServer, mcpHandler, a.log), a.log)
	pool.StopAll()
	return err
}

// runStdio serves the MCP tools for one user on stdin/stdout. Logs go to
// stderr, so they never mix with the protocol.
func runStdio(ctx context.Context, args []string) error {
	var name string
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--user" && i+1 < len(args):
			name = args[i+1]
			i++
		case strings.HasPrefix(args[i], "--user="):
			name = strings.TrimPrefix(args[i], "--user=")
		default:
			return fmt.Errorf("unknown argument %q; usage: telegram-mcp mcp --user NAME", args[i])
		}
	}
	if name == "" {
		return errors.New("usage: telegram-mcp mcp --user NAME")
	}
	a, err := newApp(ctx, true)
	if err != nil {
		return err
	}
	defer func() { _ = a.conn.Close() }()
	u, err := a.users.Get(ctx, name)
	if err != nil {
		return fmt.Errorf("user %s: %w", name, err)
	}
	pool := telegram.NewPool(ctx, a.telegramConfig(), a.accounts, a.log)
	defer pool.StopAll()
	server := tools.New(tools.Deps{
		Telegram: pool, Accounts: a.accounts, PublicURL: a.cfg.PublicURL, Log: a.log,
		User: func(context.Context, *mcp.CallToolRequest) (int64, error) { return u.ID, nil },
	})
	return server.Run(ctx, &mcp.StdioTransport{})
}

func runHealth(ctx context.Context) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	url := "http://" + net.JoinHostPort("127.0.0.1", cfg.Port) + "/healthz"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unhealthy: %s", resp.Status)
	}
	return nil
}

func runUser(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New("usage: telegram-mcp user create|promote|demote|passwd|delete NAME, or user list")
	}
	cmd, rest := args[0], args[1:]
	admin := false
	if cmd == "create" {
		rest = slices.DeleteFunc(slices.Clone(rest), func(a string) bool {
			if a == "--admin" || a == "-admin" {
				admin = true
				return true
			}
			return false
		})
	}
	if cmd != "list" && len(rest) != 1 {
		if cmd == "create" {
			return errors.New("usage: telegram-mcp user create NAME [--admin]")
		}
		return fmt.Errorf("usage: telegram-mcp user %s NAME", cmd)
	}
	a, err := newApp(ctx, false)
	if err != nil {
		return err
	}
	defer func() { _ = a.conn.Close() }()

	switch cmd {
	case "create":
		if err := users.ValidateUsername(strings.ToLower(rest[0])); err != nil {
			return err
		}
		pw, err := readNewPassword()
		if err != nil {
			return err
		}
		u, err := a.users.Create(ctx, rest[0], pw, admin)
		if err != nil {
			return err
		}
		role := "user"
		if u.IsAdmin {
			role = "admin"
		}
		fmt.Printf("Created %s %s. They can log in at %s/login\n", role, u.Username, a.cfg.PublicURL)
	case "promote", "demote":
		if err := a.users.SetAdmin(ctx, rest[0], cmd == "promote"); err != nil {
			return err
		}
		if cmd == "promote" {
			fmt.Printf("%s is now an admin.\n", strings.ToLower(rest[0]))
		} else {
			fmt.Printf("%s is no longer an admin.\n", strings.ToLower(rest[0]))
		}
	case "passwd":
		if _, err := a.users.Get(ctx, rest[0]); err != nil {
			return err
		}
		pw, err := readNewPassword()
		if err != nil {
			return err
		}
		if err := a.users.SetPassword(ctx, rest[0], pw); err != nil {
			return err
		}
		fmt.Printf("Changed the password of %s and logged out their browsers.\n", strings.ToLower(rest[0]))
	case "delete":
		return a.deleteUser(ctx, rest[0])
	case "list":
		list, err := a.users.List(ctx)
		if err != nil {
			return err
		}
		if len(list) == 0 {
			fmt.Println("No users yet. Create the admin with: telegram-mcp user create NAME --admin")
		}
		for _, u := range list {
			role := "user"
			if u.IsAdmin {
				role = "admin"
			}
			fmt.Printf("%s\t%s\tcreated %s\n", u.Username, role, u.CreatedAt.Format("2006-01-02"))
		}
	default:
		return fmt.Errorf("unknown user command %q", cmd)
	}
	return nil
}

// deleteUser logs out the user's Telegram sessions (when it can) and deletes
// the user with everything they linked.
func (a *app) deleteUser(ctx context.Context, name string) error {
	u, err := a.users.Get(ctx, name)
	if err != nil {
		return err
	}
	if err := a.users.CheckDelete(ctx, name); err != nil {
		return err
	}
	if a.accounts != nil {
		list, err := a.accounts.List(ctx, u.ID)
		if err != nil {
			return err
		}
		if len(list) > 0 && a.cfg.RequireTelegram() == nil {
			pool := telegram.NewPool(ctx, a.telegramConfig(), a.accounts, a.log)
			for _, acct := range list {
				lctx, cancel := context.WithTimeout(ctx, 20*time.Second)
				if err := pool.Logout(lctx, acct.ID); err != nil {
					fmt.Fprintf(os.Stderr, "Could not log out %s in Telegram (%v); remove “telegram-mcp” in its Settings → Devices.\n", acct.Label(), err)
				} else {
					fmt.Printf("Logged out %s in Telegram.\n", acct.Label())
				}
				cancel()
			}
			pool.StopAll()
		} else if len(list) > 0 {
			fmt.Fprintln(os.Stderr, "Telegram settings are missing, so linked accounts stay logged in; remove “telegram-mcp” in Telegram → Settings → Devices.")
		}
	}
	if err := a.users.Delete(ctx, name); err != nil {
		return err
	}
	fmt.Printf("Deleted user %s.\n", u.Username)
	return nil
}

// readNewPassword asks twice on a terminal, or reads one line from stdin.
func readNewPassword() (string, error) {
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return "", err
		}
		pw := strings.TrimRight(line, "\r\n")
		return pw, users.ValidatePassword(pw)
	}
	fmt.Fprint(os.Stderr, "Password: ")
	first, err := term.ReadPassword(fd)
	fmt.Fprintln(os.Stderr)
	if err != nil {
		return "", err
	}
	if err := users.ValidatePassword(string(first)); err != nil {
		return "", err
	}
	fmt.Fprint(os.Stderr, "Repeat password: ")
	second, err := term.ReadPassword(fd)
	fmt.Fprintln(os.Stderr)
	if err != nil {
		return "", err
	}
	if string(first) != string(second) {
		return "", errors.New("the passwords do not match")
	}
	return string(first), nil
}
