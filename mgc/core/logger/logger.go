package logger

import (
	"reflect"
	"sync"

	"go.uber.org/zap"
)

var (
	rootLoggerMu sync.Mutex
	rootLogger   *zap.SugaredLogger
)

func NewLazy[T any]() func() *zap.SugaredLogger {
	return sync.OnceValue(New[T])
}

func New[T any]() *zap.SugaredLogger {
	return Root().Named(reflect.TypeOf(new(T)).Elem().PkgPath())
}

func Root() *zap.SugaredLogger {
	rootLoggerMu.Lock()
	defer rootLoggerMu.Unlock()
	if rootLogger == nil {
		rootLogger = zap.Must(zap.NewProduction()).Sugar()
	}
	return rootLogger
}

func SetRoot(logger *zap.SugaredLogger) {
	rootLoggerMu.Lock()
	defer rootLoggerMu.Unlock()
	rootLogger = logger
}
