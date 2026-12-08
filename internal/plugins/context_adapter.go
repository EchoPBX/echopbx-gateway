package plugins

import (
	"github.com/EchoPBX/echopbx-sdk"
	"go.uber.org/zap"
)

type ctxAdapter struct {
	log sdk.Logger
	bus sdk.Bus
	cfg map[string]interface{}
}

func newPluginContext(zl *zap.Logger, bus sdk.Bus, cfg map[string]interface{}) sdk.Context {
	return &ctxAdapter{
		log: newZapLogger(zl),
		bus: bus,
		cfg: cfg,
	}
}

func (c *ctxAdapter) Log() sdk.Logger                { return c.log }
func (c *ctxAdapter) Bus() sdk.Bus                   { return c.bus }
func (c *ctxAdapter) Config() map[string]interface{} { return c.cfg }
