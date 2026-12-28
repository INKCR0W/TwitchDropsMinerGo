package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"twitchdropsminergo/internal/config"
	"twitchdropsminergo/internal/httpclient"
	"twitchdropsminergo/internal/runtime"
	"twitchdropsminergo/internal/storage/storagetest"
)

const newLoginToken = "test-token"

// authorizationInput 模拟用户按提示地址完成登录后粘贴的回调
type authorizationInput struct {
	output *bytes.Buffer
	reader *strings.Reader
}

func (input *authorizationInput) Read(data []byte) (int, error) {
	if input.reader == nil {
		_, prompt, found := strings.Cut(input.output.String(), "https://www.twitch.tv/login?")
		if !found {
			return 0, errors.New("missing authorization prompt")
		}
		query, _, _ := strings.Cut(prompt, "\n")
		address, err := url.ParseQuery(query)
		if err != nil {
			return 0, err
		}
		redirect, err := url.ParseQuery(address.Get("redirect_params"))
		if err != nil {
			return 0, err
		}
		input.reader = strings.NewReader("https://www.twitch.tv/#access_token=" + newLoginToken + "&token_type=bearer&state=" + redirect.Get("state") + "\n")
	}
	return input.reader.Read(data)
}

type loginAttempt struct {
	layout       runtime.Layout
	output, logs bytes.Buffer
}

// testLogin 在虚拟时间中运行 test；临时目录属于外层测试，被占用时的清理重试才会真正等待
func testLogin(t *testing.T, test func(*testing.T, *loginAttempt)) {
	t.Helper()
	a := &loginAttempt{layout: newLayout(t)}
	synctest.Test(t, func(t *testing.T) { test(t, a) })
}

func (a *loginAttempt) run(ctx context.Context, input io.Reader) int {
	if input == nil {
		input = &authorizationInput{output: &a.output}
	}
	return runBrowserLogin(ctx, a.layout, config.DefaultSettings(), slog.New(slog.NewTextHandler(&a.logs, nil)), input, &a.output)
}

func (a *loginAttempt) mustNotLeakCredentials(t *testing.T) {
	t.Helper()
	if text := a.output.String() + a.logs.String(); strings.Contains(text, newLoginToken) || strings.Contains(text, "#access_token") {
		t.Fatal("终端输出或日志包含凭据")
	}
}

func TestLoginDoesNotPromptWhileTwitchIsUnreachable(t *testing.T) {
	replying := func(reply http.HandlerFunc) func(*testing.T) {
		return func(t *testing.T) { serveTwitch(t, reply) }
	}
	for name, setup := range map[string]func(*testing.T){
		"拒绝连接":  refuseTwitchConnections,
		"没有响应":  replying(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }),
		"服务端错误": replying(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }),
	} {
		t.Run(name, func(t *testing.T) {
			testLogin(t, func(t *testing.T, a *loginAttempt) {
				setup(t)
				start := time.Now()
				if code := a.run(t.Context(), nil); code != 1 {
					t.Fatalf("连不上时应失败: %d", code)
				}
				if strings.Contains(a.output.String(), "twitch.tv/login") {
					t.Fatal("连不上时不应让用户去登录")
				}
				if logs := a.logs.String(); !mentionsPath(logs, a.layout.SettingsFile) || !strings.Contains(logs, "proxy") {
					t.Fatalf("应说明在哪里填写代理: %s", logs)
				}
				if waited := time.Since(start); waited > 30*time.Second {
					t.Fatalf("检查连接耗时过长: %s", waited)
				}
			})
		})
	}
}

