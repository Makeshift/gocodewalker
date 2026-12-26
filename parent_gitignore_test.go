// SPDX-License-Identifier: MIT

package gocodewalker

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// These tests start the walk below the root of a repository, where git still
// applies every .gitignore between the root and the starting directory.

// writeTree creates each file, with its parent directories, under dir.
func writeTree(t *testing.T, dir string, files map[string]string) {
	t.Helper()

	for name, body := range files {
		writeFile(t, filepath.Join(dir, filepath.FromSlash(name)), body)
	}
}

// gitIgnoresDir reports whether git ignores the directory at rel.
func gitIgnoresDir(t *testing.T, dir, home, rel string) bool {
	t.Helper()

	cmd := exec.Command("git", "check-ignore", "-q", rel)
	cmd.Dir = dir
	cmd.Env = gitEnv(home)

	err := cmd.Run()
	var exit *exec.ExitError
	if err != nil && (!errors.As(err, &exit) || exit.ExitCode() != 1) {
		t.Fatalf("git check-ignore %s: %v", rel, err)
	}

	return err == nil
}

// requireSameAsGit walks dir and requires exactly the files git lists from it.
func requireSameAsGit(t *testing.T, dir, home string) {
	t.Helper()

	want := gitSurvivors(t, dir, home)
	got := walkerSurvivors(t, dir)
	if !slices.Equal(got, want) {
		t.Errorf("walker and git disagree\n only git:    %v\n only walker: %v", missing(want, got), missing(got, want))
	}
}

func requireGit(t *testing.T) {
	t.Helper()

	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
}

