package logging

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"twitchdropsminergo/internal/config"
)

func TestNewWritesFileWhenStdoutFails(t *testing.T) {
	const childEnv = "LOGGING_TEST_CLOSED_STDOUT"
	if os.Getenv(childEnv) != "1" {
		t.Parallel()
		cmd := exec.Command(os.Args[0], "-test.run=^TestNewWritesFileWhenStdoutFails$")
		cmd.Env = append(os.Environ(), childEnv+"=1")
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("子进程测试失败: %v\n%s", err, output)
		}
		if !bytes.Contains(output, []byte("stdout:")) {
			t.Fatalf("应报告 stdout 写入失败: %s", output)
		}
		return
	}

	path := filepath.Join(t.TempDir(), "miner.log")
	logger, closeFn, err := New(config.LoggingSettings{
		Level: "info", FileEnabled: true,
	}, path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Stdout.Close(); err != nil {
		t.Fatal(err)
	}
	logger.Info("stdout failure must not lose this record")
	// New 保留了已关闭的 stdout；恢复测试框架的输出以便看到断言失败
	os.Stdout = os.Stderr
	if err := closeFn(); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(got), "stdout failure must not lose this record") {
		fmt.Fprintf(os.Stderr, "stdout 失败后的文件内容: got=%q err=%v\n", got, err)
		t.Fatalf("stdout 失败仍应写入日志文件: got=%q err=%v", got, err)
	}
}

type outputProbe struct {
	n     int
	err   error
	calls int
	data  []byte
}

func (probe *outputProbe) Write(p []byte) (int, error) {
	probe.calls++
	probe.data = append(probe.data, p...)
	if probe.n < 0 {
		return len(p), probe.err
	}
	return probe.n, probe.err
}

func TestLogOutputAttemptsBothOutputs(t *testing.T) {
	stdoutErr := errors.New("stdout unavailable")
	fileErr := errors.New("file unavailable")
	for _, tc := range []struct {
		name      string
		stdoutN   int
		stdoutErr error
		fileN     int
		fileErr   error
		wantN     int
		wantShort bool
	}{
		{name: "success", stdoutN: -1, fileN: -1, wantN: 6},
		{name: "stdout failure", stdoutErr: stdoutErr, fileN: -1},
		{name: "file failure", stdoutN: -1, fileErr: fileErr},
		{name: "both fail", stdoutErr: stdoutErr, fileErr: fileErr},
		{name: "stdout short", stdoutN: 2, fileN: -1, wantN: 2, wantShort: true},
		{name: "file short", stdoutN: -1, fileN: 3, wantN: 3, wantShort: true},
		{name: "both short", stdoutN: 4, fileN: 2, wantN: 2, wantShort: true},
		{name: "stdout partial error", stdoutN: 2, stdoutErr: stdoutErr, fileN: -1, wantN: 2},
		{name: "file partial error", stdoutN: -1, fileN: 3, fileErr: fileErr, wantN: 3},
		{name: "both partial errors", stdoutN: 4, stdoutErr: stdoutErr, fileN: 2, fileErr: fileErr, wantN: 2},
		{name: "full writes with errors", stdoutN: -1, stdoutErr: stdoutErr, fileN: -1, fileErr: fileErr, wantN: 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stdout := &outputProbe{n: tc.stdoutN, err: tc.stdoutErr}
			file := &outputProbe{n: tc.fileN, err: tc.fileErr}
			stderr := &outputProbe{n: -1}
			output := &logOutput{stdout: stdout, file: file, stderr: stderr}
			record := []byte("secret")
			n, err := output.Write(record)
			if n != tc.wantN {
				t.Errorf("写入数: got=%d want=%d", n, tc.wantN)
			}
			for name, probe := range map[string]*outputProbe{"stdout": stdout, "file": file} {
				if probe.calls != 1 || !bytes.Equal(probe.data, record) {
					t.Errorf("%s 必须收到一次完整记录: calls=%d data=%q", name, probe.calls, probe.data)
				}
			}
			for _, want := range []error{tc.stdoutErr, tc.fileErr} {
				if want != nil && !errors.Is(err, want) {
					t.Errorf("错误链应保留 %v: %v", want, err)
				}
			}
			if errors.Is(err, io.ErrShortWrite) != tc.wantShort {
				t.Errorf("短写错误: got=%v wantShort=%v", err, tc.wantShort)
			}
			wantDiagnostic := tc.stdoutErr != nil || tc.fileErr != nil || tc.wantShort
			if wantDiagnostic != (err != nil) || wantDiagnostic != (stderr.calls == 1) {
				t.Errorf("仅失败时诊断一次: err=%v stderr.calls=%d", err, stderr.calls)
			}
			if !wantDiagnostic && stderr.calls != 0 {
				t.Errorf("成功时 stderr 应安静: calls=%d", stderr.calls)
			}
			if bytes.Contains(stderr.data, record) {
				t.Errorf("诊断不能包含日志正文: %q", stderr.data)
			}
			if (tc.stdoutErr != nil || tc.stdoutN >= 0) && !bytes.Contains(stderr.data, []byte("stdout:")) {
				t.Errorf("诊断缺少 stdout 来源: %q", stderr.data)
			}
			if (tc.fileErr != nil || tc.fileN >= 0) && !bytes.Contains(stderr.data, []byte("日志文件:")) {
				t.Errorf("诊断缺少文件来源: %q", stderr.data)
			}
		})
	}
}

