package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/go-viper/mapstructure/v2"
	"github.com/spf13/viper"
	"go.yaml.in/yaml/v3"
)

// This file keeps secrets and ordinary settings apart. Two rules govern it.
//
//   - A file is judged by the nodes it spells, found by walking it against the schema (the AppConfig
//     struct), not by what is left after the files and env are merged: env can overwrite a node with a
//     valid value, and the refusal must not disappear with it.
//   - An error is built from schema constants and counts only. A name or a value found in a file is data
//     from outside: a key under a secret field can be the secret itself. So no error carries a string
//     from a file, and nothing here wraps a parser's or decoder's error.

// schemaNode is one key of AppConfig as the YAML spells it (lower case, dotted).
type schemaNode struct {
	secret  bool // the field is tagged secret:"true"
	section bool // the field is a struct: its keys are nested under it
}

// schema is every key of AppConfig, derived from the struct and its mapstructure / secret tags.
func schema() map[string]schemaNode {
	nodes := map[string]schemaNode{}
	var walk func(rt reflect.Type, prefix string)
	walk = func(rt reflect.Type, prefix string) {
		for i := range rt.NumField() {
			f := rt.Field(i)
			name, _, _ := strings.Cut(f.Tag.Get("mapstructure"), ",")
			if name == "" || name == "-" {
				continue
			}
			key := prefix + name
			section := f.Type.Kind() == reflect.Struct
			nodes[key] = schemaNode{secret: f.Tag.Get("secret") == "true", section: section}
			if section {
				walk(f.Type, key+".")
			}
		}
	}
	walk(reflect.TypeFor[AppConfig](), "")

	return nodes
}

// SecretKeys is the set of dotted keys (lower case) of the AppConfig fields tagged `secret:"true"`. It is
// derived from the struct on every call and written nowhere else.
func SecretKeys() map[string]bool {
	keys := map[string]bool{}
	for k, n := range schema() {
		if n.secret {
			keys[k] = true
		}
	}

	return keys
}

// shape is what a node holds.
type shape string

const (
	shapeScalar shape = "a single value"
	shapeNull   shape = "null"
	shapeMap    shape = "a mapping"
	shapeList   shape = "a list"
)

// scan is what one file spells, against the schema.
type scan struct {
	secrets map[string]shape // secret key → shape of the node found there (any node at all counts)
	known   map[string]bool  // known keys that are not secret (a section holding a scalar, a null section included)
	unknown map[string]int   // schema path (or "" = top level) → how many unrecognised keys sit under it

	// Occurrences, counted per canonical schema path, so that the answer depends on what the file spells and never on the
	// order its mapping is walked in: ends[p] is how many entries finish at p (a nested key, a flat key, either case);
	// passes[p] is how many flat keys run through p on their way to a deeper path.
	ends   map[string]int
	passes map[string]int
}

// repeated is the schema paths the file spells more than once: two entries finishing there, or one finishing there while
// a flat key also runs through it ("redis: {}" next to "redis.url": x). Which spelling a later step would see is not
// defined for such a path, so none of them is used.
func (sc *scan) repeated() map[string]bool {
	out := map[string]bool{}
	for p, n := range sc.ends {
		if n >= 2 || (n >= 1 && sc.passes[p] >= 1) {
			out[p] = true
		}
	}

	return out
}

// The classes a file can be refused in before its keys are looked at. They are constants: the parser's own message
// quotes the text it stops at, and an anchor's name is a string from the file too.
var (
	errNotYAML    = errors.New("not a YAML document (the parser's message is withheld: it quotes values)")
	errNotMap     = errors.New("not a YAML mapping")
	errMultiDoc   = errors.New("holds more than one YAML document")
	errYAMLBeyond = errors.New("uses YAML beyond plain mappings, lists and scalars")
)

// scanFile reads one file on its own (no defaults, no env, no other file) and walks it against the schema.
//
// The file has to be plain YAML: one document, and no anchor, alias or merge key. The parser applies a merge and
// resolves an alias before the result can be looked at, and it reads only the first document, so a check made on the
// parsed result would be a check of something other than what the file says. Both are refused here, on the node tree
// and before any key is looked at; after that the parsed value is exactly what the file spells.
//
// Keys are lower-cased; a dotted key spelled flat is the same node as the nested spelling. The error is one of the
// classes above.
func scanFile(data []byte) (*scan, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return newScan(), nil // an empty file, or only comments
		}

		return nil, errNotYAML
	}
	var next yaml.Node
	switch err := dec.Decode(&next); {
	case err == nil:
		return nil, errMultiDoc
	case !errors.Is(err, io.EOF):
		return nil, errNotYAML
	}
	if !plainOnly(&doc, true) {
		return nil, errYAMLBeyond
	}
	// Validity only (a duplicate key, a value the parser rejects): what is walked below is the node tree, never the
	// decoded value, because decoding changes what a key says (a !!binary key becomes the string it encodes).
	var check any
	if err := doc.Decode(&check); err != nil {
		return nil, errNotYAML
	}
	sc := newScan()
	if len(doc.Content) != 1 {
		return sc, nil
	}
	root := doc.Content[0]
	if root.Kind == yaml.ScalarNode && root.Tag == "!!null" {
		return sc, nil // a document with nothing in it
	}
	pairs, ok := nodePairs(root)
	if !ok {
		return nil, errNotMap
	}
	sc.walk(schema(), "", pairs)

	return sc, nil
}

