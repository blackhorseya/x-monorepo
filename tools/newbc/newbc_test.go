package main

import (
	"bytes"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// sharedFiles are the files of the real repository the generator reads or edits; a test works on a
// copy of them, never on the repository itself.
var sharedFiles = []string{
	"go.work", "buf.gen.yaml", "scripts/bcs.jq", "pkgs/kernel/go.mod",
	"apps/rpc/go.mod", "apps/rpc/wire.go", "apps/rpc/app.go", "apps/rpc/acceptance_test.go",
	"apps/migrate/go.mod", "apps/migrate/main.go",
	"apps/worker/go.mod", "apps/worker/wire.go", "apps/worker/consumers.go", "apps/worker/poison.go",
}

func repoCopy(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("jq"); err != nil {
		t.Fatal("jq is required: scripts/bcs.jq is the BC name rule") // fail closed, never skip
	}
	root := t.TempDir()
	for _, rel := range sharedFiles {
		b, err := os.ReadFile(filepath.Join("..", "..", filepath.FromSlash(rel)))
		if err != nil {
			t.Fatal(err)
		}
		write(t, root, rel, b)
	}
	for _, dir := range []string{"pkgs/legacy", "protos/legacy"} { // an existing BC, made here: the repository ships none
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	return root
}

func write(t *testing.T, root, rel string, b []byte) {
	t.Helper()
	abs := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, root, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}

	return string(b)
}

// snapshot is every path under root (files and directories) with its content.
func snapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	snap := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		if d.IsDir() {
			snap[rel+"/"] = ""
			return nil
		}
		b, err := os.ReadFile(p)
		snap[rel] = string(b)

		return err
	})
	if err != nil {
		t.Fatal(err)
	}

	return snap
}

func gen(root string, args ...string) (code int, stderr string) {
	var out, errb bytes.Buffer
	code = run(append([]string{"--root", root}, args...), &out, &errb)

	return code, errb.String()
}

