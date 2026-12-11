package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseRange(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in        string
		base, tip string
		ok        bool
	}{
		{"main..HEAD", "main", "HEAD", true},
		{"abc123..def456", "abc123", "def456", true},
		{"main", "", "", false},
		{"..HEAD", "", "", false},
		{"main..", "", "", false},
		{"main...HEAD", "", "", false},
	} {
		base, tip, err := parseRange(tc.in)
		if (err == nil) != tc.ok || base != tc.base || tip != tc.tip {
			t.Errorf("parseRange(%q) = %q, %q, %v", tc.in, base, tip, err)
		}
	}
}

func TestSeriesPaths(t *testing.T) {
	t.Parallel()
	for p, want := range map[string]bool{
		"internal/vm/aa_layoutpad.go":                           true,
		"internal/vm/layoutpad_jit_windows_amd64.go":            true,
		"internal/vm/layoutpad_other.go":                        true,
		"internal/vm/native_a_layoutpad_windows_amd64.s":        true,
		"internal/regexp/aa_layoutpad.go":                       true,
		"internal/vm/baselineroutines/layoutpad_linux_amd64.go": true,
		"internal/cmd/layoutpad/main.go":                        false,
		"internal/vm/layoutlock.txt":                            false,
		"internal/vm/native_handlers_amd64.s":                   false,
		"internal/vm/vm.go":                                     false,
	} {
		if got := padFile(p); got != want {
			t.Errorf("padFile(%q) = %v, want %v", p, got, want)
		}
	}
	for p, want := range map[string]bool{
		"internal/vm/layoutlock.txt":  true,
		"internal/vm/layouteq.txt":    true,
		"internal/vm/aa_layoutpad.go": true,
		"internal/vm/vm.go":           false,
	} {
		if got := generated(p); got != want {
			t.Errorf("generated(%q) = %v, want %v", p, got, want)
		}
	}
	for p, want := range map[string]bool{
		"internal/vm/vm_test.go":            true,
		"docs/optimizing.md":                true,
		"AGENTS.md":                         true,
		"internal/vm/testdata/jit_work.txt": true,
		"testdata/x.js":                     true,
		"internal/vm/vm.go":                 false,
		"internal/vm/layoutlock.txt":        false,
		"internal/cmd/v8bench/main.go":      false,
	} {
		if got := unlinked(p); got != want {
			t.Errorf("unlinked(%q) = %v, want %v", p, got, want)
		}
	}
}

// The token server never has more than its tokens out, takes several for
// one taker all at once, and has a token back when its holder's
// connection ends, as when a process dies.
func TestTokenServer(t *testing.T) {
	t.Parallel()
	s, err := startTokenServer(3)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	var running, most atomic.Int32
	var wg sync.WaitGroup
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			release, err := acquireToken(s.addr, 1)
			if err != nil {
				t.Error(err)
				return
			}
			n := running.Add(1)
			for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
			}
			time.Sleep(5 * time.Millisecond)
			running.Add(-1)
			release()
		}()
	}
	wg.Wait()
	if got := most.Load(); got > 3 {
		t.Errorf("%d tokens out at once, of 3", got)
	}
	all, err := s.take(3)
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan struct{})
	go func() {
		release, err := s.take(1)
		if err == nil {
			release()
		}
		close(got)
	}()
	select {
	case <-got:
		t.Fatal("a token was given while all three were out")
	case <-time.After(50 * time.Millisecond):
	}
	all()
	select {
	case <-got:
	case <-time.After(10 * time.Second):
		t.Fatal("the tokens given back were not given again")
	}
	if release, err := acquireToken("", 5); err != nil {
		t.Fatal(err)
	} else {
		release()
	}
}