func newScan() *scan {
	return &scan{secrets: map[string]shape{}, known: map[string]bool{}, unknown: map[string]int{}, ends: map[string]int{}, passes: map[string]int{}}
}

// allowedTags is every tag a node may resolve to. Anything else (!!binary, !!merge, a custom tag ...) is a syntax whose
// parsed value is not the text in the file.
var allowedTags = map[string]bool{
	"!!map": true, "!!seq": true, "!!str": true, "!!int": true, "!!float": true,
	"!!bool": true, "!!null": true, "!!timestamp": true,
}

// plainOnly is the allow-list a file has to satisfy, node by node: a document (the root only), a mapping, a sequence
// or a scalar; no anchor; no tag written in the file (`!x`, `!!str`, `!!binary` ...); a resolved tag in allowedTags.
// An alias node is not one of the allowed kinds, and a merge key resolves to !!merge, so neither needs a rule of its own.
func plainOnly(n *yaml.Node, root bool) bool {
	switch n.Kind {
	case yaml.DocumentNode:
		if !root {
			return false
		}
	case yaml.MappingNode, yaml.SequenceNode, yaml.ScalarNode:
	default:
		return false
	}
	if n.Anchor != "" || n.Style&yaml.TaggedStyle != 0 {
		return false
	}
	if n.Kind != yaml.DocumentNode && !allowedTags[n.Tag] {
		return false
	}

	return !slices.ContainsFunc(n.Content, func(c *yaml.Node) bool { return !plainOnly(c, false) })
}

// nodePair is one entry of a YAML mapping, as nodes.
type nodePair struct{ key, val *yaml.Node }

// nodePairs is the entries of a mapping node.
func nodePairs(n *yaml.Node) ([]nodePair, bool) {
	if n.Kind != yaml.MappingNode {
		return nil, false
	}
	out := make([]nodePair, 0, len(n.Content)/2)
	for i := 0; i+1 < len(n.Content); i += 2 {
		out = append(out, nodePair{n.Content[i], n.Content[i+1]})
	}

	return out, true
}

func shapeOf(n *yaml.Node) shape {
	switch n.Kind {
	case yaml.MappingNode:
		return shapeMap
	case yaml.SequenceNode:
		return shapeList
	case yaml.ScalarNode:
		if n.Tag == "!!null" {
			return shapeNull
		}
	}

	return shapeScalar
}

func (sc *scan) walk(nodes map[string]schemaNode, prefix string, entries []nodePair) {
	for _, e := range entries {
		if e.key.Kind != yaml.ScalarNode {
			sc.unknown[prefix]++ // a key that is a list or a mapping names nothing

			continue
		}
		raw := e.key.Value // the text in the file; the whitelist has kept it from being a tagged or encoded form
		cur := prefix
		skip := false
		segs := strings.Split(strings.ToLower(raw), ".")
		for i, seg := range segs {
			if nodes[cur].secret { // a node spelled under a secret key: a mapping where a value belongs
				sc.secrets[cur] = shapeMap
				sc.passes[cur]++
				skip = true

				break
			}
			next := seg
			if cur != "" {
				next = cur + "." + seg
			}
			if _, known := nodes[next]; !known {
				sc.unknown[cur]++
				skip = true

				break
			}
			cur = next
			if i < len(segs)-1 {
				sc.passes[cur]++
			}
		}
		if skip {
			continue
		}
		sc.ends[cur]++
		n := nodes[cur]
		switch {
		case n.secret:
			if _, seen := sc.secrets[cur]; !seen { // a second spelling is refused through repeated(), whatever it holds
				sc.secrets[cur] = shapeOf(e.val)
			}
		case n.section:
			if sub, isMap := nodePairs(e.val); isMap {
				sc.walk(nodes, cur, sub)
			} else {
				sc.known[cur] = true // null or a scalar where a section belongs
			}
		default:
			sc.known[cur] = true
		}
	}
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	return keys
}

