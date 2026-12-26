package launcher

// `xynolog export`, in process: the durable KB directory as a plain tar.gz,
// with nothing derived and, by default, no .git.
//
// The pins are on what the archive CONTAINS and — more importantly — what it
// does not. Inclusions are easy to get right and easy to notice; a silently
// shipped `.git`, or a silently DROPPED event log, is the failure that shows
// up years later when someone needs the backup.

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/xynolog/cli/internal/launcher/harness"
)

// recordFiles is an event file of each kind of log a knowledge base's record
// has, with an event in it that names the kind, at the path Protocol's
// archivist/layout.json keeps it at.
func recordFiles(t *testing.T) map[string]string {
	t.Helper()
	text, err := os.ReadFile(harness.ProtocolSpec(t, "archivist", "layout.json"))
	if err != nil {
		t.Fatal(err)
	}
	var layout struct {
		Streams   map[string]struct{ Path string }
		EventFile struct{ Name string }
	}
	if err := json.Unmarshal(text, &layout); err != nil {
		t.Fatal(err)
	}
	if len(layout.Streams) == 0 || layout.EventFile.Name == "" {
		t.Fatalf("the layout has no logs: %s", text)
	}
	// A part of a path that is the log's own is written as its name.
	named := strings.NewReplacer("{", "", "}", "")
	files := map[string]string{}
	for kind, log := range layout.Streams {
		files[named.Replace(log.Path+"/"+layout.EventFile.Name)] = `{"of":"` + kind + `"}` + "\n"
	}
	return files
}

// fakeKB builds a KB root: content at natural paths, a committed-looking
// record, a .xynolog/config.yaml, and a .git that must NOT ride along.
func fakeKB(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	write := func(rel, body string) {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("docs/overview.md", "# Overview\n")
	write("notes/thesis.md", "# Thesis\n")
	write(".xynolog/config.yaml", "project:\n  name: testkb\ngit:\n  sync: false\nsite:\n  domain: example.org\n  siteName: Test KB\n")
	for rel, events := range recordFiles(t) {
		write(rel, events)
	}
	// The file-edit history. Excluded by default — the event log is the KB's
	// history.
	write(".git/HEAD", "ref: refs/heads/main\n")
	write(".git/objects/ab/cdef", "binary-ish\n")
	return root
}

func archiveEntries(t *testing.T, path string) []string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	var names []string
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err != nil {
			break
		}
		names = append(names, h.Name)
	}
	sort.Strings(names)
	return names
}

// The whole KB, and only the KB.
func TestExportCarriesTheDurableKBAndExcludesGit(t *testing.T) {
	root := fakeKB(t)
	out := filepath.Join(t.TempDir(), "kb.tar.gz")

	if code := Export([]string{"--root", root, "-o", out}); code != 0 {
		t.Fatalf("export: exit %d", code)
	}
	got := strings.Join(archiveEntries(t, out), "\n")

	for _, want := range append(slices.Collect(maps.Keys(recordFiles(t))), "docs/overview.md", "notes/thesis.md", ".xynolog/config.yaml") {
		if !strings.Contains(got, want) {
			t.Errorf("archive is missing %q; it holds:\n%s", want, got)
		}
	}
	// The default excludes .git. Not "fewer .git entries" — none, including
	// the directory.
	if strings.Contains(got, ".git/") || strings.Contains(got, "\n.git\n") {
		t.Errorf("archive carries .git by default — only --with-git includes it:\n%s", got)
	}
}

// Run as its usage reads, inside the KB and naming neither root nor archive,
// export writes <project name>.tar.gz into the KB it is walking. The archive
// holds the KB and not itself: a restore carrying a half-written copy of the
// archive is not the KB that was exported.
func TestExportFromInsideTheKBArchivesTheKBAlone(t *testing.T) {
	root := fakeKB(t)
	elsewhere := filepath.Join(t.TempDir(), "kb.tar.gz")
	if code := Export([]string{"--root", root, "-o", elsewhere}); code != 0 {
		t.Fatalf("export to a path outside the KB: exit %d", code)
	}

	t.Setenv("XYNOLOG_ROOT", "")
	t.Chdir(root)
	if code := Export(nil); code != 0 {
		t.Fatalf("export inside the KB: exit %d", code)
	}
	got := strings.Join(archiveEntries(t, filepath.Join(root, "testkb.tar.gz")), "\n")
	want := strings.Join(archiveEntries(t, elsewhere), "\n")
	if got != want {
		t.Errorf("the archive written inside the KB holds:\n%s\nwant the KB's own entries:\n%s", got, want)
	}
}