// collect runs a configured walker and returns the sorted locations it emits.
func collect(t *testing.T, walker *FileWalker, queue <-chan *File) []string {
	t.Helper()

	done := make(chan error, 1)
	go func() { done <- walker.Start() }()

	var out []string
	for file := range queue {
		out = append(out, file.Location)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	sort.Strings(out)

	return out
}

// TestParentGitIgnoreConformance starts a walk in every directory of every
// conformance fixture, not only its root.
func TestParentGitIgnoreConformance(t *testing.T) {
	requireGit(t)

	cases := append(gitConformanceCases(),
		gitConformanceCase{
			Name: "rules from several levels above",
			GitIgnore: map[string]string{
				"":      "node_modules/\n/build\n/a/dist\n*.log\n",
				"a":     "/build\n!keep.log\n",
				"a/b":   "*.tmp\n",
				"a/b/c": "!keep.tmp\n",
			},
			Exclude: "*.bak\nkeep.log\n",
			Files: []string{
				"build/x.go", "a/build/x.go", "a/b/build/x.go", "a/dist/x.go", "a/b/dist/x.go",
				"a/node_modules/x.js", "a/b/node_modules/x.js", "a/b/c/node_modules/x.js",
				"keep.log", "a/keep.log", "a/b/keep.log", "a/b/drop.log",
				"a/b/x.tmp", "a/b/c/keep.tmp", "a/b/c/x.tmp", "a/b/c/x.bak", "a/b/c/x.go",
			},
		},
		gitConformanceCase{
			Name:      "pattern containing the starting directory",
			GitIgnore: map[string]string{"": "sub/gen/*.go\nsub/**/skip\n!sub/gen/keep.go\n"},
			Files: []string{
				"sub/gen/a.go", "sub/gen/keep.go", "sub/gen/deep/b.go", "sub/x/skip/c.go", "sub/main.go",
			},
		},
	)

	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			home := t.TempDir()
			dir := t.TempDir()
			runGit(t, dir, home, "init", "-q", ".")

			tree := map[string]string{}
			for _, name := range tc.Files {
				tree[name] = "x\n"
			}
			for where, body := range tc.GitIgnore {
				tree[where+"/"+GitIgnore] = body
			}
			if tc.Exclude != "" {
				tree[".git/info/exclude"] = tc.Exclude
			}
			writeTree(t, dir, tree)

			err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if !entry.IsDir() || path == dir {
					return nil
				}
				if entry.Name() == gitDirName {
					return fs.SkipDir
				}

				rel, err := filepath.Rel(dir, path)
				if err != nil {
					return err
				}
				// see TestParentGitIgnoreIgnoredStart for these
				if gitIgnoresDir(t, dir, home, rel) {
					return fs.SkipDir
				}

				t.Run(filepath.ToSlash(rel), func(t *testing.T) {
					requireSameAsGit(t, path, home)
				})

				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestParentGitIgnoreWorktree covers a linked worktree, whose .git is a file
// and whose info/exclude belongs to the main checkout.
func TestParentGitIgnoreWorktree(t *testing.T) {
	requireGit(t)

	home := t.TempDir()
	base := t.TempDir()
	main := filepath.Join(base, "main")
	linked := filepath.Join(base, "linked")

	writeTree(t, main, map[string]string{GitIgnore: "/sub/build\n*.log\n"})
	runGit(t, main, home, "init", "-q", ".")
	runGit(t, main, home, "add", ".")
	runGit(t, main, home, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-m", "x")
	runGit(t, main, home, "worktree", "add", "-q", "--detach", linked)
	writeTree(t, main, map[string]string{".git/info/exclude": "*.bak\n"})
	writeTree(t, linked, map[string]string{
		"sub/build/x.go": "", "sub/x.log": "", "sub/x.bak": "", "sub/x.go": "",
	})

	requireSameAsGit(t, filepath.Join(linked, "sub"), home)
	if got := walkerSurvivors(t, filepath.Join(linked, "sub")); !slices.Equal(got, []string{"x.go"}) {
		t.Errorf("got %v, want only x.go", got)
	}
}

// TestParentGitIgnoreNestedRepository checks that rules stop at the nearest
// repository, as they do for git.
func TestParentGitIgnoreNestedRepository(t *testing.T) {
	requireGit(t)

	home := t.TempDir()
	outer := t.TempDir()
	inner := filepath.Join(outer, "inner")
	writeTree(t, outer, map[string]string{
		GitIgnore:              "*.go\n",
		"inner/" + GitIgnore:   "*.log\n",
		"inner/sub/x.go":       "",
		"inner/sub/x.log":      "",
		"inner/sub/deep/y.go":  "",
		"inner/sub/deep/y.log": "",
	})
	runGit(t, outer, home, "init", "-q", ".")
	runGit(t, inner, home, "init", "-q", ".")

	requireSameAsGit(t, inner, home)
	requireSameAsGit(t, filepath.Join(inner, "sub"), home)
	requireSameAsGit(t, filepath.Join(inner, "sub", "deep"), home)
}

// TestParentGitIgnoreOutsideRepository checks that a stray .gitignore above the
// walk means nothing when there is no repository.
func TestParentGitIgnoreOutsideRepository(t *testing.T) {
	dir := t.TempDir()
	writeTree(t, dir, map[string]string{GitIgnore: "*.go\n", "sub/x.go": ""})

	if got := walkerSurvivors(t, filepath.Join(dir, "sub")); !slices.Equal(got, []string{"x.go"}) {
		t.Errorf("got %v, want x.go", got)
	}
}

// TestParentGitIgnoreIgnoredStart checks that a directory asked for by name is
// walked even though the repository ignores it, unless the pattern ignores its
// contents rather than the directory.
func TestParentGitIgnoreIgnoredStart(t *testing.T) {
	for pattern, want := range map[string][]string{
		"build/":    {"deep/y.go", "x.go"},
		"/build":    {"deep/y.go", "x.go"},
		"build/**":  nil,
		"/build/*":  nil,
		"build/x.*": {"deep/y.go"},
	} {
		dir := t.TempDir()
		writeTree(t, dir, map[string]string{
			".git/HEAD": "", GitIgnore: pattern + "\n*.log\n",
			"build/x.go": "", "build/x.log": "", "build/deep/y.go": "",
		})

		if got := walkerSurvivors(t, filepath.Join(dir, "build")); !slices.Equal(got, want) {
			t.Errorf("%s: got %v, want %v", pattern, got, want)
		}
	}
}

// TestParentGitIgnoreSymlinkedStart checks that a start directory reached
// through a symlink gets the rules of the repository it really is in, while
// locations keep the path that was asked for.
func TestParentGitIgnoreSymlinkedStart(t *testing.T) {
	requireGit(t)

	home := t.TempDir()
	base := t.TempDir()
	writeTree(t, base, map[string]string{
		"repo/" + GitIgnore: "/pkg/build/\n", "repo/pkg/" + GitIgnore: "/deep/z.go\n",
		"repo/pkg/a.go": "", "repo/pkg/build/b.go": "", "repo/pkg/deep/z.go": "", "repo/pkg/deep/c.go": "",
		"other/" + GitIgnore: "*.go\n",
	})
	runGit(t, filepath.Join(base, "repo"), home, "init", "-q", ".")
	runGit(t, filepath.Join(base, "other"), home, "init", "-q", ".")

	want := []string{"a.go", "deep/c.go"}
	for _, link := range []string{"other/link", "outside"} {
		link = filepath.Join(base, filepath.FromSlash(link))
		if err := os.Symlink(filepath.Join(base, "repo", "pkg"), link); err != nil {
			t.Skipf("cannot create a symlink: %v", err)
		}

		requireSameAsGit(t, link, home)
		if got := walkerSurvivors(t, link); !slices.Equal(got, want) {
			t.Errorf("%s: got %v, want %v", link, got, want)
		}

		queue := make(chan *File, 16)
		for _, location := range collect(t, NewFileWalker(link, queue), queue) {
			if !strings.HasPrefix(location, filepath.ToSlash(link)+"/") {
				t.Errorf("location %s does not start with %s", location, link)
			}
		}
	}
}

// TestParentGitIgnoreSharedByRoots checks that roots with a parent in common
// read its rules once, and that none sees what a sibling adds to them.
func TestParentGitIgnoreSharedByRoots(t *testing.T) {
	dir := t.TempDir()
	tree := map[string]string{
		".git/info/exclude": "*.bak\n", GitIgnore: "*.log\n", "pkg/" + GitIgnore: "*.tmp\n",
	}
	var roots, want []string
	for i := range 50 {
		name := "pkg/" + strconv.Itoa(i) + "/"
		roots = append(roots, filepath.Join(dir, filepath.FromSlash(name)))
		want = append(want, name+GitIgnore, name+"keep.go")
		tree[name+GitIgnore] = "own" + strconv.Itoa(i) + ".go\n"
		tree[name+"own"+strconv.Itoa(i)+".go"] = ""
		// ignored by the next root only
		tree[name+"own"+strconv.Itoa(i+1)+".go"] = ""
		want = append(want, name+"own"+strconv.Itoa(i+1)+".go")
		for _, file := range []string{"keep.go", "x.log", "x.tmp", "x.bak"} {
			tree[name+file] = ""
		}
	}
	writeTree(t, dir, tree)
	sort.Strings(want)

	queue := make(chan *File, 1024)
	walker := NewParallelFileWalker(roots, queue)
	walker.IncludeHidden = true
	var mu sync.Mutex
	reads := map[string]int{}
	walker.osReadFile = func(name string) ([]byte, error) {
		mu.Lock()
		reads[name]++
		mu.Unlock()

		return os.ReadFile(name)
	}

	var got []string
	for _, location := range collect(t, walker, queue) {
		got = append(got, strings.TrimPrefix(location, filepath.ToSlash(dir)+"/"))
	}
	if !slices.Equal(got, want) {
		t.Errorf("only wanted: %v\n only walker: %v", missing(want, got), missing(got, want))
	}
	for name, count := range reads {
		if count != 1 {
			t.Errorf("%s was read %d times", name, count)
		}
	}
}

// TestParentGitIgnoreDisabled checks that IgnoreGitIgnore covers parents too.
func TestParentGitIgnoreDisabled(t *testing.T) {
	dir := t.TempDir()
	writeTree(t, dir, map[string]string{
		".git/info/exclude": "*.bak\n", GitIgnore: "*.log\n", "sub/x.log": "", "sub/x.bak": "",
	})

	queue := make(chan *File, 16)
	walker := NewFileWalker(filepath.Join(dir, "sub"), queue)
	walker.IgnoreGitIgnore = true
	if got := collect(t, walker, queue); len(got) != 2 {
		t.Errorf("got %v, want both files", got)
	}
}

// TestParentGitIgnoreParallelRoots checks that each root gets the rules above
// it and not those of its siblings.
func TestParentGitIgnoreParallelRoots(t *testing.T) {
	dir := t.TempDir()
	writeTree(t, dir, map[string]string{
		".git/HEAD": "", GitIgnore: "/a/x/build\n*.log\n", "a/" + GitIgnore: "*.tmp\n",
		"a/x/build/1.go": "", "a/x/1.go": "", "a/x/1.tmp": "", "a/x/1.log": "",
		"b/x/build/2.go": "", "b/x/2.go": "", "b/x/2.tmp": "", "b/x/2.log": "",
	})

	queue := make(chan *File, 16)
	walker := NewParallelFileWalker([]string{filepath.Join(dir, "a", "x"), filepath.Join(dir, "b", "x")}, queue)

	var got []string
	for _, location := range collect(t, walker, queue) {
		got = append(got, strings.TrimPrefix(location, filepath.ToSlash(dir)+"/"))
	}
	want := []string{"a/x/1.go", "b/x/2.go", "b/x/2.tmp", "b/x/build/2.go"}
	if !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// TestParentGitIgnoreRelativeStart walks "." and ".." style roots.
func TestParentGitIgnoreRelativeStart(t *testing.T) {
	dir := t.TempDir()
	writeTree(t, dir, map[string]string{
		".git/HEAD": "", GitIgnore: "/sub/build\n*.log\n",
		"sub/build/x.go": "", "sub/x.go": "", "sub/x.log": "", "sub/deep/y.log": "",
	})

	// os.Chdir rather than t.Chdir, which needs a newer Go than this module
	// declares
	previous, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(filepath.Join(dir, "sub", "deep")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(previous) })

	if got := walkerSurvivors(t, ".."); !slices.Equal(got, []string{"x.go"}) {
		t.Errorf("walking ..: got %v, want x.go", got)
	}
	if got := walkerSurvivors(t, "."); len(got) != 0 {
		t.Errorf("walking .: got %v, want nothing", got)
	}
}

// TestParentGitIgnoreUnreadable checks that a parent .gitignore that cannot be
// read reaches the error handler, which decides whether the walk goes on.
func TestParentGitIgnoreUnreadable(t *testing.T) {
	for _, carryOn := range []bool{true, false} {
		dir := t.TempDir()
		writeTree(t, dir, map[string]string{".git/HEAD": "", GitIgnore: "", "sub/x.go": ""})

		queue := make(chan *File, 16)
		walker := NewFileWalker(filepath.Join(dir, "sub"), queue)
		failure := errors.New("unreadable")
		walker.osReadFile = func(string) ([]byte, error) { return nil, failure }
		var seen []error
		walker.SetErrorHandler(func(err error) bool {
			seen = append(seen, err)

			return carryOn
		})

		err := walker.Start()
		if len(seen) != 1 || !errors.Is(seen[0], failure) {
			t.Errorf("handler saw %v, want one %v", seen, failure)
		}
		if carryOn && (err != nil || len(queue) != 1) {
			t.Errorf("carrying on: err %v with %d files, want one file", err, len(queue))
		}
		if !carryOn && (!errors.Is(err, failure) || len(queue) != 0) {
			t.Errorf("stopping: err %v with %d files, want the failure and none", err, len(queue))
		}
	}
}
