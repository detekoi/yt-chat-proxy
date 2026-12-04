package main

import (
	"context"
	"log/slog"
	"net/http"
	"os"

	"github.com/detekoi/yt-chat-proxy/internal/altstream"
	"github.com/detekoi/yt-chat-proxy/internal/hub"
	"github.com/detekoi/yt-chat-proxy/internal/server"
	"github.com/detekoi/yt-chat-proxy/internal/youtube"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(logger)

	var h *hub.Hub
	var pm *youtube.PollerManager

	h = hub.New(
		func(target string) {
			if pm != nil {
				pm.StartPoller(target)
			}
		},
		func(target string) {
			if pm != nil {
				pm.StopPoller(target)
			}
		},
	)

	pm = youtube.NewPollerManager(h)

	srv := server.New(h)
	srv.SetPollerStatusFunc(func() any { return pm.Snapshot() })
	srv.SetStreamingFunc(func(target string) bool { return pm.IsPolling(hub.NormalizeTarget(target)) })

	setupAltStream(srv)

	port := os.Getenv("PORT")
	if port == "" {
		port = "8092"
	}

	slog.Info("yt-chat-proxy starting", "port", port)
	if err := http.ListenAndServe(":"+port, srv); err != nil {
		slog.Error("server failed", "err", err)
		os.Exit(1)
	}
}

// setupAltStream starts AltStream ingest when both secrets are set. Any
// failure only disables AltStream; the YouTube path keeps running.
func setupAltStream(srv *server.Server) {
	cfg := altstream.ConfigFromEnv(os.Getenv)
	if !cfg.Enabled() {
		slog.Info("altstream ingest disabled", "reason", "ALTSTREAM_ADMIN_SECRET or ALTSTREAM_WEBHOOK_SECRET not set")
		srv.SetAltStream(nil, altstream.DisabledStatus)
		return
	}
	svc, err := altstream.NewService(cfg, altstream.Options{})
	if err != nil {
		slog.Error("altstream ingest disabled: startup failed", "err", err)
		srv.SetAltStream(nil, altstream.DisabledStatus)
		return
	}
	svc.Start(context.Background())
	srv.SetAltStream(svc.AdminHandler(), func() any { return svc.Status() })
}
