package graph

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/parser"
	"go/scanner"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// References answer "who uses X" with the line that does, which the graph's
// edges (no call-site positions) cannot. Sources are scanned at query time with
// comments and strings blanked, and the graph and imports decide which
// definition each hit belongs to.

// RefLine is one line that references the target.
type RefLine struct {
	File string `json:"file"`
	Line int    `json:"line,omitempty"`
	Text string `json:"text,omitempty"`
	// Def is the 1-based definition the hit belongs to, 0 when it cannot be told.
	Def int `json:"def,omitempty"`
	// Sure is false when only the name matches.
	Sure bool `json:"sure"`
	// More counts further lines of the same file (package targets print one per file).
	More int `json:"more,omitempty"`

	name string
}

// RefsOptions bounds and pages a references answer.
type RefsOptions struct {
	Limit  int // lines per page
	Offset int
	Budget int // hard cap in tokens
	JSON   bool
}

// Defaults for RefsOptions fields left at zero.
const (
	DefaultRefsLimit  = 40
	DefaultRefsBudget = 1500
	refTextMax        = 100
)

type refDef struct {
	node int
	dir  string
}

type refScan struct {
	g       *SymGraph
	root    string
	gomods  map[string]string
	imports map[int]map[int]bool // file node -> imported file nodes
	fileID  map[string]int
	defs    map[string][]refDef // every definition of each wanted name
	defLine map[string]bool     // "file\x00line\x00name" of definitions
	pkgName map[string]string   // Go directory -> package clause
}

// Refs lists the source lines referencing a symbol (name, Type.Method or
// file::name), or the files using a file or package.
func (g *SymGraph) Refs(root, target string, o RefsOptions) (string, error) {
	if o.Limit <= 0 {
		o.Limit = DefaultRefsLimit
	}
	if o.Budget <= 0 {
		o.Budget = DefaultRefsBudget
	}
	o.Offset = max(o.Offset, 0)
	t := cleanTarget(target)
	if ids := g.refSymbols(t); len(ids) > 0 {
		return g.symbolRefs(root, t, ids, o), nil
	}
	if files, label, also := g.importTargets(t); len(files) > 0 {
		return g.packageRefs(root, t, label, also, files, o), nil
	}
	return "", fmt.Errorf("no symbol, file or package matches %q", target)
}

// refSymbols matches exact IDs and names only: a fuzzy match would answer about
// a different symbol without saying so.
func (g *SymGraph) refSymbols(q string) []int {
	if i, ok := g.byID[q]; ok && g.Nodes[i].Kind != KindFile {
		return []int{i}
	}
	if m := g.byName[q]; len(m) > 0 {
		return m
	}
	name := q
	if i := strings.LastIndexAny(q, ".:"); i >= 0 {
		name = q[i+1:]
	}
	var out []int
	for _, i := range g.byName[name] {
		id := g.Nodes[i].ID
		if strings.HasSuffix(id, "::"+q) || strings.HasSuffix(id, "."+q) {
			out = append(out, i)
		}
	}
	return out
}

func (g *SymGraph) newRefScan(root string, names map[string]bool) *refScan {
	s := &refScan{g: g, root: root, imports: map[int]map[int]bool{}, fileID: map[string]int{},
		defs: map[string][]refDef{}, defLine: map[string]bool{}, pkgName: map[string]string{}}
	var files []string
	for i := range g.Nodes {
		n := &g.Nodes[i]
		if n.Kind == KindFile {
			s.fileID[n.File] = i
			files = append(files, n.File)
			continue
		}
		if names[n.Name] {
			s.defs[n.Name] = append(s.defs[n.Name], refDef{i, path.Dir(n.File)})
			s.defLine[fmt.Sprintf("%s\x00%d\x00%s", n.File, n.Line, n.Name)] = true
		}
	}
	for _, e := range g.Edges {
		if e.Kind == EdgeImports {
			from := s.fileID[g.Nodes[e.From].File]
			if s.imports[from] == nil {
				s.imports[from] = map[int]bool{}
			}
			s.imports[from][e.To] = true
		}
	}
	s.gomods = DiscoverGoModules(root, files)
	return s
}

func refFamily(lang string) string {
	switch lang {
	case "typescript", "tsx", "javascript", "vue", "svelte":
		return "ecma"
	case "java", "kotlin", "scala":
		return "jvm"
	case "c", "cpp":
		return "c"
	}
	return lang
}

func maskLang(lang string) string {
	switch lang {
	case "ruby", "elixir", "python":
		return "python" // hash comments
	}
	return lang
}

