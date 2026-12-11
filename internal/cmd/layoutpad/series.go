package main

// The series mode: -series BASE..TIP pads every commit of a range, several
// at a time in job slots -- worktrees at fixed paths, each checking out
// commit after commit (slotCount, inSlots) -- and writes the range again
// with the solved files.
//
// Each commit is solved from its own tree as it is -- its pads and their
// constants those it has, for a rebase the ones it had on its old parent
// -- with the targets file and the equality lists taken from the base's
// solve, the commit's own change to either merged in three ways (a
// conflict stops the run), never from a commit before it in the range,
// which may or may not have been solved yet: the same range and base give
// the same files whatever -j is and whatever order the solves end in. A
// commit whose levers do not settle from there -- the data levers move
// each other's anchors and are tried a value a build, which from values
// far from the commit's layout can take more builds than a solve has -- is
// solved again from its parent's solved files once they are final, and the
// run names it with the configurations and the builds they took. A
// commit's solution is one of those that put its every anchor at its
// target: where several do, it need not be the one a pass over the
// commits one after another, each from the one before, would find.
//
// The commits' layoutpad processes share one job limit, a token a
// configuration's solve, which a token server of the run hands out
// (parallel.go). Each commit is solved by its own layoutpad, built in its
// worktree, so that a commit that changes the tool is padded by its tool;
// one older than the token server takes as many tokens as it solves
// configurations at once.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

// seriesJobsReserve is the memory the series' default job limit leaves
// free besides its builds: a series run is long, and shares the machine.
const seriesJobsReserve = 15 << 30

// defaultSeriesJobs is the series' job limit without -j: a build to two
// threads, within the memory free now at buildBytes a build. On 128
// threads and 46 commits, 64 jobs took 889 s, 32 took 1,075 s and 16 (a
// layout without slots) 1,424 s.
func defaultSeriesJobs() int {
	n := max(1, runtime.NumCPU()/2)
	if free := freeMemory(); free > 0 {
		n = min(n, int((free-seriesJobsReserve)/buildBytes))
	}
	return max(1, n)
}

// seriesFlags are the flags a series passes on to each commit's layoutpad.
var seriesFlags = []string{"pages", "eq", "v", "reserve", "config"}

// A series is one run of the series mode.
type series struct {
	repo   string   // the repository's root, where its git commands run
	base   string   // the range's base, a commit
	flags  []string // passed on to each commit's layoutpad
	jobs   int
	gen    bool   // run the other generators at each commit and list the stale
	root   string // the run's directory, the same for every run of a repository
	out    io.Writer
	tokens *tokenServer
	steps  seriesSteps
	env    []string   // the environment of the commits' processes
	outMu  sync.Mutex // the commits' lines to out, one at a time
	// gitMu makes the run's worktree additions and removals one at a time.
	gitMu sync.Mutex
	// worktrees are those made and not yet removed, by directory.
	wtMu      sync.Mutex
	worktrees map[string]bool
	// slots are the directories the commits are checked out in, one a job
	// slot, at the same paths in every run (seriesRoot).
	slots []string
}

// seriesSteps are what a series does in a commit's worktree, which the
// tests replace: gen runs the other generators and lists the files they
// change, solve pads the worktree, and check checks it.
type seriesSteps interface {
	gen(ctx context.Context, s *series, wt string) ([]string, error)
	solve(ctx context.Context, s *series, wt string) ([]byte, error)
	check(ctx context.Context, s *series, wt string, configs []string) ([]byte, error)
}

// A seriesCommit is one commit of the range and what its solve made.
type seriesCommit struct {
	i       int
	hash    string
	subject string
	// parent is the commit's first parent, the base for the first.
	parent string
	// asParent is a commit whose change nothing linked into v8bench sees:
	// its files are its parent's, unsolved.
	asParent bool
	// again is a commit solved again from its parent's files, its levers
	// not having settled from the base's.
	again    bool
	fallback []string // each configuration that did not settle, and the builds it took again
	stale    []string
	files    map[string][]byte // the solved files, by slash path
	changed  bool              // its pad files differ from its tree's
	recorded []string          // what it recorded: pages, anchors, equality functions
	out      bytes.Buffer
	err      error
	took     time.Duration
	newHash  string
}

// padFile says whether a repository path is one of the files layoutpad
// writes besides the targets file and the equality lists: a position or
// outer pad, a configuration's constants or an assembly pad.
func padFile(p string) bool {
	if strings.HasPrefix(p, "internal/cmd/layoutpad/") {
		return false
	}
	b := path.Base(p)
	switch {
	case strings.HasSuffix(b, "_layoutpad.go"), strings.HasPrefix(b, "layoutpad_") && strings.HasSuffix(b, ".go"):
		return true
	case strings.HasSuffix(b, ".s") && strings.Contains(b, "_layoutpad_"):
		return true
	}
	return false
}

// generated says whether a path is one of the files a series takes from a
// commit's solve.
func generated(p string) bool {
	return padFile(p) || p == targetsRel || p == eqRel
}