// The product contract: a refused request changes nothing, not one byte and not one new file.
func TestRefusalChangesNothing(t *testing.T) {
	longName := strings.Repeat("a", maxNameLen+1)
	// handWrite replaces old, once, in a shared file: code somebody added to apps/ by hand.
	handWrite := func(rel, old, new string) func(*testing.T, string) {
		return func(t *testing.T, root string) {
			src := read(t, root, rel)
			if strings.Count(src, old) != 1 {
				t.Fatalf("%s does not hold %q once", rel, old)
			}
			write(t, root, rel, []byte(strings.Replace(src, old, new, 1)))
		}
	}
	// toolFile puts, beside a package apps/rpc imports, a program run by hand: package main, behind a
	// build constraint.
	toolFile := func(file string) func(*testing.T, string) {
		return func(t *testing.T, root string) {
			write(t, root, "pkgs/platform/config/config.go", []byte("package config\n"))
			write(t, root, "pkgs/platform/config/"+file, []byte("//go:build ignore\n\npackage main\n"))
		}
	}
	for _, tc := range []struct {
		name   string
		args   []string
		damage func(t *testing.T, root string)
		want   string // what the error says
	}{
		{"uppercase", []string{"Foo"}, nil, "bcs.jq"},
		{"digit first", []string{"1x"}, nil, "bcs.jq"},
		{"dash", []string{"a-b"}, nil, "bcs.jq"},
		{"go keyword", []string{"type"}, nil, "keyword"},
		{"predeclared type", []string{"string"}, nil, `name "string" is a Go predeclared identifier`},
		{"predeclared function", []string{"len"}, nil, `name "len" is a Go predeclared identifier`},
		{"predeclared constant", []string{"true"}, nil, `name "true" is a Go predeclared identifier`},
		{"predeclared nil", []string{"nil"}, nil, `name "nil" is a Go predeclared identifier`},
		{"predeclared any", []string{"any", "--events"}, nil, `name "any" is a Go predeclared identifier`},
		{"kernel", []string{"kernel"}, nil, "reserved"},
		{"platform", []string{"platform"}, nil, "reserved"},
		{"main", []string{"main"}, nil, "reserved"},
		{"too long", []string{longName}, nil, "characters"},
		{"module path v0", []string{"v0"}, nil, `name "v0" cannot be a Go module path element: invalid version`},
		{"module path v1", []string{"v1"}, nil, `name "v1" cannot be a Go module path element: invalid version`},
		{"module path v01", []string{"v01"}, nil, `name "v01" cannot be a Go module path element: invalid version`},
		{"module path v2", []string{"v2"}, nil, `name "v2" cannot be a Go module path element: should be v2, not v0`},
		{"module path v10", []string{"v10"}, nil, `name "v10" cannot be a Go module path element: should be v10, not v0`},
		{"module path com1", []string{"com1"}, nil, `name "com1" cannot be a Go module path element: "com1" disallowed as path element component on Windows`},
		{"module path aux", []string{"aux"}, nil, `name "aux" cannot be a Go module path element: "aux" disallowed as path element component on Windows`},
		{"existing BC", []string{"legacy"}, nil, "already exists"},
		{"collides: two imports", []string{"config"}, nil, `name "config" collides with an import in apps/rpc/app.go`},
		{"collides: a tool file sorting before the package", []string{"config"}, toolFile("aaa_generate.go"), `name "config" collides with an import in apps/rpc/app.go`},
		{"collides: a tool file sorting after the package", []string{"config"}, toolFile("zzz_generate.go"), `name "config" collides with an import in apps/rpc/app.go`},
		{"collides: a parameter declared twice", []string{"ledger"},
			handWrite("apps/rpc/app.go", "// new-bc:mount-param\n", "ledger int,\n// new-bc:mount-param\n"),
			`name "ledger" collides with a declaration in apps/rpc/app.go`},
		{"collides: a variable of a function literal", []string{"ledger", "--events"},
			handWrite("apps/worker/consumers.go", "func NewConsumers(\n", "var NewConsumers = func(\nledger int,\n"),
			`name "ledger" collides with a variable in apps/worker/consumers.go`},
		{"toolchain: init", []string{"init"}, nil, `name "init" cannot be a bounded context`},
		{"collides: standard library import", []string{"context", "--events"}, nil, `name "context" collides with an import in apps/rpc/app.go`},
		{"collides: a parameter", []string{"cfg"}, nil, `name "cfg" collides with a variable in apps/rpc/`},
		{"SQL reserved word", []string{"order"}, nil, `name "order" is a reserved word in PostgreSQL`},
		{"SQL reserved word, events", []string{"user", "--events"}, nil, `name "user" is a reserved word in PostgreSQL`},
		{"collides: a declaration", []string{"ledger"}, func(t *testing.T, root string) {
			write(t, root, "apps/rpc/helper_test.go", []byte("package main\n\nfunc ledger() {}\n"))
		}, `name "ledger" collides with a declaration in apps/rpc/helper_test.go`},
		{"toolchain: documentation", []string{"documentation"}, nil, `name "documentation" cannot be a bounded context`},
		{"toolchain: internal", []string{"internal"}, nil, `name "internal" cannot be a bounded context`},
		{"toolchain: vendor", []string{"vendor", "--events"}, nil, `name "vendor" cannot be a bounded context`},
		{"toolchain: testdata", []string{"testdata"}, nil, `name "testdata" cannot be a bounded context`},
		{"protoc-gen-go: descriptor", []string{"descriptor"}, nil, `name "descriptor" cannot be a bounded context`},
		{"protoc-gen-go: marshal", []string{"marshal"}, nil, `name "marshal" cannot be a bounded context`},
		{"protoc-gen-go: reset", []string{"reset"}, nil, `name "reset" cannot be a bounded context`},
		{"protoc-gen-go: unmarshal", []string{"unmarshal"}, nil, `name "unmarshal" cannot be a bounded context`},
		{"two templates, one file", []string{"errors"}, nil, `name "errors" collides with a generated file`},
		{"two templates, one file, events", []string{"events", "--events"}, nil, `name "events" collides with a generated file`},
		{"missing anchor", []string{"alpha"}, func(t *testing.T, root string) {
			write(t, root, "buf.gen.yaml", []byte(strings.ReplaceAll(read(t, root, "buf.gen.yaml"), "# new-bc:go-package", "# gone")))
		}, "not found"},
		{"duplicated anchor", []string{"alpha"}, func(t *testing.T, root string) {
			s := read(t, root, "apps/rpc/app.go")
			write(t, root, "apps/rpc/app.go", []byte(strings.Replace(s, "// new-bc:mount-elem", "// new-bc:mount-elem\n\t\t// new-bc:mount-elem", 1)))
		}, "twice"},
		{"unparsable go.mod", []string{"alpha"}, func(t *testing.T, root string) {
			write(t, root, "apps/migrate/go.mod", []byte("this is not a go.mod {{{"))
		}, "parse"},
		{"acceptance anchor missing", []string{"alpha"}, func(t *testing.T, root string) {
			s := read(t, root, "apps/rpc/acceptance_test.go")
			write(t, root, "apps/rpc/acceptance_test.go", []byte(strings.ReplaceAll(s, "// new-bc:acceptance", "// gone")))
		}, "not found"},
		{"events: worker anchor missing", []string{"alpha", "--events"}, func(t *testing.T, root string) {
			s := read(t, root, "apps/worker/poison.go")
			write(t, root, "apps/worker/poison.go", []byte(strings.ReplaceAll(s, "// new-bc:schemas", "// gone")))
		}, "not found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := repoCopy(t)
			if tc.damage != nil {
				tc.damage(t, root)
			}
			before := snapshot(t, root)

			code, stderr := gen(root, tc.args...)
			if code != 1 {
				t.Fatalf("exit %d, want 1 (stderr: %s)", code, stderr)
			}
			if !strings.Contains(stderr, tc.want) {
				t.Fatalf("stderr %q does not say %q", stderr, tc.want)
			}
			if strings.Contains(stderr, "example.com") {
				t.Fatalf("stderr %q shows the placeholder module path", stderr)
			}
			after := snapshot(t, root)
			if len(after) != len(before) {
				t.Fatalf("the tree has %d entries after, %d before", len(after), len(before))
			}
			for p, content := range before {
				if got, ok := after[p]; !ok || got != content {
					t.Fatalf("%s changed by a refused request", p)
				}
			}
		})
	}
}

