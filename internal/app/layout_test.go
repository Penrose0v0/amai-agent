package app

import (
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// allowed says which other parts of the program each part may import. The
// longest matching path counts; a part may always import itself.
var allowed = map[string][]string{
	"app/home":             {},
	"app/backup":           {"app/home", "execution"},
	"app":                  {"app/home", "orchestration", "execution"},
	"interaction":          {"app", "orchestration", "execution"},
	"orchestration":        {"app/home", "execution"},
	"execution/state":      {"app/home"},
	"execution/capability": {"app/home", "execution/state"},
	"execution/acpx":       {"app/home", "execution", "execution/capability"},
	"execution":            {"app/home"},
}

// The execution layer in use is chosen in one place.
var acpxOnlyFrom = []string{"app", "app/backup", "execution/acpx"}

func TestDependencies(t *testing.T) {
	const module = "amai-agent/internal/"
	under := func(path, dir string) bool { return path == dir || strings.HasPrefix(path, dir+"/") }
	part := func(path string) (found string) {
		for name := range allowed {
			if under(path, name) && len(name) > len(found) {
				found = name
			}
		}
		return found
	}
	seen := 0
	err := filepath.WalkDir("..", func(file string, d fs.DirEntry, err error) error {
		if err != nil || !strings.HasSuffix(file, ".go") || strings.HasSuffix(file, "_test.go") {
			return err
		}
		src, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		pkg, err := filepath.Rel("..", filepath.Dir(file))
		if err != nil {
			return err
		}
		from := part(pkg)
		if from == "" {
			t.Errorf("%s belongs to no part", file)
		}
		for _, spec := range src.Imports {
			path, _ := strconv.Unquote(spec.Path.Value)
			to, ours := strings.CutPrefix(path, module)
			if !ours {
				continue
			}
			seen++
			ok := part(to) == from
			for _, dir := range allowed[from] {
				ok = ok || under(to, dir)
			}
			if to == "execution/acpx" {
				ok = false
				for _, name := range acpxOnlyFrom {
					ok = ok || pkg == name
				}
			}
			if !ok {
				t.Errorf("%s must not import %s", file, to)
			}
		}
		return nil
	})
	if err != nil || seen == 0 {
		t.Errorf("%d imports, %v", seen, err)
	}
}