// unlinked says whether a change to the path is one nothing linked into
// v8bench sees: a test, a test's data or documentation.
func unlinked(p string) bool {
	return strings.HasSuffix(p, "_test.go") || strings.HasSuffix(p, ".md") ||
		strings.HasPrefix(p, "docs/") || strings.Contains("/"+p, "/testdata/")
}

// parseRange splits BASE..TIP.
func parseRange(r string) (base, tip string, err error) {
	base, tip, ok := strings.Cut(r, "..")
	if !ok || base == "" || tip == "" || strings.HasPrefix(tip, ".") {
		return "", "", fmt.Errorf("-series %q: want BASE..TIP", r)
	}
	return base, tip, nil
}

// git runs a git command in dir and returns its output.
func git(ctx context.Context, dir string, env []string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git %s: %v\n%s", strings.Join(args, " "), err, stderr.Bytes())
	}
	return out, nil
}

func gitLine(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := git(ctx, dir, nil, args...)
	return strings.TrimSpace(string(out)), err
}

// rangeCommits lists BASE..TIP's commits, oldest first, refusing a range
// that is not a line of commits on the base.
func rangeCommits(ctx context.Context, repo, base, tip string) (string, []*seriesCommit, error) {
	b, err := gitLine(ctx, repo, "rev-parse", "--verify", base+"^{commit}")
	if err != nil {
		return "", nil, err
	}
	t, err := gitLine(ctx, repo, "rev-parse", "--verify", tip+"^{commit}")
	if err != nil {
		return "", nil, err
	}
	if _, err := git(ctx, repo, nil, "merge-base", "--is-ancestor", b, t); err != nil {
		return "", nil, fmt.Errorf("-series: %s is not an ancestor of %s", base, tip)
	}
	merges, err := gitLine(ctx, repo, "rev-list", "--min-parents=2", b+".."+t)
	if err != nil {
		return "", nil, err
	}
	if merges != "" {
		return "", nil, fmt.Errorf("-series: %s..%s is not linear: it has merges", base, tip)
	}
	out, err := gitLine(ctx, repo, "rev-list", "--reverse", "--format=%H %P%x09%s", "--no-commit-header", b+".."+t)
	if err != nil {
		return "", nil, err
	}
	var cs []*seriesCommit
	for _, line := range strings.Split(out, "\n") {
		if line == "" {
			continue
		}
		head, subject, _ := strings.Cut(line, "\t")
		f := strings.Fields(head)
		if len(f) != 2 {
			return "", nil, fmt.Errorf("-series: cannot read %q", line)
		}
		cs = append(cs, &seriesCommit{i: len(cs), hash: f[0], parent: f[1], subject: subject})
	}
	if len(cs) == 0 {
		return "", nil, fmt.Errorf("-series: %s..%s has no commits", base, tip)
	}
	prev := b
	for _, c := range cs {
		if c.parent != prev {
			return "", nil, fmt.Errorf("-series: %s..%s is not one line of commits from %s", base, tip, base)
		}
		prev = c.hash
	}
	return b, cs, nil
}

// changedPaths lists the paths a commit changes against its parent.
func changedPaths(ctx context.Context, repo, parent, commit string) ([]string, error) {
	out, err := git(ctx, repo, nil, "diff-tree", "-r", "--no-renames", "--name-only", "-z", parent, commit)
	if err != nil {
		return nil, err
	}
	var ps []string
	for _, p := range strings.Split(string(out), "\x00") {
		if p != "" {
			ps = append(ps, p)
		}
	}
	return ps, nil
}

// treeFiles reads the generated files of a commit's tree, by slash path.
func treeFiles(ctx context.Context, repo, commit string) (map[string][]byte, error) {
	out, err := git(ctx, repo, nil, "ls-tree", "-r", "-z", "--name-only", commit)
	if err != nil {
		return nil, err
	}
	files := map[string][]byte{}
	for _, p := range strings.Split(string(out), "\x00") {
		if p == "" || !generated(p) {
			continue
		}
		b, err := git(ctx, repo, nil, "cat-file", "blob", commit+":"+p)
		if err != nil {
			return nil, err
		}
		files[p] = b
	}
	return files, nil
}

// diskFiles reads the generated files of a worktree, by slash path.
func diskFiles(wt string) (map[string][]byte, error) {
	files := map[string][]byte{}
	err := filepath.WalkDir(wt, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(wt, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if rel == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if !generated(rel) {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		files[rel] = bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n"))
		return nil
	})
	return files, err
}

// mergeFile merges theirs' change from orig into ours, three ways, as git
// merge-file does; a conflict is an error.
func mergeFile(ctx context.Context, dir, name string, ours, orig, theirs []byte) ([]byte, error) {
	tmp, err := os.MkdirTemp(dir, "merge")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	paths := make([]string, 3)
	for i, b := range [][]byte{ours, orig, theirs} {
		paths[i] = filepath.Join(tmp, fmt.Sprint(i))
		if err := os.WriteFile(paths[i], b, 0o644); err != nil {
			return nil, err
		}
	}
	cmd := exec.CommandContext(ctx, "git", "merge-file", "-p", paths[0], paths[1], paths[2])
	out, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		// It exits with the number of conflicts, up to 127, and with a
		// negative status, 255, on an error of its own.
		if errors.As(err, &exit) && exit.ExitCode() > 0 && exit.ExitCode() < 128 {
			return nil, fmt.Errorf("%s: the commit's change conflicts with the base's solved file", name)
		}
		return nil, fmt.Errorf("git merge-file: %v", err)
	}
	return out, nil
}

