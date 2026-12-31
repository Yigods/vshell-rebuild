// strcrypt: 离线 AST 字符串字面量加密器（仅用标准库）。
// 仅用于构建流程在临时源码副本上执行，不改动仓库原始源码。
// 机制：把符合条件的字符串字面量替换为 __scDecStr("<base64密文>") 调用表达式（*ast.CallExpr），
// 运行时真正解密还原原文，源码与二进制中不再出现明文字符串。
package main

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"flag"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
)

var outFunc = "__scDecStr"

func mustRand(n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return b
}

type cryptor struct {
	key      []byte
	litCount int
}

func (c *cryptor) makeCall(bl *ast.BasicLit) *ast.CallExpr {
	s, err := strconv.Unquote(bl.Value)
	if err != nil || len(s) < 4 {
		return nil
	}
	enc := make([]byte, len(s))
	for i := 0; i < len(s); i++ {
		enc[i] = s[i] ^ c.key[i%len(c.key)]
	}
	b64 := base64.StdEncoding.EncodeToString(enc)
	c.litCount++
	return &ast.CallExpr{
		Fun:  ast.NewIdent(outFunc),
		Args: []ast.Expr{&ast.BasicLit{Kind: token.STRING, Value: strconv.Quote(b64)}},
	}
}

// rewrite 对 v 递归遍历一次。BasicLit 只可能出现在 ast.Expr 接口或切片元素中（接口可 Set），
// 故在接口层替换成 CallExpr 后不再深入子节点，绝不二次加密。
func (c *cryptor) rewrite(v reflect.Value) {
	if !v.IsValid() {
		return
	}
	switch v.Kind() {
	case reflect.Interface:
		if v.IsNil() || !v.CanSet() {
			return
		}
		inner := v.Elem()
		if bl, ok := inner.Interface().(*ast.BasicLit); ok {
			if rep := c.makeCall(bl); rep != nil {
				v.Set(reflect.ValueOf(rep))
			}
			return
		}
		// 非 BasicLit 的节点接口：递归其指向的结构体字段（此处不能改接口指针本身，只改字段）
		c.rewrite(inner)
	case reflect.Pointer:
		if v.IsNil() {
			return
		}
		if _, isLit := v.Interface().(*ast.BasicLit); isLit {
			// 非接口上下文中的 *ast.BasicLit 不改动（防产生未解密的密文）
			return
		}
		// 特殊 AST 节点按字段精确控制
		switch node := v.Interface().(type) {
		case *ast.ImportSpec:
			return
		case *ast.Ident:
			return
		case *ast.GenDecl:
			if node.Tok == token.CONST || node.Tok == token.IMPORT {
				return
			}
		case *ast.CaseClause:
			c.rewrite(reflect.ValueOf(&node.Body).Elem())
			return
		case *ast.Field:
			if node.Type != nil {
				c.rewrite(reflect.ValueOf(&node.Type).Elem())
			}
			return
		case *ast.ArrayType:
			if node.Elt != nil {
				c.rewrite(reflect.ValueOf(&node.Elt).Elem())
			}
			return
		}
		c.rewrite(v.Elem())
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			fv := v.Field(i)
			if fv.CanSet() {
				c.rewrite(fv)
			}
		}
	case reflect.Slice:
		sv := v
		for i := 0; i < sv.Len(); i++ {
			c.rewrite(sv.Index(i))
		}
	}
}

func main() {
	dir := flag.String("dir", "", "target package directory (non-recursive)")
	flag.Parse()
	if *dir == "" {
		fmt.Fprintln(os.Stderr, "usage: strcrypt -dir <package_dir>")
		os.Exit(2)
	}

	key := mustRand(16)
	entries, err := os.ReadDir(*dir)
	if err != nil {
		panic(err)
	}

	fset := token.NewFileSet()
	processed := 0
	litCount := 0
	pkgName := "agent"

	for _, ent := range entries {
		name := ent.Name()
		if ent.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") || strings.HasPrefix(name, "zz_scdec_") {
			continue
		}
		path := filepath.Join(*dir, name)
		src, err := os.ReadFile(path)
		if err != nil {
			panic(err)
		}
		f, err := parser.ParseFile(fset, path, src, parser.ParseComments|parser.SkipObjectResolution)
		if err != nil {
			panic(fmt.Errorf("parse %s: %w", path, err))
		}
		pkgName = f.Name.Name

		c := &cryptor{key: key}
		declsVal := reflect.ValueOf(&f.Decls).Elem()
		for i := 0; i < declsVal.Len(); i++ {
			c.rewrite(declsVal.Index(i))
		}
		litCount += c.litCount

		var buf bytes.Buffer
		if err := format.Node(&buf, fset, f); err != nil {
			panic(fmt.Errorf("format %s: %w", path, err))
		}
		if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
			panic(err)
		}
		processed++
	}

	var dec bytes.Buffer
	dec.WriteString("package " + pkgName + "\n\nimport \"encoding/base64\"\n\n")
	dec.WriteString("var __scKeyTab = []byte{")
	for i, b := range key {
		if i > 0 {
			dec.WriteByte(',')
		}
		dec.WriteString(strconv.Itoa(int(b)))
	}
	dec.WriteString("}\n\n")
	dec.WriteString("func " + outFunc + "(s string) string {\n")
	dec.WriteString("\tb, e := base64.StdEncoding.DecodeString(s)\n")
	dec.WriteString("\tif e != nil { return s }\n")
	dec.WriteString("\tfor i := range b { b[i] ^= __scKeyTab[i%len(__scKeyTab)] }\n")
	dec.WriteString("\treturn string(b)\n}\n")

	fmtDec, err := format.Source(dec.Bytes())
	if err != nil {
		fmtDec = dec.Bytes()
	}
	if err := os.WriteFile(filepath.Join(*dir, "zz_scdec_"+fmt.Sprintf("%x", key[:4])+".go"), fmtDec, 0o644); err != nil {
		panic(err)
	}
	fmt.Printf("strcrypt: encrypted %d string literals across %d files in %s\n", litCount, processed, *dir)
}
