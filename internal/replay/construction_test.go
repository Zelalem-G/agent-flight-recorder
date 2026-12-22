package replay

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// Item 2: the replay handler cannot reach the network by construction.
// These tests check the code itself, not just its behaviour.

// No field anywhere inside Handler (followed through pointers, slices, maps
// and nested structs) is an HTTP client, transport, reverse proxy or URL,
// or is named like an upstream.
func TestHandlerTypeHasNoUpstreamClient(t *testing.T) {
	forbidden := map[string]bool{
		"net/http.Client":                true,
		"net/http.Transport":             true,
		"net/http.RoundTripper":          true,
		"net/http/httputil.ReverseProxy": true,
		"net/http/httputil.BufferPool":   true,
		"net/url.URL":                    true,
		"net.Dialer":                     true,
		"net.Conn":                       true,
	}
	seen := map[reflect.Type]bool{}
	var walk func(t reflect.Type, path string)
	var problems []string
	walk = func(typ reflect.Type, path string) {
		if seen[typ] {
			return
		}
		seen[typ] = true
		if name := typ.PkgPath() + "." + typ.Name(); forbidden[name] {
			problems = append(problems, path+" has type "+name)
		}
		switch typ.Kind() {
		case reflect.Pointer, reflect.Slice, reflect.Array, reflect.Chan:
			walk(typ.Elem(), path)
		case reflect.Map:
			walk(typ.Key(), path)
			walk(typ.Elem(), path)
		case reflect.Struct:
			for i := 0; i < typ.NumField(); i++ {
				f := typ.Field(i)
				lower := strings.ToLower(f.Name)
				if strings.Contains(lower, "upstream") || strings.Contains(lower, "transport") {
					problems = append(problems, path+"."+f.Name+" is named like an upstream")
				}
				walk(f.Type, path+"."+f.Name)
			}
		}
	}
	walk(reflect.TypeOf(Handler{}), "Handler")
	for _, p := range problems {
		t.Error(p)
	}
}

// The package source never names a way to make an outgoing request.
func TestSourceHasNoOutgoingRequestAPIs(t *testing.T) {
	forbiddenImports := map[string]bool{
		"net":                true,
		"net/http/httputil":  true,
		"net/http/httptrace": true,
		"net/rpc":            true,
		"net/smtp":           true,
		"github.com/Zelalem-G/agent-flight-recorder/internal/proxy": true,
	}
	forbiddenHTTP := map[string]bool{
		"Client": true, "DefaultClient": true, "Transport": true, "DefaultTransport": true,
		"RoundTripper": true, "Get": true, "Head": true, "Post": true, "PostForm": true,
		"NewRequest": true, "NewRequestWithContext": true,
	}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	checked := 0
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		checked++
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		httpName := ""
		for _, imp := range f.Imports {
			p, _ := strconv.Unquote(imp.Path.Value)
			if forbiddenImports[p] {
				t.Errorf("%s imports %s", name, p)
			}
			if p == "net/http" {
				httpName = "http"
				if imp.Name != nil {
					httpName = imp.Name.Name
				}
			}
		}
		ast.Inspect(f, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if id, ok := sel.X.(*ast.Ident); ok && id.Name == httpName && forbiddenHTTP[sel.Sel.Name] {
				t.Errorf("%s: uses http.%s", fset.Position(sel.Pos()), sel.Sel.Name)
			}
			return true
		})
	}
	if checked == 0 {
		t.Fatal("no source files checked")
	}
}

// Nothing the package depends on, directly or not, is the reverse proxy.
func TestDependenciesExcludeReverseProxy(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", ".").Output()
	if err != nil {
		t.Skipf("go list unavailable: %v", err)
	}
	for _, dep := range strings.Fields(string(out)) {
		if dep == "net/http/httputil" || strings.HasSuffix(dep, "/internal/proxy") {
			t.Errorf("replay depends on %s", dep)
		}
	}
}
