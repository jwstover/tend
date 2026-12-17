package api

import (
	"bytes"
	"encoding/json"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

func TestOpenRPCUpToDate(t *testing.T) {
	want, err := OpenRPC()
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile("openrpc.json")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("openrpc.json is out of date: run `make generate` and commit it")
	}
}

func TestReleasedSchemas(t *testing.T) {
	current := currentDocument(t)
	files, err := filepath.Glob(filepath.Join("released", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%d released schemas", len(files))
	for _, f := range files {
		t.Run(filepath.Base(f), func(t *testing.T) {
			b, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			released := parseDocument(t, b)
			if len(released.Methods) == 0 {
				t.Fatal("released schema has no methods")
			}
			for _, p := range Breaking(released, current) {
				t.Error(p)
			}
		})
	}
}

// missingMarks names the methods that do not say whether they are local only.
func missingMarks(methods []Method) []string {
	var out []string
	for _, m := range methods {
		if !m.Access.Valid() {
			out = append(out, m.Name)
		}
	}
	return out
}

func TestEveryMethodSaysWhetherItIsLocal(t *testing.T) {
	if got := missingMarks(Methods()); len(got) > 0 {
		t.Errorf("methods without an access mark: %v", got)
	}
	unmarked := []Method{method[Empty, Empty]("x.unmarked", "", "")}
	if got := missingMarks(unmarked); len(got) != 1 {
		t.Errorf("an unmarked method was not caught: %v", got)
	}
	if _, err := build(unmarked, nil, nil); err == nil {
		t.Error("the generator accepted a method without a mark")
	}
}

func TestMethodAccess(t *testing.T) {
	local := map[string]bool{MethodDaemonRestart: true, MethodDaemonStop: true}
	seen := map[string]bool{}
	for _, m := range Methods() {
		if seen[m.Name] {
			t.Errorf("%s is listed twice", m.Name)
		}
		seen[m.Name] = true
		if got := m.Access == AccessLocal; got != local[m.Name] {
			t.Errorf("%s: local only = %v, want %v", m.Name, got, local[m.Name])
		}
	}
}

// Every call that changes something carries a request_id.
func TestChangingCallsCarryARequestID(t *testing.T) {
	changing := []string{
		MethodDaemonRestart, MethodDaemonStop, MethodRunStart, MethodRunPause, MethodRunCancel,
		MethodRunResume, MethodRunRetry, MethodRunFinishStep, MethodApprovalAnswer,
	}
	doc := currentDocument(t)
	required := map[string]bool{}
	for _, m := range doc.Methods {
		for _, p := range m.Params {
			if p.Name == "request_id" && p.Required {
				required[m.Name] = true
			}
		}
	}
	for _, name := range changing {
		if !required[name] {
			t.Errorf("%s does not require a request_id", name)
		}
	}
}

func TestGeneratorRefuses(t *testing.T) {
	tests := map[string]reflect.Type{
		"pointer without omitempty": reflect.TypeFor[struct {
			A *int `json:"a"`
		}](),
		"field without a tag": reflect.TypeFor[struct{ A int }](),
		"unsupported type": reflect.TypeFor[struct {
			A chan int `json:"a"`
		}](),
	}
	for name, typ := range tests {
		t.Run(name, func(t *testing.T) {
			g := &generator{schemas: map[string]*Schema{}, types: map[string]reflect.Type{}}
			if _, err := g.fields(typ); err == nil {
				t.Error("no error")
			}
		})
	}
}

// The package must stay free of tend's other packages and of I/O.
func TestImportsNothingFromTend(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), f, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range parsed.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(path, ".") || path == "os" || path == "net" || path == "io" {
				t.Errorf("%s imports %s", f, path)
			}
		}
	}
}

func currentDocument(t *testing.T) *Document {
	t.Helper()
	b, err := OpenRPC()
	if err != nil {
		t.Fatal(err)
	}
	return parseDocument(t, b)
}

func parseDocument(t *testing.T, b []byte) *Document {
	t.Helper()
	var d Document
	if err := json.Unmarshal(b, &d); err != nil {
		t.Fatal(err)
	}
	return &d
}
