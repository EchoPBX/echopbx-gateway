package main

import (
	"context"
	"time"

	"github.com/EchoPBX/echopbx-gateway/internal/ami"
	"github.com/EchoPBX/echopbx-gateway/internal/ari"
	"github.com/EchoPBX/echopbx-gateway/internal/config"
	"github.com/EchoPBX/echopbx-gateway/internal/extensions"
	"github.com/EchoPBX/echopbx-gateway/internal/queue"
	"github.com/EchoPBX/echopbx-gateway/internal/queueasterisk"
	"github.com/EchoPBX/echopbx-gateway/internal/queueroutes"
	"go.uber.org/zap"
)

// startQueues runs the queue engine if there is an Asterisk to work on and a
// database to keep the turns in, and returns nil otherwise. It must be called
// before ariClient.Run. wait returns once the engine has stopped, which it does
// when ctx ends.
func startQueues(ctx context.Context, cfg *config.Config, ariClient *ari.Client, amiClient *ami.Client, repo *extensions.Repository, log *zap.Logger) (engine *queue.Engine, wait func()) {
	if repo == nil || cfg.ARI.URL == "" || cfg.ARI.Fake {
		log.Info("queues are off: they need Asterisk ARI and the database")
		return nil, func() {}
	}
	if cfg.AMI.Address == "" {
		log.Warn("AMI is not configured: a queue member who answers while the caller is in an event branch is hung up")
	}
	adapter := queueasterisk.New(ariClient, amiClient)
	engine = queue.NewEngine(adapter, repo, queueroutes.New(repo), time.Now)
	engine.SetLogger(log)
	adapter.Listen(engine.Post)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		engine.Run(ctx)
	}()
	return engine, func() { <-stopped }
}
