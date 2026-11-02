package logging

import (
	"errors"
	"fmt"
	"io"
)

type logOutput struct {
	stdout io.Writer
	file   io.Writer
	stderr io.Writer
}

func (output *logOutput) Write(p []byte) (int, error) {
	stdoutN, stdoutErr := writeLogOutput(output.stdout, p, "stdout")
	fileN, fileErr := writeLogOutput(output.file, p, "日志文件")
	err := errors.Join(stdoutErr, fileErr)
	if err == nil {
		return min(stdoutN, fileN), nil
	}

	// slog.Logger 忽略 Handler 返回的错误，直接通过独立输出报告失败
	diagnostic := []byte(fmt.Sprintf("警告: 写入日志失败: %v\n", err))
	_, diagnosticErr := writeLogOutput(output.stderr, diagnostic, "stderr")
	return min(stdoutN, fileN), errors.Join(err, diagnosticErr)
}

func writeLogOutput(writer io.Writer, p []byte, name string) (int, error) {
	n, err := writer.Write(p)
	if n < len(p) && err == nil {
		err = io.ErrShortWrite
	}
	if err != nil {
		return n, fmt.Errorf("%s: %w", name, err)
	}
	return n, nil
}