// The templates use .Title both in the .proto files and to refer to what protoc-gen-go generates from
// them, so it has to be the name protoc-gen-go itself gives the message and the field <name>. The
// expected values are what protoc-gen-go emits for these names: it also capitalises a letter that
// follows a digit. v2ray, ipv4, com10 and lens only look like names Go refuses and stay accepted.
func TestTitleMatchesProtocGenGo(t *testing.T) {
	for _, tc := range []struct{ name, title string }{
		{"orders", "Orders"},
		{"w110demo", "W110Demo"},
		{"a1b2c3", "A1B2C3"},
		{"x9", "X9"},
		{"v2ray", "V2Ray"},
		{"ipv4", "Ipv4"},
		{"com10", "Com10"},
		{"lens", "Lens"},
		{"ordering", "Ordering"},
		{"payment", "Payment"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := repoCopy(t)
			if code, stderr := gen(root, tc.name, "--events"); code != 0 {
				t.Fatalf("exit %d: %s", code, stderr)
			}
			for file, message := range map[string]string{"entity.proto": tc.title, "event.proto": tc.title + "Created"} {
				rel := "protos/" + tc.name + "/v1/" + file
				if got, want := read(t, root, rel), "\nmessage "+message+" {"; !strings.Contains(got, want) {
					t.Errorf("%s has no %q:\n%s", rel, strings.TrimSpace(want), got)
				}
			}
		})
	}
}