// inputFiles is what a commit is solved from: the pad files its tree has,
// as they are -- or, with pads, the solved one of each where solved has it
// and its own where not; a pad the commit took away stays away, since
// layoutpad writes the positions it lists and removes none -- and its
// targets file and equality lists merged into solved's where it changed
// them against orig.
func inputFiles(ctx context.Context, dir string, baseOrig, baseSolved, tree map[string][]byte, pads bool) (map[string][]byte, error) {
	in := map[string][]byte{}
	for p, b := range tree {
		if !padFile(p) {
			continue
		}
		if solved, ok := baseSolved[p]; ok && pads {
			b = solved
		}
		in[p] = b
	}
	for _, p := range []string{targetsRel, eqRel} {
		solved, ok := baseSolved[p]
		if !ok {
			// A file the base has not: the commit's own, if it has one.
			if mine, ok := tree[p]; ok {
				in[p] = mine
			}
			continue
		}
		mine, ok := tree[p]
		if !ok || bytes.Equal(mine, baseOrig[p]) {
			in[p] = solved
			continue
		}
		m, err := mergeFile(ctx, dir, p, solved, baseOrig[p], mine)
		if err != nil {
			return nil, err
		}
		in[p] = m
	}
	return in, nil
}

// overlay replaces a worktree's generated files with files.
func overlay(wt string, files map[string][]byte) error {
	old, err := diskFiles(wt)
	if err != nil {
		return err
	}
	for p := range old {
		if err := os.Remove(filepath.Join(wt, filepath.FromSlash(p))); err != nil {
			return err
		}
	}
	for p, b := range files {
		if err := os.WriteFile(filepath.Join(wt, filepath.FromSlash(p)), b, 0o644); err != nil {
			return err
		}
	}
	return nil
}

// checkout puts commit in the worktree at dir, which it makes the first
// time: a slot keeps its path from commit to commit, so that a package
// none of them changes is compiled once a slot, not once a commit -- a
// package's directory is part of its compile's cache key.
func (s *series) checkout(ctx context.Context, dir, commit string) error {
	s.wtMu.Lock()
	made := s.worktrees[dir]
	// Kept before it is made, so that an add cut short is removed too.
	s.worktrees[dir] = true
	s.wtMu.Unlock()
	if !made {
		s.gitMu.Lock()
		defer s.gitMu.Unlock()
		_, err := git(ctx, s.repo, nil, "worktree", "add", "--force", "--detach", "--quiet", dir, commit)
		return err
	}
	if _, err := git(ctx, dir, nil, "checkout", "--quiet", "--force", "--detach", commit); err != nil {
		return err
	}
	_, err := git(ctx, dir, nil, "clean", "-d", "--force", "--quiet")
	return err
}

// removeWorktree removes a worktree of the run, and the layoutpad built
// beside it.
func (s *series) removeWorktree(wt string) error {
	s.gitMu.Lock()
	defer s.gitMu.Unlock()
	_, err := git(context.Background(), s.repo, nil, "worktree", "remove", "--force", wt)
	if err != nil {
		// What git could not remove -- a file a process still had open, an
		// add cut short -- goes by hand: the worktree's record in the
		// repository, which its .git file names, then the worktree. The
		// repository's other records are not touched (no prune).
		if b, rerr := os.ReadFile(filepath.Join(wt, ".git")); rerr == nil {
			if dir, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "gitdir: "); ok && strings.Contains(filepath.ToSlash(dir), "/worktrees/") {
				os.RemoveAll(dir)
			}
		}
		if rerr := os.RemoveAll(wt); rerr == nil {
			err = nil
		}
	}
	if tools, _ := filepath.Glob(wt + ".layoutpad*"); len(tools) > 0 {
		for _, t := range tools {
			os.Remove(t)
		}
	}
	s.wtMu.Lock()
	delete(s.worktrees, wt)
	s.wtMu.Unlock()
	return err
}

// seriesRoot is the run's directory for the repository at repo, under
// dir: the same path in every run, so that its slots' paths are, and a
// commit's builds find what an earlier run's put in the build cache.
func seriesRoot(dir, repo string) string {
	sum := sha256.Sum256([]byte(filepath.Clean(repo)))
	return filepath.Join(dir, fmt.Sprintf("layoutpad-series-%x", sum[:4]))
}