// maskGo blanks comments and literals with the Go scanner, which knows that a
// backslash does not escape inside a raw string.
func maskGo(src []byte) []byte {
	out := bytes.Clone(src)
	fset := token.NewFileSet()
	file := fset.AddFile("", fset.Base(), len(src))
	var sc scanner.Scanner
	sc.Init(file, src, nil, scanner.ScanComments)
	for {
		pos, tok, lit := sc.Scan()
		switch tok {
		case token.EOF:
			return out
		case token.COMMENT, token.STRING, token.CHAR:
			off := file.Offset(pos)
			for i := off; i < min(off+len(lit), len(out)); i++ {
				if out[i] != '\n' {
					out[i] = ' '
				}
			}
		}
	}
}

func isWordByte(c byte) bool {
	return c == '_' || c >= utf8.RuneSelf || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// identAt returns the start offsets of name as a whole identifier in line.
func identAt(line []byte, name string) []int {
	var out []int
	for i := 0; ; {
		j := bytes.Index(line[i:], []byte(name))
		if j < 0 {
			return out
		}
		a, b := i+j, i+j+len(name)
		if (a == 0 || !isWordByte(line[a-1])) && (b == len(line) || !isWordByte(line[b])) {
			out = append(out, a)
		}
		i = b
	}
}

// qualifier returns what precedes "." before offset a: dotted is false for a
// bare identifier, and q is empty when the receiver is an expression.
func qualifier(line []byte, a int) (q string, dotted bool) {
	if a == 0 || line[a-1] != '.' || (a > 1 && line[a-2] == '.') {
		return "", false
	}
	b := a - 1
	i := b
	for i > 0 && isWordByte(line[i-1]) {
		i--
	}
	if i > 0 && line[i-1] == '.' {
		return "", true // x.field.Name is a value, never a package alias
	}
	return string(line[i:b]), true
}

// goDir resolves a Go import path to a directory of this repo.
func (s *refScan) goDir(spec string) (string, bool) {
	// The longest module wins, since a nested module shares its parent's prefix.
	for p := spec; p != "." && p != "/"; p = path.Dir(p) {
		if dir, ok := s.gomods[p]; ok {
			return path.Join(dir, strings.TrimPrefix(spec, p)), true
		}
	}
	return "", false
}

// goImports maps the names a file's imports are used by to their paths, and
// lists the directories of its dot imports.
func (s *refScan) goImports(file string, src []byte) (alias map[string]string, dot []string) {
	alias = map[string]string{}
	f, _ := parser.ParseFile(token.NewFileSet(), file, src, parser.ImportsOnly)
	if f == nil {
		return alias, nil
	}
	for _, imp := range f.Imports {
		spec, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		dir, local := s.goDir(spec)
		switch {
		case imp.Name != nil && imp.Name.Name == ".":
			if local {
				dot = append(dot, dir)
			}
		case imp.Name != nil:
			alias[imp.Name.Name] = spec
		case local:
			// The package clause, not the path, names it (".../x-go/v2" may be package x).
			alias[s.packageName(dir)] = spec
		default:
			alias[path.Base(spec)] = spec
		}
	}
	return alias, dot
}

func (s *refScan) packageName(dir string) string {
	if n, ok := s.pkgName[dir]; ok {
		return n
	}
	name := path.Base(dir)
	matches, _ := filepath.Glob(filepath.Join(s.root, filepath.FromSlash(dir), "*.go"))
	for _, m := range matches {
		if strings.HasSuffix(m, "_test.go") {
			continue
		}
		if f, err := parser.ParseFile(token.NewFileSet(), m, nil, parser.PackageClauseOnly); err == nil {
			name = f.Name.Name
			break
		}
	}
	s.pkgName[dir] = name
	return name
}

// calls reports whether the graph has a confident edge to def from a symbol
// that spans the line.
func (s *refScan) calls(def int, file string, line int) bool {
	for _, ei := range s.g.in[def] {
		e := s.g.Edges[ei]
		n := &s.g.Nodes[e.From]
		if e.Kind == EdgeCalls && e.Score >= 0.9 && n.File == file && n.Line <= line && line <= n.End {
			return true
		}
	}
	return false
}

// attribute decides which of the definitions of name a hit refers to. use is
// false when the hit cannot be any of them; idx is -1 when it cannot be told.
func (s *refScan) attribute(f int, lang string, goAlias map[string]string, dot []string, line []byte, a, n int, name string) (idx int, sure, use bool) {
	file := s.g.Nodes[f].File
	defs := s.defs[name]
	var cand []int
	for i, d := range defs {
		if refFamily(s.g.Nodes[d.node].Lang) == refFamily(lang) {
			cand = append(cand, i)
		}
	}
	if len(cand) == 0 {
		return -1, false, false
	}
	q, dotted := qualifier(line, a)
	isMethod := func(i int) bool { return s.g.Nodes[defs[i].node].Kind == KindMethod }
	only := func(keep func(int) bool) []int {
		var out []int
		for _, i := range cand {
			if keep(i) {
				out = append(out, i)
			}
		}
		return out
	}
	one := func(m []int) (int, bool, bool) {
		if len(m) == 1 {
			return m[0], true, true
		}
		return -1, false, len(m) > 1
	}
	// A method is certain only when the graph saw the call or nothing else shares the name.
	method := func(m []int) (int, bool, bool) {
		for _, i := range m {
			if s.calls(defs[i].node, file, n) {
				return i, true, true
			}
		}
		if len(m) == 1 {
			return m[0], false, true
		}
		return -1, false, len(m) > 1
	}

	if lang == "go" {
		dir := path.Dir(file)
		if spec, ok := goAlias[q]; ok && dotted {
			d, local := s.goDir(spec)
			if !local {
				return -1, false, false
			}
			return one(only(func(i int) bool { return defs[i].dir == d && !isMethod(i) }))
		}
		if dotted {
			return method(only(isMethod))
		}
		if m := only(func(i int) bool { return !isMethod(i) && defs[i].dir == dir }); len(m) > 0 {
			return one(m)
		}
		return one(only(func(i int) bool {
			for _, d := range dot {
				if !isMethod(i) && defs[i].dir == d {
					return true
				}
			}
			return false
		}))
	}

	if m := only(func(i int) bool { return s.g.Nodes[defs[i].node].File == file }); len(m) == 1 && !isMethod(m[0]) {
		return m[0], true, true
	}
	linked := only(func(i int) bool {
		t := s.fileID[s.g.Nodes[defs[i].node].File]
		return s.imports[f][t] || refFamily(lang) == "jvm" && defs[i].dir == path.Dir(file)
	})
	if m := only(isMethod); len(m) == len(cand) {
		if len(linked) > 0 {
			return method(linked)
		}
		return method(cand)
	}
	if len(linked) == 1 {
		return linked[0], true, true
	}
	if len(cand) == 1 {
		return cand[0], false, true
	}
	return -1, false, true
}

// scan returns every referencing line of the wanted names, in file and line order.
func (s *refScan) scan(skip map[string]bool) []RefLine {
	var files []string
	for f := range s.fileID {
		if !skip[f] {
			files = append(files, f)
		}
	}
	sort.Strings(files)
	names := make([]string, 0, len(s.defs))
	for n := range s.defs {
		names = append(names, n)
	}
	sort.Strings(names)
	var out []RefLine
	for _, f := range files {
		src, err := os.ReadFile(filepath.Join(s.root, filepath.FromSlash(f)))
		if err != nil {
			continue
		}
		var present []string
		for _, n := range names {
			if bytes.Contains(src, []byte(n)) {
				present = append(present, n)
			}
		}
		if len(present) == 0 {
			continue
		}
		id := s.fileID[f]
		lang := s.g.Nodes[id].Lang
		var goAlias map[string]string
		var dot []string
		if lang == "go" {
			goAlias, dot = s.goImports(f, src)
		}
		orig := bytes.Split(src, []byte("\n"))
		var masked []byte
		if lang == "go" {
			masked = maskGo(src)
		} else {
			masked = stripNoise(src, maskLang(lang))
		}
		for ln, line := range bytes.Split(masked, []byte("\n")) {
			var best *RefLine
			for _, name := range present {
				at := identAt(line, name)
				// The first occurrence on a definition line is the definition;
				// later ones are uses (type X = pkg.X).
				if len(at) > 0 && s.defLine[fmt.Sprintf("%s\x00%d\x00%s", f, ln+1, name)] {
					at = at[1:]
				}
				for _, a := range at {
					idx, sure, use := s.attribute(id, lang, goAlias, dot, line, a, ln+1, name)
					if use && (best == nil || sure && !best.Sure) {
						best = &RefLine{File: f, Line: ln + 1, Text: refText(orig[ln]), Def: idx + 1, Sure: sure, name: name}
					}
				}
			}
			if best != nil {
				out = append(out, *best)
			}
		}
	}
	return out
}

func refText(line []byte) string {
	t := strings.TrimSpace(string(line))
	if len(t) > refTextMax {
		cut := refTextMax
		for cut > 0 && !utf8.RuneStart(t[cut]) {
			cut--
		}
		t = t[:cut] + "..."
	}
	return t
}

func (g *SymGraph) symbolRefs(root, q string, ids []int, o RefsOptions) string {
	want := map[int]bool{}
	names := map[string]bool{}
	for _, i := range ids {
		want[i] = true
		names[g.Nodes[i].Name] = true
	}
	s := g.newRefScan(root, names)
	// Every definition of the name competes for a hit; only wanted ones are listed.
	number := map[int]int{} // node -> label in the header
	for k, i := range ids {
		number[i] = k + 1
	}
	var refs []RefLine
	files := map[string]bool{}
	sure := 0
	for _, r := range s.scan(nil) {
		if r.Def > 0 {
			node := s.defs[r.name][r.Def-1].node
			if !want[node] {
				continue
			}
			r.Def = number[node]
		}
		if r.Sure {
			sure++
		}
		files[r.File] = true
		refs = append(refs, r)
	}
	sort.SliceStable(refs, func(a, b int) bool { return refs[a].Sure && !refs[b].Sure })

	var head strings.Builder
	fmt.Fprintf(&head, "refs %s: %d lines in %d files (%d sure, %d unconfirmed marked ?)\n", q, len(refs), len(files), sure, len(refs)-sure)
	if len(ids) > 1 {
		fmt.Fprintf(&head, "AMBIGUOUS: %d definitions match, [n] says which one a line uses, ? means unknown. Narrow with file::name\n", len(ids))
	}
	for k, i := range ids {
		if k == 8 {
			fmt.Fprintf(&head, "  and %d more definitions\n", len(ids)-k)
			break
		}
		fmt.Fprintf(&head, "  def [%d] %s %s\n", k+1, g.Loc(i), g.Nodes[i].ID)
	}
	for name := range names {
		if other := len(s.defs[name]) - len(ids); other > 0 {
			fmt.Fprintf(&head, "AMBIGUOUS: %d other definitions are also named %s; a ? line may belong to one of them\n", other, name)
		}
	}
	return renderRefs(q, head.String(), refs, len(ids) > 1, o)
}

// exported reports whether a definition can be used from outside its package.
func exported(n *SymNode) bool {
	if n.Kind == KindFile || n.Kind == KindMethod || n.Vis == "private" {
		return false
	}
	r, _ := utf8.DecodeRuneInString(n.Name)
	if n.Lang == "go" {
		return unicode.IsUpper(r)
	}
	return r != '_' && len(n.Name) >= 3
}

// packageRefs lists one line per file outside the target that imports it or
// names one of its exported definitions.
func (g *SymGraph) packageRefs(root, q, label string, also []string, targets map[int]bool, o RefsOptions) string {
	inside := map[string]bool{}
	var tfiles []string
	ext, isDir := "", false
	for i := range targets {
		f := g.Nodes[i].File
		inside[f] = true
		tfiles = append(tfiles, f)
		ext = path.Ext(f)
		isDir = isDir || f != label
	}
	// Ruby and Rust split a module into foo.rb (or foo.rs) beside foo/.
	if isDir {
		for _, e := range []string{".rb", ".rs"} {
			if i, ok := g.byID[label+e]; ok && !targets[i] {
				targets[i], inside[label+e] = true, true
				tfiles = append(tfiles, label+e)
			}
		}
	}
	sort.Strings(tfiles)
	names := map[string]bool{}
	for i := range g.Nodes {
		if n := &g.Nodes[i]; inside[n.File] && exported(n) {
			names[n.Name] = true
		}
	}
	s := g.newRefScan(root, names)
	// Outside Go there is no qualifier to check, so a file with no import of the
	// target counts only for a type name that is defined nowhere else. Function
	// names are too common, and several extractors report methods as functions.
	ours := map[string]bool{}
	for n, ds := range s.defs {
		typed, only := false, true
		for _, d := range ds {
			nd := &g.Nodes[d.node]
			only = only && inside[nd.File]
			typed = typed || nd.Kind != KindFunc && nd.Kind != KindMethod
		}
		ours[n] = typed && only
	}

	byFile := map[string]*RefLine{}
	add := func(r RefLine) {
		cur := byFile[r.File]
		if cur == nil {
			byFile[r.File] = &r
			return
		}
		cur.More++
		if r.Sure && !cur.Sure {
			r.More = cur.More
			*cur = r
		}
	}
	re := importSpec(label, isDir, ext)
	imp := func(f string, line int) {
		if inside[f] {
			return
		}
		r := RefLine{File: f, Line: line, Sure: true}
		if line > 0 {
			r.Text = refText(sourceLine(root, f, line))
		}
		add(r)
	}
	known := map[string]bool{}
	for _, f := range g.importerFiles(targets) {
		known[f] = true
		if line := importLine(root, f, re); line > 0 {
			imp(f, line)
		}
	}
	for f, line := range g.scanJSImporters(root, tfiles, known, inside) {
		known[f] = true
		imp(f, line)
	}
	for _, r := range s.scan(inside) {
		if r.Def > 0 {
			if !inside[g.Nodes[s.defs[r.name][r.Def-1].node].File] {
				continue // belongs to a namesake outside the target
			}
			r.Def = 0
		} else if g.Nodes[s.fileID[r.File]].Lang == "go" {
			continue
		}
		if g.Nodes[s.fileID[r.File]].Lang != "go" && !known[r.File] {
			if !ours[r.name] {
				continue
			}
			r.Sure = false
		}
		add(r)
	}
	// An import edge with no line to show still counts.
	for f := range known {
		if byFile[f] == nil {
			add(RefLine{File: f}) // no line to show as evidence
		}
	}

	refs := make([]RefLine, 0, len(byFile))
	lines := 0
	for _, r := range byFile {
		refs = append(refs, *r)
		lines += 1 + r.More
	}
	sort.Slice(refs, func(a, b int) bool {
		if refs[a].Sure != refs[b].Sure {
			return refs[a].Sure
		}
		return refs[a].File < refs[b].File
	})
	kind := "file"
	if isDir {
		kind = "package"
	}
	head := fmt.Sprintf("refs %s: %d files use %s %s (%d lines, first shown per file)\n", q, len(refs), kind, label, lines)
	if len(also) > 0 {
		head += fmt.Sprintf("AMBIGUOUS: %q also matches %s; pass a longer path\n", q, strings.Join(also[:min(len(also), 3)], ", "))
	}
	return renderRefs(q, head, refs, false, o)
}

func sourceLine(root, file string, n int) []byte {
	src, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(file)))
	if err != nil {
		return nil
	}
	lines := bytes.Split(src, []byte("\n"))
	if n < 1 || n > len(lines) {
		return nil
	}
	return lines[n-1]
}