func TestLoginStopsCheckingConnectionOnInterrupt(t *testing.T) {
	testLogin(t, func(t *testing.T, a *loginAttempt) {
		serveTwitch(t, func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
		const stopAfter = 3 * time.Second
		ctx, cancel := context.WithTimeout(t.Context(), stopAfter)
		defer cancel()
		start := time.Now()
		if code := a.run(ctx, nil); code != 1 || time.Since(start) != stopAfter {
			t.Fatalf("中断后应立即退出: code=%d waited=%s", code, time.Since(start))
		}
		if strings.Contains(a.logs.String(), "proxy") || !strings.Contains(a.logs.String(), "登录已中断") {
			t.Fatalf("应说明登录已中断，不提示检查代理: %s", a.logs.String())
		}
	})
}

func TestLoginIsSavedOnceTwitchIsReachableAgain(t *testing.T) {
	for _, test := range []struct {
		name     string
		status   int
		failures int32 // 让一轮校验失败所需的响应数
	}{
		{"服务端错误", http.StatusServiceUnavailable, httpclient.DefaultMaxAttempts},
		{"限流", http.StatusTooManyRequests, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			testLogin(t, func(t *testing.T, a *loginAttempt) {
				var validations atomic.Int32
				var lastFailure time.Time
				serveTwitch(t, validateEndpoint(t, func(token string) int {
					if token != newLoginToken {
						t.Error("校验的不是新登录")
					}
					if validations.Add(1) <= test.failures {
						lastFailure = time.Now()
						return test.status
					}
					if time.Since(lastFailure) < time.Second {
						t.Error("重试之间应有间隔")
					}
					return http.StatusOK
				}))
				if code := a.run(t.Context(), nil); code != 0 {
					t.Fatalf("恢复连接后应登录成功: code=%d logs=%s", code, a.logs.String())
				}
				if savedLoginCookie(t, a.layout) != newLoginToken {
					t.Fatal("登录没有保存")
				}
				if output := a.output.String(); strings.Count(output, "Ctrl+C") != 1 || strings.Count(output, "登录成功") != 1 {
					t.Fatalf("应提示正在重试且只报告一次成功: %s", output)
				}
				a.mustNotLeakCredentials(t)
			})
		})
	}
}

func TestLoginIsSavedOnceCookieFileIsWritableAgain(t *testing.T) {
	testLogin(t, func(t *testing.T, a *loginAttempt) {
		serveTwitch(t, validateEndpoint(t, func(string) int { return http.StatusOK }))
		saveLoginCookie(t, a.layout, "original-token")
		unblock := storagetest.BlockSaves(t, a.layout.CookiesFile)
		done := make(chan int)
		go func() { done <- a.run(t.Context(), nil) }()
		time.Sleep(15 * time.Second)
		unblock()
		if code := <-done; code != 0 || savedLoginCookie(t, a.layout) != newLoginToken {
			t.Fatalf("恢复写入后应保存登录: code=%d logs=%s", code, a.logs.String())
		}
		if output := a.output.String(); strings.Count(output, "twitch.tv/login") != 1 {
			t.Fatalf("不应让用户重新登录: %s", output)
		} else if !strings.Contains(output, "9m50s") || !strings.Contains(output, "保存认证 Cookie 失败") {
			t.Fatalf("重试时应显示剩余时间和原因: %s", output)
		}
		a.mustNotLeakCredentials(t)
	})
}

func TestLoginRejectedByTwitchIsNotRetried(t *testing.T) {
	testLogin(t, func(t *testing.T, a *loginAttempt) {
		var validations atomic.Int32
		serveTwitch(t, validateEndpoint(t, func(string) int {
			validations.Add(1)
			return http.StatusUnauthorized
		}))
		saveLoginCookie(t, a.layout, "original-token")
		if code := a.run(t.Context(), nil); code != 1 || validations.Load() != 1 {
			t.Fatalf("登录无效时应立即失败: code=%d validations=%d", code, validations.Load())
		}
		if strings.Contains(a.output.String(), "登录成功") || savedLoginCookie(t, a.layout) != "original-token" {
			t.Fatal("无效登录覆盖了原来的登录")
		}
		a.mustNotLeakCredentials(t)
	})
}