// takeRoot makes the run's directory, refusing one another run holds (its
// lock file), and removing what a run that ended without its cleanup left.
func (s *series) takeRoot(ctx context.Context) error {
	if s.root == "" {
		s.root = os.TempDir()
	}
	s.root = seriesRoot(s.root, s.repo)
	lock := filepath.Join(s.root, "lock")
	if _, err := os.Stat(lock); err == nil {
		return fmt.Errorf("-series: %s holds a run of this repository's (remove it if none is going)", s.root)
	}
	if entries, err := os.ReadDir(s.root); err == nil {
		for _, e := range entries {
			if wt := filepath.Join(s.root, e.Name()); e.IsDir() {
				if _, err := os.Stat(filepath.Join(wt, ".git")); err == nil {
					s.removeWorktree(wt)
				}
			}
		}
		if err := os.RemoveAll(s.root); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(s.root, 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(lock, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("-series: %s holds a run of this repository's (remove it if none is going)", s.root)
	}
	fmt.Fprintf(f, "%d\n", os.Getpid())
	return f.Close()
}

// cleanup removes every worktree of the run that is left, and its
// directory: the run's own worktrees, not the repository's others.
func (s *series) cleanup() {
	s.wtMu.Lock()
	left := make([]string, 0, len(s.worktrees))
	for wt := range s.worktrees {
		left = append(left, wt)
	}
	s.wtMu.Unlock()
	for _, wt := range left {
		s.removeWorktree(wt)
	}
	os.RemoveAll(s.root)
}

// envFor is the environment of a commit's processes: the run's, the
// toolchain the commit's targets name, and a job's share of the threads.
func (s *series) envFor(wt string) []string {
	env := append(os.Environ(), s.env...)
	if lock, err := os.ReadFile(filepath.Join(wt, filepath.FromSlash(targetsRel))); err == nil {
		if tc := toolchainOf(lock); tc != "" {
			env = append(env, "GOTOOLCHAIN="+tc)
		}
	}
	// A job is one build, and a build left alone runs a compile to a
	// thread: each takes its share of the threads, so that the series'
	// jobs together run about as many compiles as the machine has threads.
	return append(env, "GOMAXPROCS="+fmt.Sprint(cpuShare(runtime.NumCPU(), s.jobs)))
}

// cpuShare is each of jobs builds' share of cpus threads, at least one.
func cpuShare(cpus, jobs int) int {
	return max(1, cpus/max(1, jobs))
}

// toolchainOf is the toolchain a targets file names.
func toolchainOf(lock []byte) string {
	for _, line := range strings.Split(string(lock), "\n") {
		if f := strings.Fields(line); len(f) == 2 && f[0] == "toolchain" {
			return f[1]
		}
	}
	return ""
}

// note records what a commit's solve changed of its tree and recorded of
// its input.
func (c *seriesCommit) note(tree, in map[string][]byte) {
	for p, b := range c.files {
		if padFile(p) && !bytes.Equal(tree[p], b) {
			c.changed = true
		}
	}
	for p := range tree {
		if _, ok := c.files[p]; !ok && padFile(p) {
			c.changed = true
		}
	}
	if !bytes.Equal(c.files[targetsRel], in[targetsRel]) {
		c.recorded = append(c.recorded, "targets")
	}
	if !bytes.Equal(c.files[eqRel], in[eqRel]) {
		c.recorded = append(c.recorded, "equality functions")
	}
}

// rewrite writes the range again on the base, each commit's tree with its
// solved files, its message, author and dates kept. It writes objects
// alone: no branch, index or working tree of the repository changes.
func rewrite(ctx context.Context, repo, root string, newBase string, cs []*seriesCommit) (string, error) {
	index := filepath.Join(root, "series.index")
	env := []string{"GIT_INDEX_FILE=" + index}
	parent := newBase
	for _, c := range cs {
		if _, err := git(ctx, repo, env, "read-tree", c.hash); err != nil {
			return "", err
		}
		out, err := git(ctx, repo, env, "ls-files", "-z")
		if err != nil {
			return "", err
		}
		var drop []string
		for _, p := range strings.Split(string(out), "\x00") {
			if p != "" && generated(p) {
				drop = append(drop, p)
			}
		}
		if len(drop) > 0 {
			if err := gitStdin(ctx, repo, env, strings.Join(drop, "\x00")+"\x00", "update-index", "--force-remove", "-z", "--stdin"); err != nil {
				return "", err
			}
		}
		paths := slices.Sorted(mapKeys(c.files))
		var info strings.Builder
		for _, p := range paths {
			blob, err := hashObject(ctx, repo, c.files[p])
			if err != nil {
				return "", err
			}
			fmt.Fprintf(&info, "100644 %s\t%s\x00", blob, p)
		}
		if info.Len() > 0 {
			if err := gitStdin(ctx, repo, env, info.String(), "update-index", "--add", "-z", "--index-info"); err != nil {
				return "", err
			}
		}
		t, err := git(ctx, repo, env, "write-tree")
		if err != nil {
			return "", err
		}
		hash, err := commitLike(ctx, repo, c.hash, strings.TrimSpace(string(t)), parent)
		if err != nil {
			return "", err
		}
		c.newHash = hash
		parent = hash
	}
	os.Remove(index)
	return parent, nil
}

func mapKeys(m map[string][]byte) func(func(string) bool) {
	return func(yield func(string) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}

func gitStdin(ctx context.Context, repo string, env []string, stdin string, args ...string) error {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = repo
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdin = strings.NewReader(stdin)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return nil
}

func hashObject(ctx context.Context, repo string, b []byte) (string, error) {
	cmd := exec.CommandContext(ctx, "git", "hash-object", "-w", "--stdin")
	cmd.Dir = repo
	cmd.Stdin = bytes.NewReader(b)
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git hash-object: %v", err)
	}
	return strings.TrimSpace(string(out)), nil
}

// commitLike writes a commit of tree on parent with the message, author
// and committer of the commit orig, and returns its hash.
func commitLike(ctx context.Context, repo, orig, tree, parent string) (string, error) {
	raw, err := git(ctx, repo, nil, "cat-file", "commit", orig)
	if err != nil {
		return "", err
	}
	head, msg, ok := bytes.Cut(raw, []byte("\n\n"))
	if !ok {
		head, msg = raw, nil
	}
	var env []string
	for _, line := range strings.Split(string(head), "\n") {
		key, val, _ := strings.Cut(line, " ")
		var who string
		switch key {
		case "author":
			who = "AUTHOR"
		case "committer":
			who = "COMMITTER"
		case "encoding":
			return "", fmt.Errorf("-series: %s has an encoding header, which the series mode does not keep", orig)
		default:
			continue
		}
		// NAME <EMAIL> SECONDS ZONE
		lt := strings.LastIndex(val, " <")
		gt := strings.LastIndex(val, "> ")
		if lt < 0 || gt < lt {
			return "", fmt.Errorf("-series: cannot read %s's %s line", orig, key)
		}
		env = append(env, "GIT_"+who+"_NAME="+val[:lt], "GIT_"+who+"_EMAIL="+val[lt+2:gt], "GIT_"+who+"_DATE="+val[gt+2:])
	}
	cmd := exec.CommandContext(ctx, "git", "commit-tree", tree, "-p", parent)
	cmd.Dir = repo
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdin = bytes.NewReader(msg)
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git commit-tree: %v", err)
	}
	return strings.TrimSpace(string(out)), nil
}

// seriesMain runs the series mode over r, BASE..TIP, in the repository at
// repo, and prints the new tip; with branch, it points that branch at it.
func seriesMain(repo, r string, s *series, branch string) error {
	base, tip, err := parseRange(r)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if branch != "" {
		if err := branchFree(ctx, repo, branch); err != nil {
			return err
		}
	}
	tipHash, err := gitLine(ctx, repo, "rev-parse", "--verify", tip+"^{commit}")
	if err != nil {
		return err
	}
	newTip, cs, err := s.run(ctx, repo, base, tip)
	if err != nil {
		return err
	}
	s.summary(cs)
	s.cacheNote(ctx)
	fmt.Fprintf(s.out, "layoutpad: the series' new tip: %s\n", newTip)
	if branch != "" {
		// A new branch, or one at TIP, which it then moves from.
		old := ""
		if at, err := gitLine(ctx, repo, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch); err == nil {
			if at != tipHash {
				return fmt.Errorf("-branch %s is at %s, not at %s: the new tip is %s", branch, short(at), tip, newTip)
			}
			old = tipHash
		}
		if _, err := git(ctx, repo, nil, "update-ref", "refs/heads/"+branch, newTip, old); err != nil {
			return err
		}
		fmt.Fprintf(s.out, "layoutpad: %s is at %s\n", branch, newTip)
	}
	return nil
}

// cacheNote prints the size of the build cache the commits shared: each
// solve's builds compile package vm anew with its constants, a few GB a
// commit, which Go's cache keeps until they age out.
func (s *series) cacheNote(ctx context.Context) {
	cmd := exec.CommandContext(ctx, "go", "env", "GOCACHE")
	cmd.Env = append(os.Environ(), s.env...)
	out, err := cmd.Output()
	dir := strings.TrimSpace(string(out))
	if err != nil || dir == "" || dir == "off" {
		return
	}
	var size int64
	filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if info, err := d.Info(); err == nil {
				size += info.Size()
			}
		}
		return nil
	})
	fmt.Fprintf(s.out, "layoutpad: the build cache %s holds %.1f GB: go clean -cache trims it, or give a series a GOCACHE of its own and remove it after\n", dir, float64(size)/(1<<30))
}

