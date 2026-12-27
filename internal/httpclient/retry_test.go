package httpclient

import (
	"bufio"
	"bytes"
	"context"
	"crypto/x509"
	"errors"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"twitchdropsminergo/internal/config"
)

const completeReply = "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok"

// stalledReplies 是服务端在各阶段停住前已经发出的内容
var stalledReplies = map[string]string{
	"waiting for headers": "",
	"reading body":        "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\no",
}

var pipeRequest = Request{Method: http.MethodPost, URL: "http://localhost/", Body: []byte("payload")}

// newPipeClient 返回经内存连接收发的客户端，使 synctest 的虚拟时钟能推进请求超时
// 服务端收到第 n 次请求后写出 reply(n)，然后保持连接直到客户端断开
func newPipeClient(t *testing.T, reply func(attempt int32) string) (*Client, *atomic.Int32) {
	t.Helper()

	client, err := New(Options{
		Settings:    config.Settings{ConnectionQuality: 1},
		CookiesPath: filepath.Join(t.TempDir(), "cookies.json"),
	})
	if err != nil {
		t.Fatalf("New 返回错误: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	attempts := new(atomic.Int32)
	client.httpClient.Transport.(*http.Transport).DialContext = func(context.Context, string, string) (net.Conn, error) {
		clientConn, serverConn := net.Pipe()
		go func() {
			defer func() { _ = serverConn.Close() }()
			request, err := http.ReadRequest(bufio.NewReader(serverConn))
			if err != nil {
				t.Errorf("读取请求失败: %v", err)
				return
			}
			attempt := attempts.Add(1)
			if body, err := io.ReadAll(request.Body); err != nil || !bytes.Equal(body, pipeRequest.Body) {
				t.Errorf("第 %d 次请求体不完整: %q, %v", attempt, body, err)
			}
			_, _ = io.WriteString(serverConn, reply(attempt))
			_, _ = io.Copy(io.Discard, serverConn)
		}()
		return clientConn, nil
	}
	return client, attempts
}

func TestClientRetriesRequestTimeout(t *testing.T) {
	t.Parallel()
	for stage, stalledReply := range stalledReplies {
		t.Run(stage, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				client, attempts := newPipeClient(t, func(attempt int32) string {
					if attempt == 1 {
						return stalledReply
					}
					return completeReply
				})
				response, err := client.Do(t.Context(), pipeRequest)
				if err != nil {
					t.Fatalf("超时后应重试并成功: %v", err)
				}
				if response.Text() != "ok" || attempts.Load() != 2 {
					t.Fatalf("重试结果不匹配: body=%q attempts=%d", response.Text(), attempts.Load())
				}
			})
		})
	}
}

func TestClientReportsTimeoutAfterRequestMaxAttempts(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		client, attempts := newPipeClient(t, func(int32) string { return "" })
		request := pipeRequest
		request.MaxAttempts = 2
		_, err := client.Do(t.Context(), request)
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "达到最大重试次数 2") {
			t.Fatalf("应报告次数用尽和超时原因，实际为 %v", err)
		}
		if attempts.Load() != 2 {
			t.Fatalf("应最多尝试 2 次，实际为 %d", attempts.Load())
		}
	})
}

func TestClientRetriesInterruptedHTTP2Body(t *testing.T) {
	t.Parallel()
	var attempts atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			t.Errorf("应使用 HTTP/2，实际为 %s", r.Proto)
		}
		if attempts.Add(1) == 1 {
			_, _ = io.WriteString(w, "o")
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		}
		_, _ = io.WriteString(w, "ok")
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()

	client, err := New(Options{
		Settings: config.Settings{ConnectionQuality: 1},
		Sleep:    func(context.Context, time.Duration) error { return nil },
	})
	if err != nil {
		t.Fatalf("New 返回错误: %v", err)
	}
	client.httpClient.Transport = server.Client().Transport

	response, err := client.Do(t.Context(), Request{URL: server.URL})
	if err != nil {
		t.Fatalf("响应体中断后应重试并成功: %v", err)
	}
	if response.Text() != "ok" || attempts.Load() != 2 {
		t.Fatalf("重试结果不匹配: body=%q attempts=%d", response.Text(), attempts.Load())
	}
}

func TestClientStopsWhenCallerContextEnds(t *testing.T) {
	t.Parallel()
	const callerBudget = 3 * time.Second
	for _, want := range []error{context.DeadlineExceeded, context.Canceled} {
		for stage, stalledReply := range stalledReplies {
			t.Run(want.Error()+" "+stage, func(t *testing.T) {
				t.Parallel()
				synctest.Test(t, func(t *testing.T) {
					client, attempts := newPipeClient(t, func(int32) string { return stalledReply })
					var logs strings.Builder
					client.logger = slog.New(slog.NewTextHandler(&logs, nil))
					ctx, cancel := context.WithCancel(t.Context())
					if want == context.DeadlineExceeded {
						ctx, cancel = context.WithTimeout(ctx, callerBudget)
					} else {
						time.AfterFunc(callerBudget, cancel)
					}
					defer cancel()

					startedAt := time.Now()
					_, err := client.Do(ctx, pipeRequest)
					if !errors.Is(err, want) {
						t.Fatalf("应返回 %v，实际为 %v", want, err)
					}
					if elapsed := time.Since(startedAt); attempts.Load() != 1 || elapsed != callerBudget {
						t.Fatalf("调用方结束后不应重试: attempts=%d elapsed=%s", attempts.Load(), elapsed)
					}
					if logs.Len() != 0 {
						t.Fatalf("调用方结束后不应记录重试日志: %s", logs.String())
					}
				})
			})
		}
	}
}

func TestClientDoesNotRetryCertificateError(t *testing.T) {
	t.Parallel()
	server := httptest.NewUnstartedServer(http.NotFoundHandler())
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.StartTLS()
	defer server.Close()

	client, err := New(Options{
		Settings: config.Settings{ConnectionQuality: 1},
		Sleep: func(context.Context, time.Duration) error {
			t.Error("证书错误不应进入退避重试")
			return nil
		},
	})
	if err != nil {
		t.Fatalf("New 返回错误: %v", err)
	}

	_, err = client.Do(t.Context(), Request{URL: server.URL})
	if _, ok := errors.AsType[x509.UnknownAuthorityError](err); !ok {
		t.Fatalf("应返回证书错误，实际为 %v", err)
	}
}
