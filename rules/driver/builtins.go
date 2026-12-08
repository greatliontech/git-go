package driver

import (
	"slices"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/content"
	"github.com/greatliontech/git-go/regex"
)

func builtinEREDriver(name, pattern string, icase bool) PatternSpec {
	return PatternSpec{
		Name: name,
		Funcname: content.FuncnamePattern{
			Pattern:         pattern,
			Dialect:         regex.DialectERE,
			CaseInsensitive: icase,
		},
	}
}

// builtinSpecs holds the clean-room built-in language diff driver patterns in
// deterministic alphabetical order followed by "default".
//
// Each positive ERE wraps the intended heading text in capture group 1 so
// callers using POSIX ERE capture semantics extract the clean declaration line
// rather than an inner grouping subexpression.
var builtinSpecs = []PatternSpec{
	builtinEREDriver(
		"bash",
		"^[[:blank:]]*((function[[:blank:]]+)?[A-Za-z_][A-Za-z0-9_]*[[:blank:]]*\\(\\)[[:blank:]]*\\{?.*)$",
		false,
	),
	builtinEREDriver(
		"cpp",
		"!^[[:blank:]]*(if|for|while|switch|catch|else)[[:blank:]]*\\(\n"+
			"!^[[:blank:]]*(return|goto|delete|throw)[[:blank:]]\n"+
			"^[[:blank:]]*((class|struct|enum|union|namespace)[[:blank:]]+[A-Za-z_][A-Za-z0-9_:]*.*|[A-Za-z_~][A-Za-z0-9_:*&<>[:blank:]]*\\([^;]*)$",
		false,
	),
	builtinEREDriver(
		"csharp",
		"!^[[:blank:]]*(if|for|foreach|while|switch|catch|using|lock|fixed)[[:blank:]]*\\(\n"+
			"^[[:blank:]]*(((public|private|protected|internal|static|virtual|override|abstract|sealed|async|partial|extern|unsafe|readonly)[[:blank:]]+)*(class|struct|interface|enum|record|namespace)[[:blank:]]+[A-Za-z_].*)$\n"+
			"^[[:blank:]]*(((public|private|protected|internal|static|virtual|override|abstract|sealed|async|partial|extern|unsafe|readonly)[[:blank:]]+)+[A-Za-z_][][A-Za-z0-9_<>?.,[:blank:]]*[[:blank:]]+[A-Za-z_][A-Za-z0-9_<>]*[[:blank:]]*\\([^;]*)$",
		false,
	),
	builtinEREDriver(
		"css",
		"^[[:blank:]]*(@(media|supports|keyframes|layer|container|font-face|page)[[:blank:]]+[^;]+|[.#[:alpha:]_:[][^{};]*\\{)[[:blank:]]*$",
		true,
	),
	builtinEREDriver(
		"golang",
		"^(func([[:blank:]]*\\([^)]*\\))?[[:blank:]]+[A-Za-z_][A-Za-z0-9_]*.*|type[[:blank:]]+[A-Za-z_][A-Za-z0-9_]*.*)$",
		false,
	),
	builtinEREDriver(
		"html",
		"^[[:blank:]]*(<(h[1-6]|section|article|main|header|footer|nav|aside|form|table)([[:blank:]>].*)?)$",
		true,
	),
	builtinEREDriver(
		"ini",
		"^[[:blank:]]*(\\[[^]]+\\])[[:blank:]]*([#;].*)?$",
		false,
	),
	builtinEREDriver(
		"java",
		"!^[[:blank:]]*(if|for|while|switch|catch|synchronized|try)[[:blank:]]*\\(\n"+
			"^[[:blank:]]*(((public|protected|private|static|final|abstract|synchronized|native|default|strictfp|sealed|non-sealed)[[:blank:]]+)*(class|interface|enum|record|@interface)[[:blank:]]+[A-Za-z_].*)$\n"+
			"^[[:blank:]]*(((public|protected|private|static|final|abstract|synchronized|native|default|strictfp)[[:blank:]]+)+[A-Za-z_<][^{};]*\\([^;]*)$",
		false,
	),
	builtinEREDriver(
		"javascript",
		"^[[:blank:]]*(((export[[:blank:]]+)?(default[[:blank:]]+)?(async[[:blank:]]+)?(function\\*?|class)[[:blank:]]+[A-Za-z_$][A-Za-z0-9_$]*.*)|(const|let|var)[[:blank:]]+[A-Za-z_$][A-Za-z0-9_$]*[[:blank:]]*=[[:blank:]]*(async[[:blank:]]+)?(\\([^)]*\\)|[A-Za-z_$][A-Za-z0-9_$]*)[[:blank:]]*=>.*)$",
		false,
	),
	builtinEREDriver(
		"markdown",
		"^(#{1,6}[[:blank:]]+.*)$",
		false,
	),
	builtinEREDriver(
		"php",
		"^[[:blank:]]*(((final|abstract|readonly|public|protected|private|static)[[:blank:]]+)*(class|interface|trait|enum|function)[[:blank:]]+[A-Za-z_].*)$",
		false,
	),
	builtinEREDriver(
		"python",
		"^[[:blank:]]*((async[[:blank:]]+)?def[[:blank:]]+[A-Za-z_][A-Za-z0-9_]*.*|class[[:blank:]]+[A-Za-z_][A-Za-z0-9_]*.*)$",
		false,
	),
	builtinEREDriver(
		"ruby",
		"^[[:blank:]]*((def|class|module)[[:blank:]]+.*)$",
		false,
	),
	builtinEREDriver(
		"rust",
		"^[[:blank:]]*(((pub(\\([^)]*\\))?[[:blank:]]+)?(default[[:blank:]]+)?(const[[:blank:]]+)?(async[[:blank:]]+)?(unsafe[[:blank:]]+)?(extern[[:blank:]]+(\"[^\"]*\"[[:blank:]]+)?)?((fn|struct|enum|trait|mod|macro_rules!)[[:blank:]]+|impl[[:blank:]<])).*)$",
		false,
	),
	builtinEREDriver(
		"swift",
		"^[[:blank:]]*(((public|private|fileprivate|internal|open|final|static|class|override|mutating|nonmutating|indirect|async)[[:blank:]]+)*(func|init|subscript|class|struct|enum|protocol|extension|actor)[[:blank:]<(].*)$",
		false,
	),
	builtinEREDriver(
		"tex",
		"^(\\\\(part|chapter|(sub)*section|(sub)*paragraph)\\*?(\\[[^]]*\\])?\\{.*)$",
		false,
	),
	builtinEREDriver(
		"typescript",
		"^[[:blank:]]*(((export[[:blank:]]+)?(default[[:blank:]]+)?(declare[[:blank:]]+)?(abstract[[:blank:]]+)?(async[[:blank:]]+)?(function\\*?|class|interface|type|enum|namespace)[[:blank:]]+[A-Za-z_$][A-Za-z0-9_$]*.*))$",
		false,
	),
	{
		Name: "default",
	},
}