// branchFree refuses a branch that a worktree has checked out: the series
// mode changes no working tree.
func branchFree(ctx context.Context, repo, branch string) error {
	out, err := git(ctx, repo, nil, "worktree", "list", "--porcelain")
	if err != nil {
		return err
	}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.TrimSpace(line) == "branch refs/heads/"+branch {
			return fmt.Errorf("-branch %s is checked out in a worktree: the series mode changes no working tree", branch)
		}
	}
	return nil
}

// run pads BASE..TIP and writes it again, returning the new tip and the
// commits.
func (s *series) run(ctx context.Context, repo, base, tip string) (string, []*seriesCommit, error) {
	s.repo = repo
	baseHash, cs, err := rangeCommits(ctx, repo, base, tip)
	if err != nil {
		return "", nil, err
	}
	s.base = baseHash
	s.worktrees = map[string]bool{}
	if err := s.takeRoot(ctx); err != nil {
		return "", nil, err
	}
	defer s.cleanup()
	if s.tokens, err = startTokenServer(s.jobs); err != nil {
		return "", nil, err
	}
	defer s.tokens.close()
	for _, c := range cs[1:] {
		ps, err := changedPaths(ctx, repo, c.parent, c.hash)
		if err != nil {
			return "", nil, err
		}
		c.asParent = !slices.ContainsFunc(ps, func(p string) bool { return !unlinked(p) })
	}
	start := time.Now()

	// The base, solved as the commits are: its files are every commit's
	// input. Meanwhile every commit's worktree is made and its other
	// generators checked, so that a stale commit stops the run before any
	// is solved.
	baseOrig, err := treeFiles(ctx, repo, baseHash)
	if err != nil {
		return "", nil, err
	}
	var solved []*seriesCommit
	for _, c := range cs {
		if !c.asParent {
			solved = append(solved, c)
		}
	}
	lock, err := git(ctx, repo, nil, "cat-file", "blob", baseHash+":"+targetsRel)
	if err != nil {
		return "", nil, err
	}
	for i := range slotCount(s.jobs, strings.Count("\n"+string(lock), "\nconfig "), len(solved)) {
		s.slots = append(s.slots, filepath.Join(s.root, fmt.Sprintf("s%02d", i)))
	}
	var (
		baseSolved map[string][]byte
		baseOut    []byte
		baseErr    error
		baseDone   = make(chan struct{})
	)
	go func() {
		defer close(baseDone)
		baseSolved, baseOut, baseErr = s.solveBase(ctx, baseHash)
	}()
	s.inSlots(solved, func(c *seriesCommit, dir string) {
		c.err = s.prepare(ctx, c, dir)
	})
	<-baseDone
	if baseErr != nil {
		s.out.Write(baseOut)
		return "", nil, fmt.Errorf("the base %s: %w", short(baseHash), baseErr)
	}
	for p, b := range baseSolved {
		if !bytes.Equal(baseOrig[p], b) {
			fmt.Fprintf(s.out, "layoutpad: the base %s was not at its targets: its solved files are the commits' input\n", short(baseHash))
			break
		}
	}
	fmt.Fprintf(s.out, "layoutpad: the base solved and the commits prepared in %s\n", time.Since(start).Round(time.Second))
	var stale []string
	for _, c := range solved {
		if c.err != nil {
			s.out.Write(c.out.Bytes())
			return "", nil, fmt.Errorf("%s %s: %w", short(c.hash), c.subject, c.err)
		}
		for _, p := range c.stale {
			stale = append(stale, fmt.Sprintf("%s %s: %s", short(c.hash), c.subject, p))
		}
	}
	if len(stale) > 0 {
		for _, line := range stale {
			fmt.Fprintf(s.out, "layoutpad: stale: %s\n", line)
		}
		return "", nil, fmt.Errorf("-series: %d files of the range are not what their generators make: run go generate ./internal/vm at those commits first", len(stale))
	}
	s.inSlots(solved, func(c *seriesCommit, dir string) {
		c.err = s.finish(ctx, c, dir, baseOrig, baseSolved, false)
		s.outMu.Lock()
		fmt.Fprintf(s.out, "layoutpad: %s solved in %s\n", short(c.hash), c.took.Round(time.Second))
		s.outMu.Unlock()
	})
	for _, c := range solved {
		if c.err != nil && !unsettled(c) {
			s.out.Write(c.out.Bytes())
			return "", nil, fmt.Errorf("%s %s: %w", short(c.hash), c.subject, c.err)
		}
	}
	// A commit whose levers did not settle from its own files -- its data
	// levers, which move each other's anchors and are tried a value a
	// build, can need more builds from values far from its layout -- is
	// solved again from its parent's solved files, in the range's order,
	// so that its parent's are final first.
	for i, c := range cs {
		parentFiles, parentHash := baseSolved, baseHash
		if i > 0 {
			parentFiles, parentHash = cs[i-1].files, cs[i-1].hash
		}
		switch {
		case c.asParent:
			c.files = parentFiles
		case c.err != nil:
			configs := unsettledConfigs(c)
			c.out.Reset()
			if c.err = s.retry(ctx, c, parentHash, parentFiles); c.err != nil {
				s.out.Write(c.out.Bytes())
				return "", nil, fmt.Errorf("%s %s: %w", short(c.hash), c.subject, c.err)
			}
			for _, cfg := range configs {
				c.fallback = append(c.fallback, cfg+": "+buildsOf(c.out.String(), cfg))
			}
			fmt.Fprintf(s.out, "layoutpad: %s did not settle from its own files: solved again from its parent's (%s)\n", short(c.hash), strings.Join(c.fallback, "; "))
		}
	}
	fmt.Fprintf(s.out, "layoutpad: the series solved in %s\n", time.Since(start).Round(time.Second))
	newTip, err := rewrite(ctx, repo, s.root, baseHash, cs)
	return newTip, cs, err
}

