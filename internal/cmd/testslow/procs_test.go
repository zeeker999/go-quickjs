package main

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestParseGoTest(t *testing.T) {
	t.Parallel()
	got, err := parseGoTest([]string{"go", "-C", "d", "test", "-json", "-exec", "env A=1", "-tags", "x,y", "-gcflags=all=-d=checkptr=2", "-short", "-count=1", "-timeout", "45m", "./p", "-run", "A|B", "-skip=C"})
	want := goTest{
		goCmd: []string{"go", "-C", "d"}, build: []string{"-tags=x,y", "-gcflags=all=-d=checkptr=2"},
		test: []string{"-test.short", "-test.count=1", "-test.timeout=45m"}, exec: []string{"env", "A=1"},
		run: "A|B", skip: "C", pkg: "./p",
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("%+v, %v; want %+v", got, err, want)
	}
	if names, err := got.picked([]string{"TestA", "TestBC", "TestD", "TestB"}); err != nil || !slices.Equal(names, []string{"TestA", "TestB"}) {
		t.Errorf("picked %v, %v", names, err)
	}
	for _, bad := range []string{"env", "go test -json", "go test ./p ./q", "go test ./...", "go test -fuzz X ./p", "go test ./p -run", "go test ./p -run A/b"} {
		if g, err := parseGoTest(strings.Fields(bad)); err == nil {
			t.Errorf("%s gives %+v", bad, g)
		}
	}
}

// Every test is in one batch, or among those that run at the end; of the big
// ones no two are out at once, however many ask, and one is begun once the
// other has ended.
func TestPlanAndQueue(t *testing.T) {
	t.Parallel()
	times := []timed{{"TestSlow", 3, ""}, {"TestBig", 1, big}, {"TestClock", 2, alone}, {"TestSlower", 9, ""}, {"TestHuge", 2, big}, {"TestGone", 5, ""}}
	names := []string{"TestSlow", "TestBig", "TestClock", "TestSlower", "TestHuge"}
	for i := range 100 {
		names = append(names, fmt.Sprintf("Test%d", i))
	}
	batches, last := plan(names, times, 4)
	if !slices.Equal(last.names, []string{"TestClock"}) {
		t.Errorf("at the end %v", last.names)
	}
	var first []string
	seen := slices.Clone(last.names)
	for i, b := range batches {
		if i < 4 {
			first = append(first, b.names...)
		}
		seen = append(seen, b.names...)
	}
	if want := []string{"TestHuge", "TestBig", "TestSlower", "TestSlow"}; !slices.Equal(first, want) {
		t.Errorf("begun first %v, want %v", first, want)
	}
	slices.Sort(seen)
	slices.Sort(names)
	if !slices.Equal(seen, names) {
		t.Errorf("batches of %d tests for %d", len(seen), len(names))
	}

	q := &queue{batches: batches[:4]}
	q.cond = sync.NewCond(&q.mu)
	a, _ := q.next()
	b, _ := q.next()
	c, _ := q.next()
	if a.names[0] != "TestHuge" || b.names[0] != "TestSlower" || c.names[0] != "TestSlow" {
		t.Errorf("begun %v, %v and %v", a.names, b.names, c.names)
	}
	next := make(chan batch)
	go func() {
		b, _ := q.next()
		next <- b
	}()
	q.ended(b)
	select {
	case b := <-next:
		t.Errorf("%v begun beside %v", b.names, a.names)
	default:
	}
	q.ended(a)
	if b := <-next; b.names[0] != "TestBig" {
		t.Errorf("begun %v", b.names)
	}
	if b, ok := q.next(); ok {
		t.Errorf("begun %v past the last", b.names)
	}
}