// The collision rule is read off the tree, not listed: a name is refused once apps/ takes it. Files Go
// ignores by name do not count, files behind a build constraint do, and the checkout's path is taken
// literally.
func TestCollisionRuleFollowsTheTree(t *testing.T) {
	declare := func(file, header string) func(*testing.T, string) {
		return func(t *testing.T, root string) {
			write(t, root, "apps/rpc/"+file, []byte(header+"package main\n\nfunc ledger() {}\n"))
		}
	}
	for _, tc := range []struct {
		name     string
		checkout string // the name of the checkout directory, if it matters
		take     func(t *testing.T, root string)
		want     string // empty: accepted
	}{
		{name: "free"},
		{name: "taken by an import", take: func(t *testing.T, root string) {
			s := read(t, root, "apps/rpc/app.go")
			write(t, root, "apps/rpc/app.go", []byte(strings.Replace(s, "import (\n", "import (\n\tledger \"strings\"\n", 1)))
		}, want: `name "ledger" collides with an import in apps/rpc/app.go`},
		{name: "brackets in the checkout path, name taken", checkout: "repo[x]", take: declare("helper.go", ""),
			want: `name "ledger" collides with a declaration in apps/rpc/helper.go`},
		{name: "unclosed bracket in the checkout path, name free", checkout: "repo["},
		{name: "declared in a file Go ignores for its _", take: declare("_local.go", "")},
		{name: "declared in a file Go ignores for its dot", take: declare(".local.go", "")},
		{name: "declared behind a build constraint", take: declare("helper.go", "//go:build ignore\n\n"),
			want: `name "ledger" collides with a declaration in apps/rpc/helper.go`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := repoCopy(t)
			if tc.checkout != "" {
				moved := filepath.Join(t.TempDir(), tc.checkout)
				if err := os.Rename(root, moved); err != nil {
					t.Fatal(err)
				}
				root = moved
			}
			if tc.take != nil {
				tc.take(t, root)
			}
			before := snapshot(t, root)
			code, stderr := gen(root, "ledger")
			if tc.want == "" {
				if code != 0 {
					t.Fatalf("exit %d, want 0 (stderr: %s)", code, stderr)
				}
				return
			}
			if code != 1 || !strings.Contains(stderr, tc.want) {
				t.Fatalf("exit %d, want 1 and %q (stderr: %s)", code, tc.want, stderr)
			}
			if !maps.Equal(before, snapshot(t, root)) {
				t.Fatal("the refusal changed the tree")
			}
		})
	}
}

// goFiles leaves out names starting with _ or . and files not ending in .go, lists a symlink to a regular
// file, returns nothing for a directory that does not exist, and errors on one that cannot be read.
func TestGoFiles(t *testing.T) {
	root := t.TempDir()
	for _, rel := range []string{"d/a.go", "d/a_test.go", "d/_b.go", "d/.c.go", "d/e.txt", "d/sub.go/f.go", "linked"} {
		write(t, root, rel, nil)
	}
	if err := os.Symlink(filepath.Join(root, "linked"), filepath.Join(root, "d", "g.go")); err != nil {
		t.Fatal(err)
	}
	for dir, want := range map[string][]string{"d": {"a.go", "a_test.go", "g.go"}, "absent": nil} {
		if got, err := goFiles(filepath.Join(root, dir)); err != nil || !slices.Equal(got, want) {
			t.Errorf("%s: got %q, %v; want %q", dir, got, err, want)
		}
	}
	if _, err := goFiles(filepath.Join(root, "linked")); err == nil {
		t.Error("a file read as a directory: no error")
	}
}

// task rename accepts a module prefix with no dot in its first element, so the name check must not
// judge the whole module path.
func TestModulePrefixWithoutDot(t *testing.T) {
	root := repoCopy(t)
	for _, rel := range sharedFiles {
		write(t, root, rel, []byte(strings.ReplaceAll(read(t, root, rel), "github.com/blackhorseya/x-monorepo", "myorg/repo")))
	}
	if code, stderr := gen(root, "orders"); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if got := read(t, root, "pkgs/orders/go.mod"); !strings.HasPrefix(got, "module myorg/repo/pkgs/orders\n") {
		t.Fatalf("pkgs/orders/go.mod:\n%s", got)
	}
}

func TestUsageErrors(t *testing.T) {
	root := repoCopy(t)
	for _, args := range [][]string{nil, {"a", "b"}, {"--nope", "a"}} {
		if code, _ := gen(root, args...); code != 2 {
			t.Fatalf("newbc %v exit %d, want 2", args, code)
		}
	}
}

