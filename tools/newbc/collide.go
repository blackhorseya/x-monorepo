package main

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// checkCollisions refuses a BC name it can see would not compile: the planned files declare a name twice
// in one scope, or a package the plan imports for the new BC (its own package, domain/<name>,
// <name>pg …) goes by a name that is taken where it is imported — by another import of the file, by a
// package-level declaration of the package, or by a variable that is also selected from. It reads the
// planned files, so what it refuses follows the templates and apps/. It does not type-check and does not
// read what is generated afterwards, so a name it accepts can still fail to build.
func (p *Plan) checkCollisions(root string, d data) error {
	bcPkg := d.Module + "/pkgs/" + d.Name
	planned := map[string][]byte{}
	for _, m := range []map[string][]byte{p.New, p.Edit} {
		for rel, src := range m {
			if strings.HasSuffix(rel, ".go") {
				planned[rel] = src
			}
		}
	}
	files := map[string]*ast.File{}
	declared := map[string]string{} // directory, package and identifier → the file that declares it
	parse := func(rel string, src any) error {
		f, err := parser.ParseFile(token.NewFileSet(), filepath.Join(root, filepath.FromSlash(rel)), src, 0)
		if err != nil {
			return fmt.Errorf("parse %s: %w", rel, err)
		}
		files[rel] = f
		for id := range f.Scope.Objects { // the package-level declarations: methods are not among them
			declared[path.Dir(rel)+" "+f.Name.Name+" "+id] = rel
		}

		return nil
	}
	for _, rel := range slices.Sorted(maps.Keys(planned)) {
		if err := parse(rel, planned[rel]); err != nil {
			return err
		}
		// The file parses, so this mode adds the parser's declaration errors, such as a parameter declared twice.
		if _, err := parser.ParseFile(token.NewFileSet(), rel, planned[rel], parser.DeclarationErrors); err != nil {
			return fmt.Errorf("name %q collides with a declaration in %s: %w", d.Name, rel, err)
		}
	}
	// A package-level declaration may sit in a file the generator does not touch.
	for _, rel := range slices.Sorted(maps.Keys(planned)) {
		onDisk, err := goFiles(filepath.Join(root, filepath.FromSlash(path.Dir(rel))))
		if err != nil {
			return err
		}
		for _, name := range onDisk {
			other := path.Join(path.Dir(rel), name)
			if files[other] == nil {
				if err := parse(other, nil); err != nil {
					return err
				}
			}
		}
	}

	for _, rel := range slices.Sorted(maps.Keys(planned)) {
		f := files[rel]
		count := map[string]int{}
		var ours []string // the local names of this BC's packages in f
		for _, spec := range f.Imports {
			imp, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				return fmt.Errorf("%s: %w", rel, err)
			}
			locals, err := importNames(spec, imp, root, d.Module, planned)
			if err != nil {
				return err
			}
			for _, local := range locals {
				count[local]++
				if imp == bcPkg || strings.HasPrefix(imp, bcPkg+"/") {
					ours = append(ours, local)
				}
			}
		}
		for _, local := range ours {
			if count[local] > 1 {
				return fmt.Errorf("name %q collides with an import in %s: two imports there may go by the name %s", d.Name, rel, local)
			}
			if at, ok := declared[path.Dir(rel)+" "+f.Name.Name+" "+local]; ok {
				return fmt.Errorf("name %q collides with a declaration in %s: %s imports a package as %s into the same package", d.Name, at, rel, local)
			}
			if fn := shadowedIn(f, local); fn != "" {
				return fmt.Errorf("name %q collides with a variable in %s: %s has a variable named %s and selects from it", d.Name, rel, fn, local)
			}
		}
	}

	return nil
}

var majorVersion = regexp.MustCompile(`^v[0-9]+$`)

// goFiles lists the names of the files of dir that Go reads: *.go, not starting with "_" or ".". The
// directory is read by its literal path, since a pattern would take a "[" in the checkout's path as syntax.
// A file behind a build constraint counts: the answer must not change with the system the generator runs
// on, and the refusal names the file. A directory that does not exist has none.
func goFiles(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		name := e.Name()
		if path.Ext(name) != ".go" || strings.HasPrefix(name, "_") || strings.HasPrefix(name, ".") {
			continue
		}
		info, err := os.Stat(filepath.Join(dir, name)) // follows a symlink, as go/build does
		if err != nil {
			return nil, err
		}
		if info.Mode().IsRegular() {
			names = append(names, name)
		}
	}

	return names, nil
}

// importNames are the names a file may refer to an import by. An alias is the only one. Without it, for a
// package of this repository, they are the package clauses of its non-test files, read from the plan or
// the disk: all of them, since a file behind a build constraint may declare another package (a program run
// by hand, say) and the answer must not depend on which file sorts first. For any other import the name is
// guessed from the path (the last element, past a major version, a "go" directory and a go- or -go affix):
// a wrong guess lets a colliding name through, or refuses the name that was guessed.
func importNames(spec *ast.ImportSpec, imp, root, module string, planned map[string][]byte) ([]string, error) {
	if spec.Name != nil {
		return []string{spec.Name.Name}, nil
	}
	if dir, ok := strings.CutPrefix(imp, module+"/"); ok {
		sources := map[string]any{} // file → its planned content, nil to read the disk
		abs := filepath.Join(root, filepath.FromSlash(dir))
		onDisk, err := goFiles(abs)
		if err != nil {
			return nil, err
		}
		for _, name := range onDisk {
			sources[filepath.Join(abs, name)] = nil
		}
		for rel, src := range planned {
			if path.Dir(rel) == dir {
				sources[filepath.Join(root, filepath.FromSlash(rel))] = src
			}
		}
		names := map[string]bool{}
		for _, file := range slices.Sorted(maps.Keys(sources)) {
			if strings.HasSuffix(file, "_test.go") {
				continue
			}
			f, err := parser.ParseFile(token.NewFileSet(), file, sources[file], parser.PackageClauseOnly)
			if err != nil {
				return nil, fmt.Errorf("parse %s: %w", file, err)
			}
			names[f.Name.Name] = true
		}
		if len(names) > 0 {
			return slices.Sorted(maps.Keys(names)), nil
		}
	}
	name := path.Base(imp)
	for majorVersion.MatchString(name) || name == "go" {
		imp = path.Dir(imp)
		name = path.Base(imp)
	}

	return []string{strings.TrimSuffix(strings.TrimPrefix(name, "go-"), "-go")}, nil
}

// shadowedIn names a top-level function or variable of f that selects from a variable called name, where
// the import of that name can no longer be reached.
func shadowedIn(f *ast.File, name string) string {
	for _, decl := range f.Decls {
		switch decl := decl.(type) {
		case *ast.FuncDecl:
			if selectsFromVariable(decl, name) {
				return decl.Name.Name
			}
		case *ast.GenDecl:
			for _, spec := range decl.Specs {
				// a variable may hold a function literal
				if v, ok := spec.(*ast.ValueSpec); ok && selectsFromVariable(v, name) {
					return v.Names[0].Name
				}
			}
		}
	}

	return ""
}

// selectsFromVariable reports whether node holds name.x where name is not the import. The parser resolves
// an identifier to the declaration in scope where it stands and an import has none, so a parameter type
// that names the import does not count.
func selectsFromVariable(node ast.Node, name string) bool {
	found := false
	ast.Inspect(node, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok {
			id, ok := sel.X.(*ast.Ident)
			found = found || ok && id.Name == name && id.Obj != nil
		}

		return !found
	})

	return found
}
