package i18n

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"testing"
)

type pointerError struct{ text string }

func (e *pointerError) Error() string { return e.text }

type panickingError struct{}

func (panickingError) Error() string { panic("boom") }

func TestErrorRendersInCurrentLanguage(t *testing.T) {
	useSampleLocales(t)

	inner := Error("demo.hello")
	outer := Error("demo.failed", "error", inner)
	if got := outer.Error(); got != "失败: 你好" {
		t.Errorf("默认语言得到 %q", got)
	}
	Select("en")
	if got := outer.Error(); got != "failed: hello" {
		t.Errorf("切换语言后得到 %q", got)
	}
}

func TestErrorMatchesWrappedErrors(t *testing.T) {
	useSampleLocales(t)

	pathError := &fs.PathError{Op: "open", Path: "x", Err: io.ErrUnexpectedEOF}
	err := fmt.Errorf("outer: %w", Error("demo.pair", "first", io.EOF, "second", pathError))
	if !errors.Is(err, io.EOF) || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Error("errors.Is 没有匹配到被包装的错误")
	}
	var target *fs.PathError
	if !errors.As(err, &target) || target != pathError {
		t.Error("errors.As 没有匹配到被包装的错误")
	}
	if errors.Is(Error("demo.failed", "error", io.EOF.Error()), io.EOF) {
		t.Error("以文字传入的错误不应被匹配")
	}
}

func TestErrorIsDistinctSentinel(t *testing.T) {
	first, second := Error("demo.hello"), Error("demo.hello")
	if errors.Is(first, second) || !errors.Is(fmt.Errorf("outer: %w", first), first) {
		t.Error("哨兵错误应只与自身匹配")
	}
}

func TestErrorToleratesUnusualValues(t *testing.T) {
	useSampleLocales(t)

	var nilError *pointerError
	for _, value := range []any{nil, nilError, panickingError{}} {
		err := Error("demo.failed", "error", value)
		if got, want := err.Error(), "失败: "+fmt.Sprint(value); got != want {
			t.Errorf("%T 得到 %q，期望 %q", value, got, want)
		}
		if errors.Is(err, io.EOF) {
			t.Errorf("%T 不应匹配 io.EOF", value)
		}
	}
}

func TestErrorCapturesMutableValues(t *testing.T) {
	useSampleLocales(t)

	names := []string{"a"}
	err := Error("demo.only_en", "name", names)
	names[0] = "b"
	if got := err.Error(); got != "only [a]" {
		t.Errorf("得到 %q", got)
	}
}