// One BC without events, then a second one with: each shared file gets one entry per BC, the anchors
// stay (exactly once) for the next one, and the worker is untouched until a BC consumes events.
func TestGenerateTwoBCs(t *testing.T) {
	root := repoCopy(t)
	workerBefore := map[string]string{}
	for _, f := range []string{"apps/worker/go.mod", "apps/worker/wire.go", "apps/worker/consumers.go", "apps/worker/poison.go"} {
		workerBefore[f] = read(t, root, f)
	}

	if code, stderr := gen(root, "alpha"); code != 0 {
		t.Fatalf("alpha: exit %d: %s", code, stderr)
	}
	for f, want := range workerBefore {
		if read(t, root, f) != want {
			t.Fatalf("%s changed by a BC that consumes no events", f)
		}
	}
	for _, f := range []string{"pkgs/alpha/provider.go", "pkgs/alpha/go.mod", "protos/alpha/v1/service.proto", "pkgs/alpha/infra/postgres/migrations/0001_alpha.up.sql"} {
		if _, err := os.Stat(filepath.Join(root, f)); err != nil {
			t.Fatalf("missing %s: %v", f, err)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "pkgs/alpha/adapters/consumer")); err == nil {
		t.Fatal("a BC without --events has a consumer")
	}

	if code, stderr := gen(root, "beta", "--events"); code != 0 {
		t.Fatalf("beta: exit %d: %s", code, stderr)
	}
	// Each BC brings its own acceptance: a zh-TW feature and the steps that register it; only an events BC has the @worker scenario.
	for _, bc := range []string{"alpha", "beta"} {
		for _, f := range []string{"pkgs/" + bc + "/acceptance/acceptance.go", "pkgs/" + bc + "/acceptance/features/" + bc + ".feature"} {
			if _, err := os.Stat(filepath.Join(root, f)); err != nil {
				t.Fatalf("missing %s: %v", f, err)
			}
		}
		feature := read(t, root, "pkgs/"+bc+"/acceptance/features/"+bc+".feature")
		if !strings.HasPrefix(feature, "# language: zh-TW\n") {
			t.Errorf("%s feature does not start with the zh-TW language line:\n%s", bc, feature)
		}
		if got, want := strings.Contains(feature, "@worker"), bc == "beta"; got != want {
			t.Errorf("%s feature has @worker = %v, want %v:\n%s", bc, got, want, feature)
		}
	}
	for _, f := range []string{"pkgs/beta/adapters/consumer/handler.go", "pkgs/beta/infra/postgres/migrations/0003_inbox.up.sql", "protos/beta/v1/event.proto"} {
		if _, err := os.Stat(filepath.Join(root, f)); err != nil {
			t.Fatalf("missing %s: %v", f, err)
		}
	}

	for file, wants := range map[string][]string{
		"go.work":                  {"./pkgs/alpha", "./pkgs/beta"},
		"buf.gen.yaml":             {"path: alpha/v1", "path: beta/v1"},
		"apps/rpc/wire.go":         {"alpha.ProviderSet,", "beta.ProviderSet,", "eventbus.ProvidePublisher,"},
		"apps/rpc/app.go":          {"alpha alpha.RPC,", "beta beta.RPC,", "server.Mount(alpha),", "server.Mount(beta),"},
		"apps/migrate/main.go":     {"alphapg.Migration(),", "betapg.Migration(),"},
		"apps/worker/wire.go":      {"beta.ProviderSet,", "usecasex.NewRecorder,"},
		"apps/worker/consumers.go": {"betaSubs beta.Subscriptions,", "{schema: beta.Schema, subs: betaSubs},"},
		"apps/worker/poison.go":    {"beta.Schema,"},
		"apps/rpc/acceptance_test.go": {`{bc: "alpha", register: alphaacceptance.Register},`, `{bc: "beta", register: betaacceptance.Register},`,
			`alphaacceptance "github.com/blackhorseya/x-monorepo/pkgs/alpha/acceptance"`, `betaacceptance "github.com/blackhorseya/x-monorepo/pkgs/beta/acceptance"`},
		"apps/rpc/go.mod":     {"pkgs/alpha => ../../pkgs/alpha", "pkgs/beta => ../../pkgs/beta"},
		"apps/migrate/go.mod": {"pkgs/alpha => ../../pkgs/alpha", "pkgs/beta => ../../pkgs/beta"},
		"apps/worker/go.mod":  {"pkgs/beta => ../../pkgs/beta"},
	} {
		got := read(t, root, file)
		for _, want := range wants {
			if !strings.Contains(strings.Join(strings.Fields(got), " "), strings.Join(strings.Fields(want), " ")) && !strings.Contains(got, want) {
				t.Errorf("%s lacks %q:\n%s", file, want, got)
			}
		}
	}
	// The template's rpc wires no metrics recorder; the first BC brings it, and the second does not repeat it.
	rpcWire := read(t, root, "apps/rpc/wire.go")
	if n := strings.Count(rpcWire, "usecasex.NewRecorder,"); n != 1 {
		t.Errorf("apps/rpc/wire.go has usecasex.NewRecorder %d times after two BCs, want once:\n%s", n, rpcWire)
	}
	if !strings.Contains(rpcWire, `"github.com/blackhorseya/x-monorepo/pkgs/platform/usecasex"`) {
		t.Errorf("apps/rpc/wire.go does not import usecasex:\n%s", rpcWire)
	}
	if strings.Contains(read(t, root, "apps/worker/poison.go"), "alpha.Schema") {
		t.Error("worker lists the schema of a BC that consumes no events")
	}
	for file, anchor := range map[string]string{
		"apps/rpc/wire.go": "// new-bc:rpc-providers", "apps/rpc/app.go": "// new-bc:mount-elem", "buf.gen.yaml": "# new-bc:go-package",
		"apps/migrate/main.go": "// new-bc:migration", "apps/worker/wire.go": "// new-bc:worker-providers",
		"apps/worker/consumers.go": "// new-bc:consumer-elem", "apps/worker/poison.go": "// new-bc:schemas",
		"apps/rpc/acceptance_test.go": "// new-bc:acceptance",
	} {
		if n := strings.Count(read(t, root, file), anchor); n != 1 {
			t.Errorf("%s has the anchor %q %d times after two BCs, want once", file, anchor, n)
		}
	}
}

