package plugins

import (
	"github.com/EchoPBX/echopbx-sdk"
	"go.uber.org/zap"
)

type zapLogger struct{ l *zap.SugaredLogger }

func newZapLogger(l *zap.Logger) sdk.Logger {
	return &zapLogger{l: l.Sugar()}
}

func (z *zapLogger) Info(msg string, kv ...interface{})  { z.l.Infow(msg, kv...) }
func (z *zapLogger) Warn(msg string, kv ...interface{})  { z.l.Warnw(msg, kv...) }
func (z *zapLogger) Error(msg string, kv ...interface{}) { z.l.Errorw(msg, kv...) }