// gitT runs git in dir for a test, with a fixed identity and dates.
func gitT(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Ann Author", "GIT_AUTHOR_EMAIL=ann@example.com", "GIT_AUTHOR_DATE=1700000000 +0100",
		"GIT_COMMITTER_NAME=Carl Committer", "GIT_COMMITTER_EMAIL=carl@example.com", "GIT_COMMITTER_DATE=1700000100 -0500",
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// writeT writes files under dir, by slash path.
func writeT(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for p, s := range files {
		name := filepath.Join(dir, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

const (
	codeRel = "internal/vm/code.go"
	padRel  = "internal/vm/layoutpad_windows_amd64.go"
)

// testLock is a targets file whose first line a fake solve rewrites, far
// from its last, which a commit of the tests changes.
func testLock(pages, last string) string {
	return "# pages " + pages + "\ntoolchain go1.0\n#\n#\n#\nconfig windows/amd64 plain\n#\n#\n#\n# " + last + "\n"
}

// seriesRepo makes a repository with a base and four commits: code, docs
// alone, code and the targets file's last line, and code.
func seriesRepo(t *testing.T) (repo string, hashes []string) {
	t.Helper()
	repo = t.TempDir()
	gitT(t, repo, "init", "-q", "-b", "main")
	gitT(t, repo, "config", "core.autocrlf", "false")
	gitT(t, repo, "config", "commit.gpgSign", "false")
	writeT(t, repo, map[string]string{
		"go.mod":    "module github.com/go-quickjs/go-quickjs\n",
		codeRel:     "package vm\n\n// base\n",
		padRel:      "// stale pads\n",
		targetsRel:  testLock("0", "end"),
		eqRel:       "# eq\n",
		"docs/x.md": "x\n",
	})
	commit := func(msg string, files map[string]string) {
		writeT(t, repo, files)
		gitT(t, repo, "add", "-A")
		gitT(t, repo, "commit", "-q", "-m", msg)
		hashes = append(hashes, gitT(t, repo, "rev-parse", "HEAD"))
	}
	commit("base", nil)
	commit("vm: one\n\nThe first change's body.", map[string]string{codeRel: "package vm\n\n// one\n", padRel: "// one's own pads\n"})
	commit("docs: two", map[string]string{"docs/x.md": "y\n"})
	commit("vm: three", map[string]string{codeRel: "package vm\n\n// three, longer\n", targetsRel: testLock("0", "anchor added")})
	commit("vm: four", map[string]string{codeRel: "package vm\n\n// four\n"})
	return repo, hashes
}

// fakeSteps solve a worktree by writing its pads from its code and its
// targets file, and recording a "page" from the code's length, each solve
// taking a random time so that they end in any order.
type fakeSteps struct {
	solves atomic.Int32
	stale  string // a commit's code that gen finds stale
	fail   string // a commit's code that solve fails on
	// unsettle is a commit's code that does not settle but from pads
	// another solve made.
	unsettle string
	// dirs are the directories solves ran in, by the code they solved.
	dirs sync.Map
}

func (f *fakeSteps) gen(ctx context.Context, s *series, wt string) ([]string, error) {
	code, err := os.ReadFile(filepath.Join(wt, filepath.FromSlash(codeRel)))
	if err != nil {
		return nil, err
	}
	if f.stale != "" && strings.Contains(string(code), f.stale) {
		return []string{"internal/vm/native_handlers_amd64.s"}, nil
	}
	return nil, nil
}

func (f *fakeSteps) solve(ctx context.Context, s *series, wt string) ([]byte, error) {
	f.solves.Add(1)
	release, err := s.tokens.take(1)
	if err != nil {
		return nil, err
	}
	defer release()
	time.Sleep(time.Duration(rand.IntN(20)) * time.Millisecond)
	code, err := os.ReadFile(filepath.Join(wt, filepath.FromSlash(codeRel)))
	if err != nil {
		return nil, err
	}
	f.dirs.Store(string(code), wt)
	if f.fail != "" && strings.Contains(string(code), f.fail) {
		return []byte("solve failed\n"), errors.New("the levers did not settle")
	}
	lockPath := filepath.Join(wt, filepath.FromSlash(targetsRel))
	lock, err := os.ReadFile(lockPath)
	if err != nil {
		return nil, err
	}
	pad, err := os.ReadFile(filepath.Join(wt, filepath.FromSlash(padRel)))
	if err != nil {
		return nil, err
	}
	if f.unsettle != "" && strings.Contains(string(code), f.unsettle) && !bytes.HasPrefix(pad, []byte("// pads ")) {
		return []byte("layoutpad: windows/amd64 plain: the levers did not settle\n"), errors.New("exit status 2")
	}
	_, rest, _ := strings.Cut(string(lock), "\n")
	lock = []byte(fmt.Sprintf("# pages %d\n%s", len(code), rest))
	sum := sha256.Sum256(append(append(code, lock...), pad...))
	if err := os.WriteFile(lockPath, lock, 0o644); err != nil {
		return nil, err
	}
	src := fmt.Sprintf("// pads %x from %d bytes of input pads\n", sum[:8], len(pad))
	out := []byte("windows/amd64 plain: every anchor at its target in 3 builds (A=1)\n")
	return out, os.WriteFile(filepath.Join(wt, filepath.FromSlash(padRel)), []byte(src), 0o644)
}

func (f *fakeSteps) check(ctx context.Context, s *series, wt string, configs []string) ([]byte, error) {
	if len(configs) != 1 || configs[0] != "windows/amd64/plain" {
		return nil, fmt.Errorf("checked %v", configs)
	}
	return nil, nil
}

func runSeriesT(repo string, jobs int, steps seriesSteps, root string) (string, []*seriesCommit, string, error) {
	var out bytes.Buffer
	s := &series{jobs: jobs, gen: true, root: root, out: &out, steps: steps}
	tip, cs, err := s.run(context.Background(), repo, "main~4", "main")
	return tip, cs, out.String(), err
}

// A series gives the same commits whatever its job limit and whatever
// order its solves end in; it keeps each commit's message, author and
// dates, gives a commit that changes only documentation its parent's
// files, merges a commit's own change to the targets file into the base's
// solved file, and leaves the repository's branch, index, working tree and
// worktrees as they were.
func TestSeriesSameWhateverTheJobs(t *testing.T) {
	t.Parallel()
	repo, hashes := seriesRepo(t)
	root := t.TempDir()
	var tips []string
	for _, jobs := range []int{1, 4, 1, 16} {
		steps := &fakeSteps{}
		tip, cs, out, err := runSeriesT(repo, jobs, steps, root)
		if err != nil {
			t.Fatalf("-j %d: %v\n%s", jobs, err, out)
		}
		tips = append(tips, tip)
		// The base and the three commits that change code: the documentation
		// is not solved.
		if n := steps.solves.Load(); n != 4 {
			t.Errorf("-j %d: %d solves, want 4", jobs, n)
		}
		if !cs[1].asParent || cs[0].asParent || cs[2].asParent {
			t.Errorf("-j %d: as parent: %v %v %v", jobs, cs[0].asParent, cs[1].asParent, cs[2].asParent)
		}
		if !strings.Contains(out, "was not at its targets") {
			t.Errorf("-j %d: the base's own solve not reported:\n%s", jobs, out)
		}
	}
	for _, tip := range tips[1:] {
		if tip != tips[0] {
			t.Fatalf("tips %v differ", tips)
		}
	}
	tip := tips[0]
	log := gitT(t, repo, "log", "--format=%an|%ae|%ad|%cn|%ce|%cd|%B", "--date=raw", hashes[0]+".."+tip)
	want := gitT(t, repo, "log", "--format=%an|%ae|%ad|%cn|%ce|%cd|%B", "--date=raw", hashes[0]+"..main")
	if log != want {
		t.Errorf("messages and identities:\n%s\nwant\n%s", log, want)
	}
	if got := gitT(t, repo, "rev-parse", tip+"~4"); got != hashes[0] {
		t.Errorf("the new series is on %s, want the base %s", got, hashes[0])
	}
	show := func(rev, p string) string { return gitT(t, repo, "show", rev+":"+p) }
	// Each commit's code is its own; its pads are solved from it and the
	// base's solved pads, never its own stale ones.
	for i := 1; i <= 4; i++ {
		rev := fmt.Sprintf("%s~%d", tip, 4-i)
		if got, want := show(rev, codeRel), show(hashes[i], codeRel); got != want {
			t.Errorf("commit %d's code changed", i)
		}
		if p := show(rev, padRel); !strings.HasPrefix(p, "// pads ") || !strings.Contains(p, "from 18 bytes of input pads") {
			t.Errorf("commit %d's pads: %q", i, p)
		}
	}
	if show(tip+"~2", padRel) != show(tip+"~3", padRel) || show(tip+"~2", targetsRel) != show(tip+"~3", targetsRel) {
		t.Error("the documentation's commit does not have its parent's files")
	}
	if lock := show(tip+"~1", targetsRel); !strings.HasPrefix(lock, "# pages 29\n") || !strings.Contains(lock, "# anchor added") {
		t.Errorf("commit three's targets file:\n%s", lock)
	}
	if lock := show(tip, targetsRel); !strings.HasPrefix(lock, "# pages 20\n") || !strings.Contains(lock, "# anchor added") {
		t.Errorf("commit four's targets file:\n%s", lock)
	}
	if got := gitT(t, repo, "rev-parse", "main"); got != hashes[4] {
		t.Errorf("main moved to %s", got)
	}
	if st := gitT(t, repo, "status", "--porcelain"); st != "" {
		t.Errorf("the working tree changed:\n%s", st)
	}
	if wts := gitT(t, repo, "worktree", "list"); strings.Count(wts, "\n") != 0 {
		t.Errorf("worktrees left:\n%s", wts)
	}
	if left, _ := os.ReadDir(root); len(left) != 0 {
		t.Errorf("the run left %d entries in its directory", len(left))
	}
}

// A commit whose own change to the targets file conflicts with the base's
// solved file stops the run; so does a stale generated file, before any
// commit is solved, and a failed solve. Each leaves no worktree behind.
func TestSeriesStops(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		steps  *fakeSteps
		change map[string]string
		want   string
		solves int32
	}{
		{"conflict", &fakeSteps{}, map[string]string{targetsRel: testLock("7", "end")}, "conflicts with the base's solved file", -1},
		{"stale", &fakeSteps{stale: "three"}, nil, "not what their generators make", 1},
		{"failed", &fakeSteps{fail: "four"}, nil, "the levers did not settle", -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			repo, _ := seriesRepo(t)
			if tc.change != nil {
				// A fifth commit, and the range its last four.
				writeT(t, repo, tc.change)
				gitT(t, repo, "commit", "-q", "-am", "vm: five")
			}
			root := t.TempDir()
			_, _, out, err := runSeriesT(repo, 4, tc.steps, root)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err %v, want %q\n%s", err, tc.want, out)
			}
			if tc.solves >= 0 && tc.steps.solves.Load() != tc.solves {
				t.Errorf("%d solves, want %d", tc.steps.solves.Load(), tc.solves)
			}
			if tc.name == "stale" && !strings.Contains(out, "stale: ") {
				t.Errorf("no stale file listed:\n%s", out)
			}
			if wts := gitT(t, repo, "worktree", "list"); strings.Count(wts, "\n") != 0 {
				t.Errorf("worktrees left:\n%s", wts)
			}
			if left, _ := os.ReadDir(root); len(left) != 0 {
				t.Errorf("the run left %d entries in its directory", len(left))
			}
		})
	}
}

// A range that is not one line of commits on its base is refused.
func TestSeriesRefusesMerges(t *testing.T) {
	t.Parallel()
	repo, hashes := seriesRepo(t)
	gitT(t, repo, "checkout", "-q", "-b", "side", hashes[2])
	writeT(t, repo, map[string]string{"side.go": "package side\n"})
	gitT(t, repo, "add", "-A")
	gitT(t, repo, "commit", "-q", "-m", "side")
	gitT(t, repo, "checkout", "-q", "main")
	gitT(t, repo, "merge", "-q", "--no-ff", "-m", "merge", "side")
	_, _, err := rangeCommits(context.Background(), repo, hashes[0], "main")
	if err == nil || !strings.Contains(err.Error(), "not linear") {
		t.Errorf("a range with a merge: %v", err)
	}
	_, _, err = rangeCommits(context.Background(), repo, "side", hashes[3])
	if err == nil || !strings.Contains(err.Error(), "not an ancestor") {
		t.Errorf("a base off the range: %v", err)
	}
}

// -branch refuses a branch a worktree has checked out.
func TestBranchFree(t *testing.T) {
	t.Parallel()
	repo, _ := seriesRepo(t)
	gitT(t, repo, "branch", "other")
	if err := branchFree(context.Background(), repo, "main"); err == nil {
		t.Error("main, checked out, was taken")
	}
	if err := branchFree(context.Background(), repo, "other"); err != nil {
		t.Error(err)
	}
}

// A commit's input: the base's solved pads; the base's solved targets file
// where the commit did not change it, its change merged in where it did;
// and a file the base has not, the commit's own.
func TestInputFiles(t *testing.T) {
	t.Parallel()
	orig := map[string][]byte{
		padRel:     []byte("old pads"),
		targetsRel: []byte(testLock("1", "end")),
	}
	solved := map[string][]byte{
		padRel:     []byte("solved pads"),
		targetsRel: []byte(testLock("2", "end")),
	}
	tree := map[string][]byte{
		padRel:     []byte("the commit's stale pads"),
		targetsRel: []byte(testLock("1", "end")),
		eqRel: []byte(`# the commit's own
`),
	}
	in, err := inputFiles(context.Background(), t.TempDir(), orig, solved, tree, true)
	if err != nil {
		t.Fatal(err)
	}
	if string(in[padRel]) != "solved pads" || string(in[targetsRel]) != testLock("2", "end") || string(in[eqRel]) != string(tree[eqRel]) {
		t.Errorf("unchanged: %q", in)
	}
	// A first try: the commit's own pads, the targets file as with pads.
	if own, err := inputFiles(context.Background(), t.TempDir(), orig, solved, tree, false); err != nil {
		t.Fatal(err)
	} else if string(own[padRel]) != "the commit's stale pads" || string(own[targetsRel]) != testLock("2", "end") {
		t.Errorf("its own pads: %q", own)
	}
	tree[targetsRel] = []byte(testLock("1", "anchor added"))
	if in, err = inputFiles(context.Background(), t.TempDir(), orig, solved, tree, true); err != nil {
		t.Fatal(err)
	}
	if got, want := string(in[targetsRel]), testLock("2", "anchor added"); got != want {
		t.Errorf("merged:\n%s\nwant\n%s", got, want)
	}
	// A pad the commit took away stays away; one it added is its own.
	solved["internal/vm/gone_layoutpad.go"] = []byte("the base's")
	delete(tree, padRel)
	tree["internal/vm/new_layoutpad.go"] = []byte("the commit's")
	if in, err = inputFiles(context.Background(), t.TempDir(), orig, solved, tree, true); err != nil {
		t.Fatal(err)
	}
	if _, ok := in["internal/vm/gone_layoutpad.go"]; ok {
		t.Error("a pad the commit has not was given it")
	}
	if _, ok := in[padRel]; ok {
		t.Error("a pad the commit took away was given back")
	}
	if string(in["internal/vm/new_layoutpad.go"]) != "the commit's" {
		t.Error("a pad the commit added was not kept")
	}
	tree[targetsRel] = []byte(testLock("3", "end"))
	if _, err := inputFiles(context.Background(), t.TempDir(), orig, solved, tree, true); err == nil || !strings.Contains(err.Error(), "conflicts") {
		t.Errorf("a conflicting change: %v", err)
	}
}

// A commit whose levers do not settle from its own files is solved again
// from its parent's solved files, the same whatever the job limit, and the
// run says so with the configuration and the builds it took.
func TestSeriesFallsBackToParent(t *testing.T) {
	t.Parallel()
	repo, _ := seriesRepo(t)
	var tips []string
	for _, jobs := range []int{1, 4} {
		tip, cs, out, err := runSeriesT(repo, jobs, &fakeSteps{unsettle: "three"}, t.TempDir())
		if err != nil {
			t.Fatalf("-j %d: %v\n%s", jobs, err, out)
		}
		tips = append(tips, tip)
		want := "did not settle from its own files: solved again from its parent's (windows/amd64 plain: 3 builds)"
		if !strings.Contains(out, want) {
			t.Errorf("-j %d: no fallback reported:\n%s", jobs, out)
		}
		if !cs[2].again || cs[3].again || cs[0].again {
			t.Errorf("-j %d: solved again: %v %v %v", jobs, cs[0].again, cs[2].again, cs[3].again)
		}
		// Commit three's input pads were commit one's solved ones, which
		// the documentation's commit took as they were.
		if p := gitT(t, repo, "show", tip+"~1:"+padRel); !strings.Contains(p, "from 53 bytes of input pads") {
			t.Errorf("-j %d: commit three's pads: %q", jobs, p)
		}
	}
	if tips[0] != tips[1] {
		t.Errorf("tips %v differ", tips)
	}
}

// The commits are solved in a few slots whose paths are the same in every
// run, so that a package no commit changes compiles once a slot, and a run
// finds what an earlier one built: a package's directory is part of its
// compile's cache key.
func TestSeriesSlotsKeepTheirPaths(t *testing.T) {
	t.Parallel()
	repo, _ := seriesRepo(t)
	root := t.TempDir()
	var runs [][]string
	for range 2 {
		steps := &fakeSteps{}
		if _, _, out, err := runSeriesT(repo, 4, steps, root); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		var where []string
		steps.dirs.Range(func(code, dir any) bool {
			where = append(where, fmt.Sprintf("%q in %s", code, dir))
			return true
		})
		slices.Sort(where)
		runs = append(runs, where)
	}
	// The base and the three commits solved, the commits in the three
	// slots -j 4 makes for one configuration, each commit at the same path
	// in both runs, whatever order the solves ended in.
	dirs := map[string]bool{}
	for _, w := range runs[0] {
		dirs[w[strings.LastIndex(w, " in ")+4:]] = true
	}
	if len(runs[0]) != 4 || len(dirs) != 4 {
		t.Errorf("solved %d times in %d directories, want 4 in 4: %v", len(runs[0]), len(dirs), runs[0])
	}
	if !slices.Equal(runs[0], runs[1]) {
		t.Errorf("the runs solved the commits at other paths:\n%v\n%v", runs[0], runs[1])
	}
	if got := slotCount(32, 8, 46); got != 8 {
		t.Errorf("slotCount(32, 8, 46) = %d, want 8", got)
	}
	if got := slotCount(32, 8, 3); got != 3 {
		t.Errorf("slotCount(32, 8, 3) = %d, want 3", got)
	}
}
