// Command echopbx-sounds runs on the Asterisk machine and keeps its sound files
// as the gateway lists them.
package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/EchoPBX/echopbx-gateway/internal/soundsync"
)

func main() {
	log.SetFlags(0) // the journal adds the time
	agent, err := soundsync.New(soundsync.Config{
		URL:   os.Getenv("ECHOPBX_URL"),
		Token: os.Getenv("ECHOPBX_SYNC_TOKEN"),
	}, nil)
	if err != nil {
		log.Fatalf("set ECHOPBX_URL and ECHOPBX_SYNC_TOKEN: %v", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	agent.Run(ctx)
}