func TestLoginRetryEndsOnInterruptOrTimeLimit(t *testing.T) {
	for _, test := range []struct {
		name             string
		interruptAfter   time.Duration
		earliest, latest time.Duration
		announcesRetry   bool
		asksToLoginAgain bool
	}{
		{"请求重试期间中断", 5 * time.Second, 5 * time.Second, 5 * time.Second, false, false},
		// 一轮请求约 15 秒，之后等待 10 秒
		{"等待下一轮时中断", 20 * time.Second, 20 * time.Second, 20 * time.Second, true, false},
		{"一直连不上", time.Hour, 5 * time.Minute, 15 * time.Minute, true, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			testLogin(t, func(t *testing.T, a *loginAttempt) {
				serveTwitch(t, validateEndpoint(t, func(string) int { return http.StatusServiceUnavailable }))
				ctx, cancel := context.WithTimeout(t.Context(), test.interruptAfter)
				defer cancel()
				start := time.Now()
				code := a.run(ctx, nil)
				if waited := time.Since(start); code != 1 || waited < test.earliest || waited > test.latest {
					t.Fatalf("结束时机不符: code=%d waited=%s", code, waited)
				}
				if output := a.output.String(); strings.Contains(output, "登录成功") || strings.Contains(output, "Ctrl+C") != test.announcesRetry {
					t.Fatalf("提示不符: %s", output)
				}
				if savedLoginCookie(t, a.layout) != "" {
					t.Fatal("没有通过校验的登录被保存")
				}
				if strings.Contains(a.logs.String(), "重新登录") != test.asksToLoginAgain {
					t.Fatalf("只应在放弃重试时要求重新登录: %s", a.logs.String())
				}
				a.mustNotLeakCredentials(t)
			})
		})
	}
}

func TestLoginMentionsLeftoverSessionFile(t *testing.T) {
	for _, leftover := range []bool{true, false} {
		t.Run(strconv.FormatBool(leftover), func(t *testing.T) {
			testLogin(t, func(t *testing.T, a *loginAttempt) {
				serveTwitch(t, validateEndpoint(t, func(string) int { return http.StatusOK }))
				if leftover {
					writePortableSession(t, a.layout.SessionFile)
				}
				if code := a.run(t.Context(), nil); code != 0 {
					t.Fatalf("登录失败: %s", a.logs.String())
				}
				if mentionsPath(a.logs.String(), a.layout.SessionFile) != leftover {
					t.Fatalf("只应在会话文件存在时提示: %s", a.logs.String())
				}
				if _, err := os.Stat(a.layout.SessionFile); leftover != (err == nil) {
					t.Fatalf("不应改动用户的会话文件: %v", err)
				}
			})
		})
	}
}

func TestBrowserLoginRejectsInvalidCallbackWithoutChangingCookies(t *testing.T) {
	testLogin(t, func(t *testing.T, a *loginAttempt) {
		serveTwitch(t, validateEndpoint(t, func(string) int {
			t.Error("无效回调不应触发校验")
			return http.StatusOK
		}))
		saveLoginCookie(t, a.layout, "original-token")
		code := a.run(t.Context(), strings.NewReader("https://evil.test/#access_token=secret\n"))
		if code != 1 || savedLoginCookie(t, a.layout) != "original-token" || strings.Contains(a.output.String()+a.logs.String(), "secret") {
			t.Fatal("invalid login changed cookies or leaked callback")
		}
	})
}

func TestLoginArgsAreExclusive(t *testing.T) {
	options, err := parseArgs([]string{"-login", "-runtime-dir", "test-runtime"})
	if err != nil || !options.Login || options.RuntimeDir != "test-runtime" {
		t.Fatal("login options lost")
	}
	for _, args := range [][]string{{"-login", "-healthcheck"}, {"-login", "-import-session", "-"}} {
		if _, err := parseArgs(args); err == nil {
			t.Fatal("conflicting modes accepted")
		}
	}
}
