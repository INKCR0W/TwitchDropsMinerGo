package i18n

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const packagePath = "twitchdropsminergo/internal/i18n"

// testOnlyPackages 只供测试使用，文案不面向用户
var testOnlyPackages = []string{"internal/gql/gqltest", "internal/storage/storagetest"}

func TestRepositoryMessages(t *testing.T) {
	problems, err := scanRepository(os.DirFS("../.."))
	if err != nil {
		t.Fatal(err)
	}
	for _, problem := range problems {
		t.Error(problem)
	}
}

type scanner struct {
	files    *token.FileSet
	messages map[string]message
	used     map[string]bool
	problems []string
}

// scanRepository 检查语言文件和所有非测试源码，返回 "文件:行号: 问题" 列表
func scanRepository(repository fs.FS) ([]string, error) {
	messages, problems, err := scanLocales(repository)
	if err != nil {
		return nil, err
	}
	s := &scanner{files: token.NewFileSet(), messages: messages, used: map[string]bool{}, problems: problems}
	if err := fs.WalkDir(repository, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if name != "." && strings.HasPrefix(entry.Name(), ".") || slices.Contains(testOnlyPackages, name) {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		return s.scanFile(repository, name)
	}); err != nil {
		return nil, err
	}

	for _, key := range slices.Sorted(maps.Keys(messages)) {
		if !s.used[key] {
			s.problems = append(s.problems, fmt.Sprintf("%s: 没有任何地方使用 %q", messages[key].position, key))
		}
	}
	return s.problems, nil
}

func (s *scanner) scanFile(repository fs.FS, name string) error {
	source, err := fs.ReadFile(repository, name)
	if err != nil {
		return err
	}
	file, err := parser.ParseFile(s.files, name, source, parser.SkipObjectResolution)
	if err != nil {
		return err
	}

	imports := importedNames(file)
	// 已由调用规则检查过的字符串，以及不会作为文案使用的字符串
	handled := map[*ast.BasicLit]bool{}
	ast.Inspect(file, func(node ast.Node) bool {
		switch node := node.(type) {
		case *ast.ImportSpec:
			return false
		case *ast.Field:
			handled[node.Tag] = true
		case *ast.CallExpr:
			s.checkCall(node, imports, handled)
		case *ast.BasicLit:
			s.checkLiteral(node, handled[node])
		}
		return true
	})
	return nil
}

func (s *scanner) report(node ast.Node, format string, args ...any) {
	position := s.files.Position(node.Pos())
	s.problems = append(s.problems, fmt.Sprintf("%s:%d: %s", position.Filename, position.Line, fmt.Sprintf(format, args...)))
}

func (s *scanner) checkLiteral(literal *ast.BasicLit, handled bool) {
	text, ok := literalText(literal)
	if !ok {
		return
	}
	if chinesePattern.MatchString(text) {
		s.report(literal, "字符串含中文 %q", text)
	}
	if found, ok := s.messages[text]; ok && !handled {
		s.used[text] = true
		if len(found.placeholders) > 0 {
			s.report(literal, "%q 需要参数 %v，不能只写 key", text, found.placeholders)
		}
	}
}

func literalText(expression ast.Expr) (string, bool) {
	literal, ok := ast.Unparen(expression).(*ast.BasicLit)
	if !ok || literal.Kind != token.STRING && literal.Kind != token.CHAR {
		return "", false
	}
	text, err := strconv.Unquote(literal.Value)
	return text, err == nil
}

// importedNames 返回文件内的包名到导入路径的映射
func importedNames(file *ast.File) map[string]string {
	names := map[string]string{}
	for _, spec := range file.Imports {
		importPath, _ := strconv.Unquote(spec.Path.Value)
		name := path.Base(importPath)
		if spec.Name != nil {
			name = spec.Name.Name
		}
		names[name] = importPath
	}
	return names
}
