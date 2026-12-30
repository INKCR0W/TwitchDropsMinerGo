package i18n

import "fmt"

type localizedError struct {
	key  string
	args []any
}

// Error 创建按当前语言显示的错误，args 是交替的占位符名和值，其中的 error 值可被 errors.Is/As 匹配
func Error(key string, args ...any) error {
	captured := make([]any, len(args))
	for i, arg := range args {
		// error 可能也要按语言显示，留到输出时再转换；其余值立即转换，避免之后被修改
		if _, isError := arg.(error); isError {
			captured[i] = arg
		} else {
			captured[i] = fmt.Sprint(arg)
		}
	}
	return &localizedError{key: key, args: captured}
}

func (e *localizedError) Error() string {
	return T(e.key, e.args...)
}

func (e *localizedError) Unwrap() []error {
	var wrapped []error
	for i := 1; i < len(e.args); i += 2 {
		if err, ok := e.args[i].(error); ok {
			wrapped = append(wrapped, err)
		}
	}
	return wrapped
}
