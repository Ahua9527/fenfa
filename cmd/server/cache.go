package main

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/openprx/fenfa/internal/config"
	"github.com/openprx/fenfa/internal/lancache"
	"github.com/openprx/fenfa/internal/server/handlers"
)

func runCache(args []string) error {
	fs := flag.NewFlagSet("cache", flag.ExitOnError)
	origin := fs.String("origin", "", "public Fenfa HTTPS origin")
	listen := fs.String("listen", "127.0.0.1:8081", "HTTP listen address behind Caddy")
	dir := fs.String("dir", "/data/lan-cache", "dedicated cache directory")
	keep := fs.Int("keep", lancache.DefaultKeep, fmt.Sprintf("number of recent S3 releases to keep (1-%d)", lancache.MaxKeep))
	_ = fs.Parse(args)
	if *keep < 1 || *keep > lancache.MaxKeep {
		return fmt.Errorf("--keep must be between 1 and %d", lancache.MaxKeep)
	}
	if fs.NArg() != 0 || !config.IsHTTPSOrigin(*origin) {
		return fmt.Errorf("cache requires --origin with a public Fenfa HTTPS origin")
	}
	key, err := config.LANCacheKey()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(*dir, 0o700); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	wake := make(chan struct{}, 1)
	go lancache.RunSync(ctx, *dir, *origin, key, *keep)
	go lancache.RunUploads(ctx, *dir, *origin, key, wake)
	go handlers.RunLANResigns(ctx, *dir, *origin, key)
	gin.SetMode(gin.ReleaseMode)
	handler := handlers.LANPublishHandler(*dir, *origin, key, wake, lancache.Handler(*dir, *origin, key))
	server := &http.Server{Addr: *listen, Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	return server.ListenAndServe()
}