// refuseSecretsInBase fails when the base file has a node at any secret key, whatever it holds: a value, an empty
// string, null, a mapping, a list. Only the file is looked at. path "" is no file. A base file that does not
// parse was already reported by the viper that read it.
func refuseSecretsInBase(path string) error {
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read config file %s: %w", path, err)
	}
	sc, err := scanFile(data)
	if err != nil {
		return fmt.Errorf("read config file %s: %w", path, err)
	}
	if len(sc.secrets) == 0 {
		return nil
	}

	return fmt.Errorf("%s sets secret key(s) %s: a secret does not belong in the base config file. Move them to the overlay file "+
		"named by %s (locally configs/local.secrets.yaml, seeded from configs/secrets.example.yaml by `task config`), or set the "+
		"APP_<SECTION>_<KEY> env var",
		path, strings.Join(sortedKeys(sc.secrets), ", "), OverlayEnv)
}

// mergeOverlay reads the overlay and merges it over what v holds. The overlay holds secret keys, each a single
// value, and nothing else. Its errors name the file (the path comes from the env var, not from a file) and
// otherwise only schema keys, shape classes and counts.
func mergeOverlay(v *viper.Viper, path string) error {
	prefix := OverlayEnv + "=" + path + ": "
	data, err := os.ReadFile(path) // follows symlinks: a Secrets Store CSI mount is a symlink chain
	if err != nil {
		class := "cannot be read"
		switch {
		case errors.Is(err, os.ErrNotExist):
			class = "does not exist"
		case errors.Is(err, os.ErrPermission):
			class = "is not readable (permission denied)"
		}

		return errors.New(prefix + "the file " + class)
	}
	sc, err := scanFile(data)
	if err != nil {
		return errors.New(prefix + err.Error())
	}
	var problems []string
	if known := sortedKeys(sc.known); len(known) > 0 {
		problems = append(problems, "keys that are not secret keys: "+strings.Join(known, ", "))
	}
	if n := len(sc.unknown); n > 0 {
		var where []string
		total := 0
		for _, parent := range sortedKeys(sc.unknown) {
			total += sc.unknown[parent]
			if parent == "" {
				where = append(where, "the top level")
			} else {
				where = append(where, parent)
			}
		}
		problems = append(problems, strconv.Itoa(total)+" unrecognised key(s) under "+strings.Join(where, ", ")+" (names withheld)")
	}
	if rep := sortedKeys(sc.repeated()); len(rep) > 0 {
		problems = append(problems, "spelled more than once: "+strings.Join(rep, ", "))
	}
	repeated := sc.repeated()
	var bad []string
	for _, k := range sortedKeys(sc.secrets) {
		if sc.secrets[k] != shapeScalar && !repeated[k] { // a repeated key is reported as repeated only: its shape depends on which spelling came first
			bad = append(bad, k+" is "+string(sc.secrets[k]))
		}
	}
	if len(bad) > 0 {
		problems = append(problems, "secret keys must hold a single value: "+strings.Join(bad, ", "))
	}
	if len(problems) > 0 {
		return errors.New(prefix + "only secret keys, each a single value, may be set here; " + strings.Join(problems, "; ") +
			" (secret keys: " + strings.Join(sortedKeys(SecretKeys()), ", ") + ")")
	}
	if err := v.MergeConfig(bytes.NewReader(data)); err != nil {
		return errors.New(prefix + "cannot be merged (the parser's message is withheld: it quotes values)")
	}

	return nil
}

// decodeError reports a failed decode by the schema keys it failed on and a count of anything else. The decoder's
// text quotes the value that did not fit, and a value can be a secret from the overlay or from env.
func decodeError(err error) error {
	nodes := schema()
	seen := map[string]bool{}
	other := 0
	for _, name := range decodeKeys(err) {
		if _, ok := nodes[strings.ToLower(name)]; ok {
			seen[strings.ToLower(name)] = true
		} else {
			other++
		}
	}
	msg := "decode config: wrong type or format"
	if len(seen) > 0 {
		msg += " for " + strings.Join(sortedKeys(seen), ", ")
	}
	if other > 0 {
		msg += " (and " + strconv.Itoa(other) + " other key(s), names withheld)"
	}

	return errors.New(msg + " (the decoder's message is withheld: it quotes values)")
}

// decodeKeys is the field names of the innermost decode errors in err, which mapstructure joins.
func decodeKeys(err error) []string {
	var keys []string
	if joined, ok := err.(interface{ Unwrap() []error }); ok { //nolint:errorlint // a joined error is walked, not matched
		for _, e := range joined.Unwrap() {
			keys = append(keys, decodeKeys(e)...)
		}

		return keys
	}
	var de *mapstructure.DecodeError
	if !errors.As(err, &de) {
		return nil
	}
	if inner := decodeKeys(de.Unwrap()); len(inner) > 0 {
		return inner
	}

	return []string{de.Name()}
}