// Without -o, the archive is named for the KB's project and written where
// export runs.
func TestExportNamesTheArchiveForTheKB(t *testing.T) {
	root := fakeKB(t)
	cwd := t.TempDir()
	t.Chdir(cwd)
	if code := Export([]string{"--root", root}); code != 0 {
		t.Fatalf("export: exit %d", code)
	}
	got := strings.Join(archiveEntries(t, filepath.Join(cwd, "testkb.tar.gz")), "\n")
	if !strings.Contains(got, "docs/overview.md") {
		t.Errorf("testkb.tar.gz does not hold the KB:\n%s", got)
	}
}

// An archive that could not be written is not left behind: half a backup
// looks restorable.
func TestExportLeavesNoArchiveWhenItCannotWriteOne(t *testing.T) {
	root := fakeKB(t)
	out := filepath.Join(t.TempDir(), "absent", "kb.tar.gz")
	_, errOut := harness.CaptureOutput(t, func() {
		if code := Export([]string{"--root", root, "-o", out}); code != 1 {
			t.Errorf("exit %d, want 1", code)
		}
	})
	harness.MustContainAll(t, "failure", errOut, "export failed")
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Errorf("%s: %v, want it absent", out, err)
	}
}

func TestExportHelpSucceeds(t *testing.T) {
	for _, flag := range []string{"--help", "-h"} {
		out, _ := harness.CaptureOutput(t, func() {
			if code := Export([]string{flag}); code != 0 {
				t.Errorf("exit %d for %s, want 0", code, flag)
			}
		})
		harness.MustContainAll(t, flag, out, "Usage: xynolog export")
	}
}

// --with-git is the difference between an archive you can restore and one you
// can also attest: for a git-synced KB the commits carry the event log's
// integrity. Both defaults are pinned, because a flag that silently does
// nothing is worse than no flag.
func TestExportWithGitIncludesTheRepo(t *testing.T) {
	root := fakeKB(t)
	dir := t.TempDir()
	plain, full := filepath.Join(dir, "plain.tar.gz"), filepath.Join(dir, "full.tar.gz")

	if code := Export([]string{"--root", root, "-o", plain}); code != 0 {
		t.Fatalf("export: exit %d", code)
	}
	if code := Export([]string{"--root", root, "-o", full, "--with-git"}); code != 0 {
		t.Fatalf("export --with-git: exit %d", code)
	}
	withGit := strings.Join(archiveEntries(t, full), "\n")
	without := strings.Join(archiveEntries(t, plain), "\n")

	for _, want := range []string{".git/HEAD", ".git/objects/ab/cdef"} {
		if !strings.Contains(withGit, want) {
			t.Errorf("--with-git dropped %q; archive holds:\n%s", want, withGit)
		}
		if strings.Contains(without, want) {
			t.Errorf("the default archive carries %q", want)
		}
	}
	// The durable KB is in BOTH — the flag adds, it never substitutes.
	for _, always := range append(slices.Collect(maps.Keys(recordFiles(t))), ".xynolog/config.yaml", "docs/overview.md") {
		if !strings.Contains(withGit, always) || !strings.Contains(without, always) {
			t.Errorf("%q must be in both archives", always)
		}
	}
}

// The command export's help gives for a KB's history finds every log of it.
func TestExportsHelpFindsTheWholeHistory(t *testing.T) {
	command := regexp.MustCompile(`find (\S+) -name '([^']+)' -exec cat \{\} \+`).FindStringSubmatch(exportUsage)
	if command == nil {
		t.Fatalf("the help gives no command for the history:\n%s", exportUsage)
	}
	for file := range recordFiles(t) {
		if found, err := path.Match(command[2], path.Base(file)); err != nil || !found || !strings.HasPrefix(file, command[1]+"/") {
			t.Errorf("%q does not find %s: %v", command[0], file, err)
		}
	}
}

