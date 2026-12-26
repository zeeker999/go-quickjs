package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// benchSpec describes one of the four First Gate benchmarks.
type benchSpec struct {
	Name   string
	Suite  string // "v8" or "awfy"
	File   string // source file for v8
	Module string // module name for awfy
	Inner  int    // inner iterations for awfy
}

var firstGateBenches = []benchSpec{
	{Name: "Splay", Suite: "v8", File: "splay.js"},
	{Name: "EarleyBoyer", Suite: "v8", File: "earley-boyer.js"},
	{Name: "RayTrace", Suite: "v8", File: "raytrace.js"},
	{Name: "Havlak", Suite: "awfy", Module: "havlak", Inner: 1500},
}

func findBench(name string) (benchSpec, bool) {
	for _, b := range firstGateBenches {
		if strings.EqualFold(b.Name, name) {
			return b, true
		}
	}
	return benchSpec{}, false
}

func loadSetupAndRun(b benchSpec, v8Dir, awfyDir string, runs int) (setupScript, runScript, teardownScript string, err error) {
	if b.Suite == "v8" {
		baseBytes, err := os.ReadFile(filepath.Join(v8Dir, "base.js"))
		if err != nil {
			return "", "", "", fmt.Errorf("read base.js: %w", err)
		}
		fileBytes, err := os.ReadFile(filepath.Join(v8Dir, b.File))
		if err != nil {
			return "", "", "", fmt.Errorf("read %s: %w", b.File, err)
		}
		setupScript = string(baseBytes) + "\n" + string(fileBytes) + fmt.Sprintf(`
var __fgSuite = BenchmarkSuite.suites.find(function(s) { return s.name === %q; });
if (!__fgSuite) throw new Error("suite not found: " + %q);
if (BenchmarkSuite.ResetRNG) BenchmarkSuite.ResetRNG();
for (var __i = 0; __i < __fgSuite.benchmarks.length; __i++) {
	__fgSuite.benchmarks[__i].Setup();
}
`, b.Name, b.Name)
		runScript = fmt.Sprintf(`
for (var __bi = 0; __bi < __fgSuite.benchmarks.length; __bi++) {
	var __b = __fgSuite.benchmarks[__bi];
	for (var __r = 0; __r < %d; __r++) {
		__b.run();
	}
}
`, runs)
		teardownScript = `
for (var __i = 0; __i < __fgSuite.benchmarks.length; __i++) {
	__fgSuite.benchmarks[__i].TearDown();
}
`
		return setupScript, runScript, teardownScript, nil
	}

	// AWFY CommonJS module loader (matching internal/v8bench/suites.go).
	awfyFiles := []string{"benchmark.js", "som.js", "havlak.js"}
	var sb strings.Builder
	sb.WriteString(`var __awfyDefs = {}, __awfyCache = {};
function __awfyRequire(path) {
	var name = path.replace(/^\.\//, "").replace(/\.js$/, "");
	var m = __awfyCache[name];
	if (m) return m.exports;
	m = __awfyCache[name] = { exports: {} };
	__awfyDefs[name](m, m.exports, __awfyRequire);
	return m.exports;
}
`)
	for _, f := range awfyFiles {
		data, err := os.ReadFile(filepath.Join(awfyDir, f))
		if err != nil {
			return "", "", "", fmt.Errorf("read awfy %s: %w", f, err)
		}
		fmt.Fprintf(&sb, "__awfyDefs[%s] = function (module, exports, require) {\n%s\n};\n",
			strconv.Quote(strings.TrimSuffix(f, ".js")), string(data))
	}
	fmt.Fprintf(&sb, "var __fgBench = __awfyRequire(%q).newInstance();\n", b.Module)
	setupScript = sb.String()
	runScript = fmt.Sprintf(`
for (var __r = 0; __r < %d; __r++) {
	if (!__fgBench.innerBenchmarkLoop(%d)) {
		throw new Error("Havlak verification failed on run " + __r);
	}
}
`, runs, b.Inner)
	teardownScript = ""
	return setupScript, runScript, teardownScript, nil
}