var plainArg = regexp.MustCompile(`^[\w./:-]+$`)

func renderRefs(q, head string, refs []RefLine, tagDefs bool, o RefsOptions) string {
	off := min(o.Offset, len(refs))
	page := refs[off:min(off+o.Limit, len(refs))]
	if !plainArg.MatchString(q) {
		q = "'" + strings.ReplaceAll(q, "'", `'\''`) + "'"
	}
	render := func(k int) string {
		next := off + k
		if o.JSON {
			out := struct {
				Total  int       `json:"total"`
				Offset int       `json:"offset"`
				Next   int       `json:"next,omitempty"`
				Refs   []RefLine `json:"refs"`
			}{Total: len(refs), Offset: off, Refs: page[:k]}
			if next < len(refs) {
				out.Next = next
			}
			data, _ := json.Marshal(out)
			return string(data) + "\n"
		}
		var b strings.Builder
		b.WriteString(head)
		for _, r := range page[:k] {
			b.WriteString(r.File)
			if r.Line > 0 {
				fmt.Fprintf(&b, ":%d", r.Line)
			}
			if tagDefs && r.Def > 0 {
				fmt.Fprintf(&b, " [%d]", r.Def)
			}
			if !r.Sure {
				b.WriteString(" ?")
			}
			if r.Text != "" {
				b.WriteString("  " + r.Text)
			}
			if r.More > 0 {
				fmt.Fprintf(&b, "  (+%d more)", r.More)
			}
			b.WriteByte('\n')
		}
		if next < len(refs) {
			fmt.Fprintf(&b, "[showing %d-%d of %d; next: stacklit refs %s --offset %d]\n", off+1, next, len(refs), q, next)
		}
		return b.String()
	}
	lo, hi := 0, len(page)
	for lo < hi {
		mid := (lo + hi + 1) / 2
		if approxTokens(render(mid)) <= o.Budget {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	// A page that cannot hold one line would repeat its own offset forever.
	if lo == 0 && len(page) > 0 {
		lo = 1
	}
	return render(lo)
}
