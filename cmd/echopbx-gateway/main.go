package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/EchoPBX/echopbx-gateway/internal/ami"
	"github.com/EchoPBX/echopbx-gateway/internal/ari"
	"github.com/EchoPBX/echopbx-gateway/internal/asteriskrealtime"
	"github.com/EchoPBX/echopbx-gateway/internal/config"
	"github.com/EchoPBX/echopbx-gateway/internal/databaseprobe"
	"github.com/EchoPBX/echopbx-gateway/internal/events"
	"github.com/EchoPBX/echopbx-gateway/internal/extensions"
	"github.com/EchoPBX/echopbx-gateway/internal/httpserver"
	"github.com/EchoPBX/echopbx-gateway/internal/linestatus"
	"github.com/EchoPBX/echopbx-gateway/internal/logging"
	"github.com/EchoPBX/echopbx-gateway/internal/plugins"
	"github.com/EchoPBX/echopbx-gateway/internal/reloader"
	"go.uber.org/zap"
)

func main() {
	cfgPath := os.Getenv("ECHOPBX_CONFIG")

	cfg, err := config.Load(cfgPath)
	if err != nil {
		panic(err)
	}

	logger := logging.New(logging.Cfg{
		Level: cfg.Logging.Level,
		JSON:  cfg.Logging.JSON,
	})
	defer logger.Sync()

	// Banner
	fmt.Println(`
  ______     _           _____  ______   __
 |  ____|   | |         |  __ \|  _ \ \ / /
 | |__   ___| |__   ___ | |__) | |_) \ V / 
 |  __| / __| '_ \ / _ \|  ___/|  _ < > <  
 | |___| (__| | | | (_) | |    | |_) / . \ 
 |______\___|_| |_|\___/|_|    |____/_/ \_\
                                 
EchoPBX Gateway — Asterisk ARI/AMI bridge
------------------------------------------
Config:  ` + cfgPath + `
`)

	bus := events.NewBus()

	srv := httpserver.New(cfg, logger, bus)
	extensionRepo, err := extensions.New(*cfg)
	if err != nil {
		logger.Fatal("extension repository", zap.Error(err))
	}
	if extensionRepo != nil {
		defer extensionRepo.Close()
	}
	srv.SetExtensionRepository(extensionRepo)
	realtimeProjector, err := asteriskrealtime.New(*cfg)
	if err != nil {
		logger.Fatal("Asterisk Realtime projector", zap.Error(err))
	}
	if realtimeProjector != nil {
		defer realtimeProjector.Close()
	}
	if realtimeProjector != nil {
		srv.SetRealtimeProjector(realtimeProjector)
	}
	ariClient, err := ari.NewClient(cfg, logger, bus)
	if err != nil {
		logger.Fatal("ari client", zap.Error(err))
	}
	srv.SetDialplanReloader(ariClient)
	srv.SetMusicReloader(ariClient)
	// One AMI client for the process, shared by the queues and one monitor,
	// which holds the refused attempts. Without AMI settings it does nothing and
	// every line is "unknown"; SIGHUP may give it some.
	amiClient := ami.New(cfg.AMI.Address, cfg.AMI.Username, cfg.AMI.Password, logger)
	lineMonitor := linestatus.New(amiClient, time.Now)
	amiClient.OnEvent(lineMonitor.Observe) // before Run, or no events are asked for
	srv.SetLineMonitor(lineMonitor)
	// Does nothing unless ASTERISK_TENANT_CONTEXTS is on. It runs aside so an
	// unreachable Asterisk does not delay startup.
	syncContexts := func() {
		syncCtx, syncCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer syncCancel()
		if err := srv.SyncAsteriskContexts(syncCtx); err != nil {
			logger.Warn("declare Asterisk contexts failed", zap.Error(err))
		}
	}
	go syncContexts()
	dbProbe := databaseprobe.New(*cfg)
	srv.SetServiceStatus(func() any {
		realtimeStatus := map[string]string{"state": "not_configured"}
		if realtimeProjector.Ready() {
			probeCtx, probeCancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
			if err := realtimeProjector.Ping(probeCtx); err == nil {
				realtimeStatus["state"] = "connected"
			} else {
				realtimeStatus["state"] = "disconnected"
				realtimeStatus["last_error"] = err.Error()
			}
			probeCancel()
		}
		return map[string]any{"asterisk_ari": ariClient.Status(), "database": dbProbe.Status(), "asterisk_realtime": realtimeStatus}
	})
	pluginMgr := plugins.NewManager(cfg, logger, bus)
	_ = pluginMgr.LoadManifest("/etc/echopbx/plugins.json")

	// ARI loop
	ctx, cancel := context.WithCancel(context.Background())
	// Before ARI runs, so that no event passes the queues by.
	queues, waitQueues := startQueues(ctx, cfg, ariClient, amiClient, extensionRepo, logger)
	if queues != nil { // a nil *queue.Engine in the interface would not be nil
		srv.SetQueueEngine(queues)
	}
	go ariClient.Run(ctx)
	// AMI outlives ctx: the queues may still be pulling a caller back.
	amiCtx, stopAMI := context.WithCancel(context.Background())
	go amiClient.Run(amiCtx)
	go dbProbe.Run(ctx)
	// Aside, so that Asterisk Realtime being down neither delays nor fails startup.
	go srv.ResyncLines(ctx, 5*time.Second)

	// Hot reload con SIGHUP
	reloader.OnSIGHUP(func() {
		newCfg, err := config.Load(cfgPath)
		if err != nil {
			logger.Warn("config reload failed", zap.Error(err))
			return
		}
		ariClient.Reload(newCfg)
		amiClient.Reconfigure(newCfg.AMI.Address, newCfg.AMI.Username, newCfg.AMI.Password)
		if queues == nil && newCfg.ARI.URL != "" && !newCfg.ARI.Fake {
			logger.Warn("restart the gateway to start the queues")
		}
		srv.Reload(newCfg)
		pluginMgr.Reload("/etc/echopbx/plugins.json")
		cfg = newCfg
		go syncContexts()
		logger.Info("reloaded config and plugins")
	})

	addr := fmt.Sprintf("%s:%d", cfg.HTTP.Bind, cfg.HTTP.Port)
	httpSrv := &http.Server{
		Addr:    addr,
		Handler: srv.Router(),
	}

	// HTTP server
	go func() {
		if cfg.HTTP.TLS.Enabled {
			if err := httpSrv.ListenAndServeTLS(cfg.HTTP.TLS.Cert, cfg.HTTP.TLS.Key); err != nil && !errors.Is(err, http.ErrServerClosed) {
				logger.Fatal("http tls", zap.Error(err))
			}
		} else {
			if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				logger.Fatal("http", zap.Error(err))
			}
		}
	}()

	// Graceful shutdown
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	<-stop

	logger.Info("shutting down...")
	cancel()
	ariClient.Close()
	// Lets the sounds it is playing finish their own calls.
	waitQueues()
	stopAMI()

	ctxTimeout, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()
	_ = httpSrv.Shutdown(ctxTimeout)
	pluginMgr.Shutdown()
	logger.Info("bye")
}