// solveBase solves the base in a worktree of its own and returns its
// files.
func (s *series) solveBase(ctx context.Context, base string) (map[string][]byte, []byte, error) {
	wt := filepath.Join(s.root, "base")
	if err := s.checkout(ctx, wt, base); err != nil {
		return nil, nil, err
	}
	out, err := s.steps.solve(ctx, s, wt)
	var files map[string][]byte
	if err == nil {
		files, err = diskFiles(wt)
	}
	if rerr := s.removeWorktree(wt); err == nil {
		err = rerr
	}
	return files, out, err
}

// slotCount is how many commits are worked on at once: twice as many as
// the jobs fill with a commit's configurations, so that the jobs a commit
// leaves while its last configuration solves have another to go to, and
// no more than the commits.
func slotCount(jobs, configs, commits int) int {
	return max(1, min(commits, 2*((jobs+max(1, configs)-1)/max(1, configs))))
}

// inSlots runs f for every commit, a commit to a slot at a time: the i'th
// commit in slot i mod the slots, each slot's in the range's order, so that
// a commit is checked out at the same path in every run of the range and
// its builds find an earlier run's in the cache. The token server limits
// the work.
func (s *series) inSlots(cs []*seriesCommit, f func(c *seriesCommit, dir string)) {
	var wg sync.WaitGroup
	for j, dir := range s.slots {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := j; i < len(cs); i += len(s.slots) {
				f(cs[i], dir)
			}
		}()
	}
	wg.Wait()
}

