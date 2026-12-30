package i18n

import (
	"go/ast"
	"go/token"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// untranslatedPattern 匹配格式串中无需翻译的部分：格式化动词，以及各语言写法相同的 HTTP
var untranslatedPattern = regexp.MustCompile(`%[-+# 0]*(\[\d+\])?(\d+|\*)?(\.(\d+|\*)?)?(\[\d+\])?[a-zA-Z%]|\bHTTP\b`)

// outputPattern 匹配 fmt 中把文字直接交给用户的函数
var outputPattern = regexp.MustCompile(`^(Errorf|F?[Pp]rint(f|ln)?)$`)

// logMessageIndex 是各日志方法中消息参数的位置
var logMessageIndex = map[string]int{
	"Debug": 0, "Info": 0, "Warn": 0, "Error": 0,
	"DebugContext": 1, "InfoContext": 1, "WarnContext": 1, "ErrorContext": 1,
	"Log": 2, "LogAttrs": 2,
}

func (s *scanner) checkCall(call *ast.CallExpr, imports map[string]string, handled map[*ast.BasicLit]bool) {
	if function, ok := call.Fun.(*ast.Ident); ok && function.Name == "panic" {
		s.checkOutput(call.Args)
		return
	}
	selector, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return
	}
	name := selector.Sel.Name
	importPath := ""
	if receiver, ok := selector.X.(*ast.Ident); ok {
		importPath = imports[receiver.Name]
	}

	switch {
	case importPath == packagePath && (name == "T" || name == "Error"):
		s.checkMessageCall(call, handled)
	case importPath == "errors" && name == "New":
		s.report(call, "不能使用 errors.New，改用 i18n.Error")
	case importPath == "fmt" && outputPattern.MatchString(name):
		s.checkOutput(call.Args)
	case isLogger(selector.X):
		index, ok := logMessageIndex[name]
		if !ok || index >= len(call.Args) {
			return
		}
		if text, ok := literalText(call.Args[index]); ok && !s.hasKey(text) {
			s.report(call.Args[index], "日志消息 %q 不是已有的 key", text)
		}
	}
}

func (s *scanner) checkMessageCall(call *ast.CallExpr, handled map[*ast.BasicLit]bool) {
	if len(call.Args) == 0 {
		return
	}
	if _, isExpression := ast.Unparen(call.Args[0]).(*ast.BinaryExpr); isExpression {
		s.report(call, "key 不能拼接")
		return
	}
	key, ok := literalText(call.Args[0])
	args := call.Args[1:]
	if !ok {
		if len(args) > 0 {
			s.report(call, "key 不是字面量时不能带参数")
		}
		return
	}
	handled[ast.Unparen(call.Args[0]).(*ast.BasicLit)] = true
	if !s.hasKey(key) {
		s.report(call, "key %q 不存在", key)
		return
	}
	s.used[key] = true

	if call.Ellipsis.IsValid() || len(args)%2 != 0 {
		s.report(call, "%q 的参数必须逐个写成名字和值", key)
		return
	}
	var names []string
	for i := 0; i < len(args); i += 2 {
		name, ok := literalText(args[i])
		if !ok {
			s.report(args[i], "%q 的参数名必须是字面量", key)
			return
		}
		names = append(names, name)
	}
	slices.Sort(names)
	if want := s.messages[key].placeholders; !slices.Equal(names, want) {
		s.report(call, "%q 的参数是 %v，文案需要 %v", key, names, want)
	}
}

// checkOutput 检查直接交给用户的参数，拼接表达式逐段检查
func (s *scanner) checkOutput(args []ast.Expr) {
	for _, arg := range args {
		if sum, ok := ast.Unparen(arg).(*ast.BinaryExpr); ok && sum.Op == token.ADD {
			s.checkOutput([]ast.Expr{sum.X, sum.Y})
			continue
		}
		text, ok := literalText(arg)
		if ok && strings.ContainsFunc(untranslatedPattern.ReplaceAllString(text, ""), unicode.IsLetter) {
			s.report(arg, "直接写了文案 %q，改用 i18n", text)
		}
	}
}

func (s *scanner) hasKey(key string) bool {
	_, ok := s.messages[key]
	return ok
}

// isLogger 只凭名字判断，包括 slog、logger、s.logger 以及 logger.With(…) 的结果
func isLogger(expression ast.Expr) bool {
	switch expression := ast.Unparen(expression).(type) {
	case *ast.Ident:
		name := strings.ToLower(expression.Name)
		return name == "slog" || strings.HasSuffix(name, "logger")
	case *ast.SelectorExpr:
		return isLogger(expression.Sel) || isLogger(expression.X)
	case *ast.CallExpr:
		return isLogger(expression.Fun)
	}
	return false
}