func TestLogOutputPreservesDiagnosticFailures(t *testing.T) {
	primaryErr := errors.New("primary failure")
	diagnosticErr := errors.New("diagnostic failure")
	for _, tc := range []struct {
		name string
		n    int
		err  error
		want error
	}{
		{name: "error", err: diagnosticErr, want: diagnosticErr},
		{name: "partial error", n: 3, err: diagnosticErr, want: diagnosticErr},
		{name: "short", n: 3, want: io.ErrShortWrite},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stdout := &outputProbe{n: 2, err: primaryErr}
			file := &outputProbe{n: -1}
			stderr := &outputProbe{n: tc.n, err: tc.err}
			n, err := (&logOutput{stdout: stdout, file: file, stderr: stderr}).Write([]byte("record"))
			if n != 2 || !errors.Is(err, primaryErr) || !errors.Is(err, tc.want) ||
				!strings.Contains(err.Error(), "stderr:") {
				t.Errorf("诊断错误不得覆盖主输出错误或计入字节数: n=%d err=%v", n, err)
			}
			if stdout.calls != 1 || file.calls != 1 || stderr.calls != 1 {
				t.Errorf("失败后不得重试: stdout=%d file=%d stderr=%d", stdout.calls, file.calls, stderr.calls)
			}
		})
	}
}

func TestSlogReportsOutputFailures(t *testing.T) {
	for _, source := range []string{"stdout", "日志文件"} {
		t.Run(source, func(t *testing.T) {
			stdout := &outputProbe{n: -1}
			file := &outputProbe{n: -1}
			stderr := &outputProbe{n: -1}
			failed := stdout
			if source == "日志文件" {
				failed = file
			}
			failed.n, failed.err = 0, errors.New("unavailable")
			logger := slog.New(slog.NewTextHandler(&logOutput{stdout: stdout, file: file, stderr: stderr}, nil))
			logger.Info("private log contents")
			if stderr.calls != 1 || !bytes.Contains(stderr.data, []byte(source+":")) ||
				bytes.Contains(stderr.data, []byte("private log contents")) {
				t.Fatalf("slog 忽略 Handler 错误时仍应可见诊断: calls=%d data=%q", stderr.calls, stderr.data)
			}
		})
	}
}

func TestLogOutputReportsUnrecoverableRotationOnce(t *testing.T) {
	const childEnv = "LOGGING_TEST_ROTATION_DIAGNOSTIC"
	if os.Getenv(childEnv) != "1" {
		t.Parallel()
		cmd := exec.Command(os.Args[0], "-test.run=^TestLogOutputReportsUnrecoverableRotationOnce$")
		cmd.Env = append(os.Environ(), childEnv+"=1")
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("子进程测试失败: %v\n%s", err, output)
		}
		if bytes.Count(output, []byte("警告:")) != 1 || !bytes.Contains(output, []byte("日志文件:")) ||
			bytes.Contains(output, []byte("private failed record")) {
			t.Fatalf("不可恢复失败应在输出边界报告一次且不含正文: %s", output)
		}
		return
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "miner.log")
	file, err := newRotatingFile(path, 3, 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := file.Close(); err != nil {
			t.Error(err)
		}
	})
	if _, err := file.Write([]byte("old")); err != nil {
		t.Fatal(err)
	}
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	file.path = filepath.Join(blocker, "log")
	logger := slog.New(slog.NewTextHandler(&logOutput{stdout: io.Discard, file: file, stderr: os.Stderr}, nil))
	logger.Info("private failed record")
}