var builtinIndex = func() map[string]int {
	m := make(map[string]int, len(builtinSpecs))
	for i, s := range builtinSpecs {
		m[s.Name] = i
	}
	return m
}()

// Builtins returns a copy of all built-in language [PatternSpec] entries in
// deterministic order, ending with "default".
func Builtins() []PatternSpec {
	return slices.Clone(builtinSpecs)
}

// BuiltinNames returns the names of all built-in language diff drivers in
// deterministic order, ending with "default".
func BuiltinNames() []string {
	out := make([]string, len(builtinSpecs))
	for i, s := range builtinSpecs {
		out[i] = s.Name
	}
	return out
}

// Builtin returns the immutable [PatternSpec] for name if it is a built-in
// language diff driver.
func Builtin(name string) (PatternSpec, bool) {
	idx, ok := builtinIndex[name]
	if !ok {
		return PatternSpec{}, false
	}
	return builtinSpecs[idx], true
}

// BuiltinDriver returns a [Driver] initialized from the named built-in
// language driver with automatic binary detection.
func BuiltinDriver(name string) (Driver, bool) {
	spec, ok := Builtin(name)
	if !ok {
		return Driver{}, false
	}
	return Driver{
		Name:     spec.Name,
		Binary:   diff.BinaryAuto,
		Funcname: spec.Funcname,
	}, true
}

// Default returns the default diff driver ("default", automatic binary
// classification, no custom function-name regex).
func Default() Driver {
	return Driver{
		Name:   "default",
		Binary: diff.BinaryAuto,
	}
}
