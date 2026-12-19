package opamp

import (
	"context"

	"github.com/sirupsen/logrus"
)

// logrusLogger adapts logrus to the OpAMP library's logger.
type logrusLogger struct {
	entry *logrus.Entry
}

func newLogger(component string) *logrusLogger {
	return &logrusLogger{entry: logrus.WithField("component", component)}
}

func (l *logrusLogger) Debugf(_ context.Context, format string, v ...any) {
	l.entry.Debugf(format, v...)
}

func (l *logrusLogger) Errorf(_ context.Context, format string, v ...any) {
	l.entry.Errorf(format, v...)
}