// The processes run each of a package's tests once between them, whole and
// in shards, those of -run alone where the command has one; a test that fails
// or ends its process fails the run and is said, with what it printed, and
// the tests that did not run for it.
func TestProcsRunEveryTestOnce(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	write := func(name, s string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	write("go.mod", "module p\n\ngo 1.25\n")
	src := `package p

import (
	"flag"
	"fmt"
	"os"
	"testing"
)

func TestLong(t *testing.T)   { t.Run("sub", func(t *testing.T) { t.Parallel() }) }
func TestLonger(t *testing.T) { t.Skip() }
func TestClock(t *testing.T)  {}
func TestShort(t *testing.T) {
	if !testing.Short() || os.Getenv("P") != "" || flag.Lookup("test.parallel").Value.String() != "3" {
		t.Error("the flags")
	}
}
func TestBad(t *testing.T) {
	if s := os.Getenv("TESTSLOW_BAD"); s == "fail" {
		t.Error("oops")
	} else if s == "exit" {
		fmt.Println("gone")
		os.Exit(7)
	}
}
func TestBadToo(t *testing.T) {}
func FuzzSeeds(f *testing.F) { f.Add(1); f.Fuzz(func(t *testing.T, i int) {}) }
`
	for i := range 40 {
		src += fmt.Sprintf("func Test%d(t *testing.T) { t.Parallel() }\n", i)
	}
	write("p_test.go", src)
	times := write("times.txt", "TestLonger 9\nTestLong 5 big\nTestClock 3 alone\nTestGone 1\n")
	cmd := func(more ...string) []string {
		return append([]string{"go", "-C", dir, "test", "-json", "-short", "-parallel", "3", "-count=1", "."}, more...)
	}
	each := func(args []string, shards ...string) (ran map[string]int, out string, errs []string) {
		t.Helper()
		ran = map[string]int{}
		var all strings.Builder
		for _, which := range shards {
			sum := filepath.Join(t.TempDir(), "summary.md")
			code, err := runTests(args, 3, procsOptions{which: which, times: times, memory: 1 << 32}, report{n: 10, title: "p", each: true, path: sum}, &all, new(atomic.Bool))
			if code != 0 || err != nil {
				errs = append(errs, fmt.Sprintf("%d %v", code, err))
			}
			if b, err := os.ReadFile(sum); err != nil || !strings.Contains(string(b), "3 processes at once took ") {
				t.Errorf("summary %q, %v", b, err)
			}
		}
		for _, m := range regexp.MustCompile(`(?m)^--- (?:PASS|SKIP|FAIL): (\S+)`).FindAllStringSubmatch(all.String(), -1) {
			ran[m[1]]++
		}
		return ran, all.String(), errs
	}
	for _, shards := range [][]string{{""}, {"1/2", "2/2"}} {
		ran, out, errs := each(cmd(), shards...)
		if len(ran) != 47 || len(errs) != 0 || strings.Contains(out, "PASS\n") || strings.Count(out, "\nok  \tp\t") != len(shards) {
			t.Errorf("%d tests ran, %v:\n%s", len(ran), errs, out)
		}
		for name, n := range ran {
			if n != 1 {
				t.Errorf("%s ran %d times", name, n)
			}
		}
	}
	if ran, _, errs := each(cmd("-run", "Long|Clock", "-skip", "Longer"), ""); len(ran) != 2 || ran["TestLong"] != 1 || ran["TestClock"] != 1 || len(errs) != 0 {
		t.Errorf("-run: %v, %v", ran, errs)
	}
	if _, err := os.Stat("/usr/bin/env"); err != nil {
		return
	}
	for how, want := range map[string][2]string{
		"fail": {"    p_test.go:23: oops\n--- FAIL: TestBad ", "[1 <nil>]"},
		"exit": {"gone\n", "[1 "},
	} {
		args := cmd()
		args = append(args, "-exec", "env TESTSLOW_BAD="+how)
		_, out, errs := each(args, "")
		if !strings.Contains(out, want[0]) || !strings.HasPrefix(fmt.Sprint(errs), want[1]) || !strings.Contains(out, "\nFAIL\tp\t") || !regexp.MustCompile(`(?m); to repeat it:\n\t.*GOMEMLIMIT=1073741824 go -C .* test -exec='env TESTSLOW_BAD=`).MatchString(out) {
			t.Errorf("%s: %v\n%s", how, errs, out)
		}
		if how == "exit" && !strings.Contains(fmt.Sprint(errs), "TestBad") {
			t.Errorf("the tests that did not run: %v", errs)
		}
	}
}

// The tests of internal/vm that read clocks or set GOMAXPROCS, by the reason
// they give for being serial, are the times' file's to run alone: a process
// of its own gives such a test a collector and hooks of its own, not a
// machine.
func TestClockTestsRunAlone(t *testing.T) {
	t.Parallel()
	times, err := readTimesFile("../../../.github/vm-stress-times.txt")
	if err != nil {
		t.Fatal(err)
	}
	kind := map[string]string{}
	for _, x := range times {
		kind[x.name] = x.kind
	}
	files, err := filepath.Glob("../../vm/*_test.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("%d test files of internal/vm, %v", len(files), err)
	}
	// A test's own reason, a tab in, to the comment's end.
	serial := regexp.MustCompile(`(?m)^func (Test[\pL\pN_]*)\(|^\t// Serial: ((?:.*\n(?:\t// )?)*?)(?:\t[^/]|\n|$)`)
	clock := regexp.MustCompile(`\bdeadline|\btimed\b|\btimes the\b|\bbounded time\b|\bGOMAXPROCS\b|\bCPU's features\b`)
	found := 0
	for _, name := range files {
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		test := ""
		for _, m := range serial.FindAllSubmatch(b, -1) {
			if len(m[1]) != 0 {
				test = string(m[1])
				continue
			}
			if !clock.Match(m[2]) {
				continue
			}
			found++
			if kind[test] != alone {
				t.Errorf("%s: %s is serial for time's or the CPUs' sake (%q): give it a line \"%s SECONDS alone\" in .github/vm-stress-times.txt", filepath.Base(name), test, strings.TrimSpace(string(m[2])), test)
			}
		}
	}
	if found < 10 {
		t.Errorf("only %d tests found that read clocks", found)
	}
}

func TestWithoutSource(t *testing.T) {
	t.Parallel()
	rest, left := withoutSource([]string{"TestA", "TestGenerated", "TestB"}, []timed{{"TestGenerated", 3, source}, {"TestB", 1, big}, {"TestGone", 1, source}})
	if !slices.Equal(rest, []string{"TestA", "TestB"}) || left != 1 {
		t.Errorf("%v and %d left out", rest, left)
	}
}
