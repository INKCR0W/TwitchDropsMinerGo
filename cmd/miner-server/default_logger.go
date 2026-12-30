package main

import (
	"log"
	"log/slog"
)

// useDefaultLogger 让没有注入 logger 的代码也写进 logger，返回的函数恢复原状，应在关闭日志文件之前调用
func useDefaultLogger(logger *slog.Logger) (restore func()) {
	previous, output, flags := slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(logger)
	return func() {
		slog.SetDefault(previous)
		// SetDefault 会改写 log 包的输出，换回原来的 logger 时不会还原
		log.SetOutput(output)
		log.SetFlags(flags)
	}
}