// prepare checks a commit's other generated files, in a slot.
func (s *series) prepare(ctx context.Context, c *seriesCommit, dir string) error {
	if !s.gen {
		return nil
	}
	err := s.checkout(ctx, dir, c.hash)
	if err == nil {
		c.stale, err = s.steps.gen(ctx, s, dir)
	}
	return err
}

// finish solves a commit in a slot from its tree and its input files
// (inputFiles), checks it and keeps its files.
func (s *series) finish(ctx context.Context, c *seriesCommit, dir string, baseOrig, baseSolved map[string][]byte, pads bool) error {
	start := time.Now()
	defer func() { c.took = time.Since(start) }()
	if err := s.checkout(ctx, dir, c.hash); err != nil {
		return err
	}
	tree, err := diskFiles(dir)
	if err != nil {
		return err
	}
	in, err := inputFiles(ctx, s.root, baseOrig, baseSolved, tree, pads)
	if err != nil {
		return err
	}
	if err := overlay(dir, in); err != nil {
		return err
	}
	out, err := s.steps.solve(ctx, s, dir)
	c.out.Write(out)
	if err != nil {
		return err
	}
	configs, err := s.configs(dir)
	if err != nil {
		return err
	}
	out, err = s.steps.check(ctx, s, dir, configs)
	c.out.Write(out)
	if err != nil {
		return err
	}
	if c.files, err = diskFiles(dir); err != nil {
		return err
	}
	c.note(tree, in)
	return nil
}

// unsettled says whether a commit's solve failed for its levers not
// settling, which another start may get past.
func unsettled(c *seriesCommit) bool {
	return c.err != nil && len(unsettledConfigs(c)) > 0
}

// unsettledConfigs are the configurations whose levers did not settle in a
// commit's solve, as its layoutpad printed them.
func unsettledConfigs(c *seriesCommit) []string {
	var names []string
	for _, line := range strings.Split(c.out.String(), "\n") {
		if cfg, ok := strings.CutSuffix(strings.TrimSpace(line), ": the levers did not settle"); ok {
			names = append(names, strings.TrimPrefix(cfg, "layoutpad: "))
		}
	}
	return names
}

// buildsOf is how many builds a configuration's solve took, as a
// layoutpad's output says it.
func buildsOf(out, cfg string) string {
	for _, line := range strings.Split(out, "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), cfg+": every anchor at its target in "); ok {
			if n, _, ok := strings.Cut(rest, " "); ok {
				return n + " builds"
			}
		}
	}
	return "builds not reported"
}

// retry solves a commit again, in the first slot, from its parent's solved
// files, its parent's tree the original its changes are merged against.
func (s *series) retry(ctx context.Context, c *seriesCommit, parent string, parentFiles map[string][]byte) error {
	parentOrig, err := treeFiles(ctx, s.repo, parent)
	if err != nil {
		return err
	}
	c.again = true
	return s.finish(ctx, c, s.slots[0], parentOrig, parentFiles, true)
}

// configs are the configurations a commit is checked in: those -config
// names, or every one its targets file has.
func (s *series) configs(wt string) ([]string, error) {
	for _, f := range s.flags {
		if v, ok := strings.CutPrefix(f, "-config="); ok && v != "" {
			return strings.Split(v, ","), nil
		}
	}
	t, err := readTargets(filepath.Join(wt, filepath.FromSlash(targetsRel)))
	if err != nil {
		return nil, err
	}
	var names []string
	for _, c := range t.configs {
		names = append(names, c.goos+"/"+c.goarch+"/"+c.kind())
	}
	return names, nil
}

func short(h string) string { return h[:min(len(h), 9)] }