// Every BC's steps live in one scenario context, so a step text must match one definition: it carries its BC's name, and
// no step of a feature matches a definition of another BC. Two events BCs and a plain one, generated one after the other,
// is the case that shared a text (the @worker step) before.
func TestStepsAreUniquePerBC(t *testing.T) {
	root := repoCopy(t)
	bcs := []string{"alpha", "beta", "gamma"}
	for i, bc := range bcs {
		args := []string{bc}
		if i != 0 { // alpha has no events; beta and gamma both do
			args = append(args, "--events")
		}
		if code, stderr := gen(root, args...); code != 0 {
			t.Fatalf("%s: exit %d: %s", bc, code, stderr)
		}
	}

	stepDef := regexp.MustCompile("sc\\.Step\\(`([^`]+)`")
	defs := map[string][]*regexp.Regexp{} // bc -> its step definitions
	for _, bc := range bcs {
		src := read(t, root, "pkgs/"+bc+"/acceptance/acceptance.go")
		found := stepDef.FindAllStringSubmatch(src, -1)
		if len(found) == 0 {
			t.Fatalf("%s: no step definition found in acceptance.go", bc)
		}
		for _, m := range found {
			if !strings.Contains(m[1], bc) {
				t.Errorf("%s: step %q does not carry the BC name", bc, m[1])
			}
			defs[bc] = append(defs[bc], regexp.MustCompile(m[1]))
		}
	}

	keyword := regexp.MustCompile(`^\s*(假如|當|那麼|而且|但是) (.+)$`)
	for _, bc := range bcs {
		feature := read(t, root, "pkgs/"+bc+"/acceptance/features/"+bc+".feature")
		for _, line := range strings.Split(feature, "\n") {
			m := keyword.FindStringSubmatch(line)
			if m == nil {
				continue
			}
			text := m[2]
			for other, rs := range defs {
				for _, r := range rs {
					if r.MatchString(text) && other != bc {
						t.Errorf("a step of %s.feature, %q, also matches %s's definition %q (ambiguous in one scenario context)", bc, text, other, r)
					}
				}
			}
		}
	}
}