// The archive must restore with tar alone, so the paths in it are the KB's own
// paths — not nested under a directory, not absolute.
func TestExportPathsAreKBRelative(t *testing.T) {
	root := fakeKB(t)
	out := filepath.Join(t.TempDir(), "kb.tar.gz")
	if code := Export([]string{"--root", root, "-o", out}); code != 0 {
		t.Fatalf("export: exit %d", code)
	}
	for _, name := range archiveEntries(t, out) {
		if strings.HasPrefix(name, "/") || strings.HasPrefix(name, "../") {
			t.Errorf("archive entry escapes the KB: %q", name)
		}
		if strings.HasPrefix(name, filepath.Base(root)+"/") {
			t.Errorf("archive nests under a top directory (%q) — untarring would not yield a KB", name)
		}
	}
}

// Advisory, and provably so: it names the KB, and nothing reads it back.
func TestExportWritesAnAdvisoryMarker(t *testing.T) {
	root := fakeKB(t)
	out := filepath.Join(t.TempDir(), "kb.tar.gz")
	if code := Export([]string{"--root", root, "-o", out}); code != 0 {
		t.Fatalf("export: exit %d", code)
	}
	if !strings.Contains(strings.Join(archiveEntries(t, out), "\n"), ".xynolog/export.json") {
		t.Error("no marker in the archive")
	}
	// It lives inside .xynolog/ so it cannot collide with a KB's own content.
	for _, n := range archiveEntries(t, out) {
		if n == "export.json" {
			t.Error("marker sits at the archive root, where it could collide with content")
		}
	}
}

// The same tree twice produces the same bytes — worth having for something
// people checksum and store.
func TestExportIsDeterministic(t *testing.T) {
	root := fakeKB(t)
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a.tar.gz"), filepath.Join(dir, "b.tar.gz")
	for _, out := range []string{a, b} {
		if code := Export([]string{"--root", root, "-o", out}); code != 0 {
			t.Fatalf("export: exit %d", code)
		}
	}
	ea, eb := strings.Join(archiveEntries(t, a), "\n"), strings.Join(archiveEntries(t, b), "\n")
	if ea != eb {
		t.Errorf("entry order differs between runs:\n%s\n---\n%s", ea, eb)
	}
}

// Overwriting someone's backup is the one irreversible thing this verb can do.
func TestExportRefusesToOverwriteWithoutForce(t *testing.T) {
	root := fakeKB(t)
	out := filepath.Join(t.TempDir(), "kb.tar.gz")
	if err := os.WriteFile(out, []byte("PRECIOUS"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, errOut := harness.CaptureOutput(t, func() {
		if code := Export([]string{"--root", root, "-o", out}); code == 0 {
			t.Error("must refuse to overwrite")
		}
	})
	harness.MustContainAll(t, "refusal", errOut, "already exists", "--force")
	if b, _ := os.ReadFile(out); string(b) != "PRECIOUS" {
		t.Error("the existing archive was clobbered by a refused export")
	}
	if code := Export([]string{"--root", root, "-o", out, "--force"}); code != 0 {
		t.Errorf("--force should overwrite, exit %d", code)
	}
}

func TestExportRefusals(t *testing.T) {
	for _, c := range []struct {
		name string
		args []string
		want string
	}{
		{"root and repo together", []string{"--root", ".", "--repo", "o/n"}, "--repo names a remote KB"},
		{"unknown flag", []string{"--nope"}, "Unknown argument"},
		{"root without a value", []string{"--root"}, "Missing value for --root"},
		{"repo without a value", []string{"--repo"}, "Missing value for --repo"},
		{"output without a value", []string{"-o"}, "Missing value for -o"},
		{"root is not a KB", []string{"--root", os.TempDir()}, ".xynolog"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, errOut := harness.CaptureOutput(t, func() {
				if code := Export(c.args); code == 0 {
					t.Error("must refuse")
				}
			})
			harness.MustContainAll(t, "refusal", errOut, c.want)
		})
	}
}