// summary prints what each commit's solve did.
func (s *series) summary(cs []*seriesCommit) {
	for _, c := range cs {
		what := "pads unchanged"
		if c.changed {
			what = "pads changed"
		}
		if len(c.recorded) > 0 {
			what += ", recorded " + strings.Join(c.recorded, " and ")
		}
		took := c.took.Round(time.Second).String()
		if c.asParent {
			what, took = "its parent's files: it changes nothing v8bench links", "-"
		}
		if c.again {
			what += ", solved again from its parent's files (" + strings.Join(c.fallback, "; ") + ")"
		}
		fmt.Fprintf(s.out, "%s -> %s %s: %s (%s)\n", short(c.hash), short(c.newHash), c.subject, what, took)
	}
}

// waitDelay is how long a cancelled run waits for the output of a
// process it killed: the builds a killed layoutpad started may hold it open.
const waitDelay = 10 * time.Second

// toolSteps are a series' steps in earnest: each commit's own layoutpad,
// and its go:generate lines in internal/vm but layoutpad's.
type toolSteps struct{}

// tool builds a worktree's layoutpad beside it, and says whether it takes
// tokens from the series' server itself.
func (toolSteps) tool(ctx context.Context, s *series, wt string) (string, bool, error) {
	exe := wt + ".layoutpad"
	if runtime.GOOS == "windows" {
		exe += ".exe"
	}
	{
		// Built at every commit, which may have changed it; the build
		// cache has it where it did not.
		release, err := s.tokens.take(1)
		if err != nil {
			return "", false, err
		}
		cmd := exec.CommandContext(ctx, "go", "build", "-o", exe, "./internal/cmd/layoutpad")
		cmd.WaitDelay = waitDelay
		cmd.Dir = wt
		cmd.Env = s.envFor(wt)
		out, err := cmd.CombinedOutput()
		release()
		if err != nil {
			return "", false, fmt.Errorf("building layoutpad: %v\n%s", err, out)
		}
	}
	src, err := os.ReadFile(filepath.Join(wt, "internal", "cmd", "layoutpad", "parallel.go"))
	return exe, err == nil && bytes.Contains(src, []byte(jobServerEnv)), nil
}

// runTool runs a worktree's layoutpad with args, under the series' tokens:
// a tool that takes them itself is given the server, one older takes n
// tokens and solves n configurations at once.
func (t toolSteps) runTool(ctx context.Context, s *series, wt string, n int, args ...string) ([]byte, error) {
	exe, tokens, err := t.tool(ctx, s, wt)
	if err != nil {
		return nil, err
	}
	env := s.envFor(wt)
	if tokens {
		env = append(env, jobServerEnv+"="+s.tokens.addr)
		args = append(args, "-j", fmt.Sprint(n))
	} else {
		n = min(n, s.jobs)
		release, err := s.tokens.take(n)
		if err != nil {
			return nil, err
		}
		defer release()
		args = append(args, "-j", fmt.Sprint(n))
	}
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.WaitDelay = waitDelay
	cmd.Dir = wt
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("layoutpad %s: %v", strings.Join(args, " "), err)
	}
	return out, nil
}

func (t toolSteps) solve(ctx context.Context, s *series, wt string) ([]byte, error) {
	n, err := s.configs(wt)
	if err != nil {
		return nil, err
	}
	return t.runTool(ctx, s, wt, len(n), s.flags...)
}

func (t toolSteps) check(ctx context.Context, s *series, wt string, configs []string) ([]byte, error) {
	return t.runTool(ctx, s, wt, len(configs), "-check", "-config", strings.Join(configs, ","))
}

// gen runs the worktree's go:generate lines in internal/vm but layoutpad's,
// in the order go generate runs them, and lists the files they change.
func (toolSteps) gen(ctx context.Context, s *series, wt string) ([]string, error) {
	dir := filepath.Join(wt, filepath.FromSlash(vmDir))
	names, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		return nil, err
	}
	slices.Sort(names)
	var lines [][]string
	for _, name := range names {
		b, err := os.ReadFile(name)
		if err != nil {
			return nil, err
		}
		for _, line := range strings.Split(string(b), "\n") {
			if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "//go:generate "); ok && !strings.Contains(rest, "layoutpad") {
				lines = append(lines, strings.Fields(rest))
			}
		}
	}
	release, err := s.tokens.take(1)
	if err != nil {
		return nil, err
	}
	defer release()
	for _, f := range lines {
		cmd := exec.CommandContext(ctx, f[0], f[1:]...)
		cmd.WaitDelay = waitDelay
		cmd.Dir = dir
		cmd.Env = s.envFor(wt)
		if out, err := cmd.CombinedOutput(); err != nil {
			return nil, fmt.Errorf("go:generate %s: %v\n%s", strings.Join(f, " "), err, out)
		}
	}
	out, err := git(ctx, wt, nil, "status", "--porcelain", "-z", "--untracked-files=no")
	if err != nil {
		return nil, err
	}
	var stale []string
	for _, e := range strings.Split(string(out), "\x00") {
		if len(e) > 3 {
			stale = append(stale, e[3:])
		}
	}
	return stale, nil
}
