package main

import (
	"context"
	"testing"

	"github.com/EchoPBX/echopbx-gateway/internal/ami"
	"github.com/EchoPBX/echopbx-gateway/internal/ari"
	"github.com/EchoPBX/echopbx-gateway/internal/config"
	"github.com/EchoPBX/echopbx-gateway/internal/extensions"
	"go.uber.org/zap"
)

func TestQueuesRunOnlyWithARIAndADatabase(t *testing.T) {
	// A repository that is never asked: the engine is not run to its database.
	repo := &extensions.Repository{}
	for name, tc := range map[string]struct {
		url  string
		fake bool
		repo *extensions.Repository
	}{
		"no database": {"http://127.0.0.1:1", false, nil},
		"no ARI":      {"", false, repo},
		"fake ARI":    {"http://127.0.0.1:1", true, repo},
	} {
		cfg := &config.Config{}
		cfg.ARI.URL, cfg.ARI.Fake = tc.url, tc.fake
		client, err := ari.NewClient(cfg, zap.NewNop(), nil)
		if err != nil {
			t.Fatal(err)
		}
		engine, wait := startQueues(context.Background(), cfg, client, ami.New("", "", "", zap.NewNop()), tc.repo, zap.NewNop())
		if engine != nil {
			t.Errorf("%s: the queues run", name)
		}
		wait() // nothing to wait for
	}
}
