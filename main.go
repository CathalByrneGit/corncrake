// Corncrake receives statutory returns over HTTP, checks them and stores them.
//
// Independent open-source project, MIT licence. Not affiliated with any agency.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/CathalByrneGit/corncrake-sdk/tenant"
	_ "github.com/CathalByrneGit/corncrake-sdk/tenants/all"

	"github.com/CathalByrneGit/corncrake/internal/api"
	"github.com/CathalByrneGit/corncrake/internal/auth"
	"github.com/CathalByrneGit/corncrake/internal/store"
	"github.com/CathalByrneGit/corncrake/internal/web"
)

func main() {
	level := slog.LevelInfo
	if os.Getenv("LOG_LEVEL") == "debug" {
		level = slog.LevelDebug
	}
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level})))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Getenv); err != nil {
		slog.Error("stopped", "err", err)
		os.Exit(1)
	}
}

// configure reads the settings. Anything but APP_ENV=development is treated as
// production, so a forgotten setting fails closed.
func configure(ctx context.Context, env func(string) string) (api.Config, error) {
	var c api.Config
	dev := env("APP_ENV") == "development"
	var err error
	if c.Keys, err = auth.LoadKeys(env("JWT_PUBLIC_KEY"), env("JWT_SECRET"), dev); err != nil {
		return c, err
	}
	if c.Proxies, err = web.ParseProxies(env("TRUSTED_PROXIES")); err != nil {
		return c, fmt.Errorf("TRUSTED_PROXIES: %w", err)
	}
	c.RequireHTTPS = !dev
	if v := env("MAX_BODY_MB"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return c, errors.New("MAX_BODY_MB must be a whole number, 1 or more")
		}
		c.MaxBody = int64(n) << 20
	}
	driver := env("DB_DRIVER")
	if driver == "" && dev {
		driver = "memory"
	}
	if !dev && (driver == "" || driver == "memory") {
		return c, errors.New("set DB_DRIVER to postgres or sqlserver: the memory store loses every return on restart (APP_ENV=development allows it)")
	}
	start, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if c.Store, err = store.Open(start, driver, env("DATABASE_URL")); err != nil {
		return c, err
	}
	if dev {
		slog.Warn("development mode: HTTP allowed and, unless JWT_SECRET is set, tokens signed with a public secret")
	}
	return c, nil
}

func run(ctx context.Context, env func(string) string) error {
	c, err := configure(ctx, env)
	if err != nil {
		return err
	}
	defer c.Store.Close()
	port := env("PORT")
	if port == "" {
		port = "3000"
	}
	srv := &http.Server{
		Addr: ":" + port, Handler: api.New(c),
		ReadHeaderTimeout: 10 * time.Second, ReadTimeout: time.Minute, WriteTimeout: time.Minute, IdleTimeout: 2 * time.Minute,
	}
	failed := make(chan error, 1)
	go func() { failed <- srv.ListenAndServe() }()
	slog.Info("listening", "addr", srv.Addr, "tenants", tenant.List())
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
		// Let returns that are being received finish.
		done, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		return srv.Shutdown(done)
	}
}
