package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The daily panels read real git repositories, lib.sh's own functions, a stub
// brew and fixture plists, all under temporary directories. git runs with the
// global and system config cut off, so a signing key or a hook in the real
// config cannot take part.

func gitEnv(t *testing.T) {
	t.Helper()
	for k, v := range map[string]string{
		"GIT_CONFIG_GLOBAL": "/dev/null", "GIT_CONFIG_NOSYSTEM": "1",
		"GIT_AUTHOR_NAME": "test", "GIT_AUTHOR_EMAIL": "test@test.invalid",
		"GIT_COMMITTER_NAME": "test", "GIT_COMMITTER_EMAIL": "test@test.invalid",
	} {
		t.Setenv(k, v)
	}
}

func run(t *testing.T, dir, name string, args ...string) string {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %s in %s: %v\n%s", name, strings.Join(args, " "), dir, err, out)
	}
	return string(out)
}

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// newRepo makes a repository at dir with one commit on main, and, when origin
// is true, a bare origin elsewhere that it tracks and has pushed to, whose path
// it returns.
func newRepo(t *testing.T, dir string, origin bool) string {
	t.Helper()
	write(t, filepath.Join(dir, "README"), "x\n")
	run(t, dir, "git", "init", "-q", "-b", "main")
	run(t, dir, "git", "add", "-A")
	run(t, dir, "git", "commit", "-qm", "first")
	if !origin {
		return ""
	}
	bare := filepath.Join(t.TempDir(), "origin.git")
	run(t, dir, "git", "init", "-q", "--bare", "-b", "main", bare)
	run(t, dir, "git", "remote", "add", "origin", bare)
	run(t, dir, "git", "push", "-q", "-u", "origin", "main")
	run(t, dir, "git", "remote", "set-head", "origin", "main")
	return bare
}

// mimacRepo is a checkout holding the real scripts/lib.sh, committed and pushed.
func mimacRepo(t *testing.T) string {
	root, _ := mimacRepoWithOrigin(t)
	return root
}

func mimacRepoWithOrigin(t *testing.T) (root, origin string) {
	t.Helper()
	gitEnv(t)
	root = filepath.Join(t.TempDir(), "MiMac")
	lib, err := os.ReadFile(filepath.Join("..", "..", "scripts", "lib.sh"))
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(root, "scripts", "lib.sh"), string(lib))
	return root, newRepo(t, root, true)
}

func line(g group, substr string) (statusLine, bool) {
	for _, l := range g.lines {
		if strings.Contains(l.text, substr) {
			return l, true
		}
	}
	return statusLine{}, false
}

func lineIndex(g group, substr string) int {
	for i, l := range g.lines {
		if strings.Contains(l.text, substr) {
			return i
		}
	}
	return -1
}

// ── Unrecorded ──────────────────────────────────────────────────────────────

func TestUnrecordedBrewDrift(t *testing.T) {
	repo := mimacRepo(t)
	home := t.TempDir()

	g := checkUnrecorded(repo, home, brewDrift{adds: []string{"jq", "firefox (cask)"}, prunes: []string{"wget"}})
	add, ok := line(g, "installed but not in the Brewfile: jq, firefox (cask)")
	if !ok || add.sev != sevWarn || add.fix != fixSyncAdd {
		t.Errorf("an installed package the Brewfile lacks should warn with %q, got %+v:\n%s", fixSyncAdd, add, texts(g))
	}
	prune, ok := line(g, "in the Brewfile is not installed: wget")
	if !ok || prune.sev != sevWarn || prune.fix != "" {
		t.Errorf("a Brewfile entry not installed should warn with no fix — the repairs are opposites — got %+v:\n%s", prune, texts(g))
	}
	if _, ok := line(g, "removed on purpose: make sync-clean · not installed yet: make brew"); !ok {
		t.Errorf("the two repairs should both be named:\n%s", texts(g))
	}
	if g.fix != fixSyncAdd {
		t.Errorf("the panel's fix should be the first warning's, %q, got %q", fixSyncAdd, g.fix)
	}

	g = checkUnrecorded(repo, home, brewDrift{})
	if l, ok := line(g, "The Brewfile matches"); !ok || l.sev != sevOK {
		t.Errorf("no drift should read as matching:\n%s", texts(g))
	}
	if g.sev != sevOK {
		t.Errorf("a clean checkout with no drift should be OK, its preferences line an aside, got %v:\n%s", g.sev, texts(g))
	}
}

func TestUnrecordedCheckout(t *testing.T) {
	repo := mimacRepo(t)
	home := t.TempDir()

	if l, ok := line(checkUnrecorded(repo, home, brewDrift{}), "committed and pushed"); !ok || l.sev != sevOK {
		t.Fatalf("a pushed checkout should read as committed and pushed")
	}

	write(t, filepath.Join(repo, "README"), "changed\n")
	write(t, filepath.Join(repo, "new-file"), "untracked\n")
	g := checkUnrecorded(repo, home, brewDrift{})
	// No fix: what to commit, and how to describe it, is a decision.
	if l, ok := line(g, "1 uncommitted change"); !ok || l.sev != sevWarn || l.fix != "" {
		t.Errorf("a tracked change should warn, with no fix to run:\n%s", texts(g))
	}
	if l, ok := line(g, "1 untracked file"); !ok || l.sev != sevInfo {
		t.Errorf("an untracked file should be named, as information:\n%s", texts(g))
	}

	run(t, repo, "git", "commit", "-qam", "local")
	g = checkUnrecorded(repo, home, brewDrift{})
	if l, ok := line(g, "1 commit not pushed"); !ok || l.sev != sevWarn || l.fix != fixPush {
		t.Errorf("an unpushed commit should warn with %q:\n%s", fixPush, texts(g))
	}
	if g.fix != fixPush {
		t.Errorf("the panel's fix should be the push, the first warning with one; got %q", g.fix)
	}

	run(t, repo, "git", "switch", "-q", "-c", "loose")
	g = checkUnrecorded(repo, home, brewDrift{})
	if l, ok := line(g, "no upstream, so nothing pushes it"); !ok || l.sev != sevWarn {
		t.Errorf("a branch with no upstream should warn:\n%s", texts(g))
	}
}

// The preferences snapshot stays on this Mac until it is carried over, so its
// age is information: shown with its command, never a warning, never what f runs.
func TestUnrecordedAppPreferences(t *testing.T) {
	repo := mimacRepo(t)
	home := t.TempDir()
	fixed := time.Date(2026, 10, 3, 12, 0, 0, 0, time.UTC)
	old := now
	now = func() time.Time { return fixed }
	t.Cleanup(func() { now = old })

	g := checkUnrecorded(repo, home, brewDrift{})
	l, ok := line(g, "App preferences never snapshotted to ~/.mimac/preferences")
	if !ok || l.sev != sevInfo || l.fix != fixSnapshot {
		t.Errorf("no snapshot should be information with %q:\n%s", fixSnapshot, texts(g))
	}
	if g.sev != sevOK || g.fix != "" {
		t.Errorf("an aside should not colour the panel or become its fix: sev %v, fix %q", g.sev, g.fix)
	}

	// The newest file anywhere under it, App Support copies included.
	plist := filepath.Join(home, ".mimac", "preferences", "iTerm2.plist")
	nested := filepath.Join(home, ".mimac", "preferences", "app-support", "Loopback", "Devices.plist")
	write(t, plist, "x")
	write(t, nested, "x")
	for p, age := range map[string]time.Duration{plist: 30 * 24 * time.Hour, nested: 3 * time.Hour} {
		if err := os.Chtimes(p, fixed.Add(-age), fixed.Add(-age)); err != nil {
			t.Fatal(err)
		}
	}
	g = checkUnrecorded(repo, home, brewDrift{})
	if l, ok := line(g, "App preferences snapshotted 3 hours ago, never pushed"); !ok || l.sev != sevInfo {
		t.Errorf("before it is a clone, the snapshot's age should be its newest file's:\n%s", texts(g))
	}
}

// A clone of mimac-prefs: a snapshot commit the remote lacks warns, with
// snapshot-prefs as the fix, which pushes it; the last commit's age is an aside.
func TestUnrecordedPrefsRepo(t *testing.T) {
	repo := mimacRepo(t)
	home := t.TempDir()
	prefs := filepath.Join(home, ".mimac", "preferences")
	newRepo(t, prefs, true) // committed and pushed

	g := checkUnrecorded(repo, home, brewDrift{})
	if _, ok := line(g, "not pushed to mimac-prefs"); ok {
		t.Errorf("a clone with everything pushed should not warn:\n%s", texts(g))
	}
	if l, ok := line(g, "App preferences: last change recorded just now"); !ok || l.sev != sevInfo || g.sev != sevOK {
		t.Errorf("the last commit's age should be an aside, the panel OK:\n%s", texts(g))
	}

	write(t, filepath.Join(prefs, "iTerm2.plist"), "changed\n")
	run(t, prefs, "git", "add", "-A")
	run(t, prefs, "git", "commit", "-qm", "snapshot")
	g = checkUnrecorded(repo, home, brewDrift{})
	if l, ok := line(g, "App preferences: 1 snapshot commit not pushed to mimac-prefs"); !ok || l.sev != sevWarn || l.fix != fixSnapshot {
		t.Errorf("an unpushed snapshot should warn with %q:\n%s", fixSnapshot, texts(g))
	}
	if g.fix != fixSnapshot {
		t.Errorf("the panel's fix should be the snapshot, which pushes it; got %q", g.fix)
	}

	// A clone whose first push never happened: every commit counts.
	run(t, prefs, "git", "branch", "--unset-upstream")
	if _, ok := line(checkUnrecorded(repo, home, brewDrift{}), "2 snapshot commits not pushed"); !ok {
		t.Errorf("with no upstream, every commit should count:\n%s", texts(checkUnrecorded(repo, home, brewDrift{})))
	}
}

// ── Upkeep ──────────────────────────────────────────────────────────────────

// upkeepFixtures points the macOS update check at fixtures, and stubs brew.
// The stub's outdated refuses to run without --greedy, as without
// HOMEBREW_NO_AUTO_UPDATE: without it, brew leaves out every cask that
// updates itself, which make update upgrades all the same. It prints
// outdated.json, which lists the formulae that outdated names, separated by
// \n, and no cask; brewCask adds one. The stub's info prints info.json.
//
// The stub is bin/brew in a directory laid out as Homebrew's repository, which
// it returns, so a test can give it a .git/FETCH_HEAD. It has none to begin
// with, so the Homebrew lines name no fetch.
func upkeepFixtures(t *testing.T, outdated string) (homebrew string) {
	t.Helper()
	homebrew = t.TempDir()
	bin := filepath.Join(homebrew, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	stub := "#!/bin/sh\n" +
		"[ \"$HOMEBREW_NO_AUTO_UPDATE\" = 1 ] || { echo 'would auto-update' >&2; exit 3; }\n" +
		"case \"$1\" in\n" +
		"outdated)\n" +
		"  case \" $* \" in *' --greedy '*) ;; *) echo 'would leave out auto-updating casks' >&2; exit 4 ;; esac\n" +
		"  case \" $* \" in *' --json=v2 '*) ;; *) echo 'would print names, not JSON' >&2; exit 5 ;; esac\n" +
		"  cat '" + filepath.Join(homebrew, "outdated.json") + "' ;;\n" +
		"info) cat '" + filepath.Join(homebrew, "info.json") + "' ;;\n" +
		"*) exit 9 ;;\n" +
		"esac\n"
	if err := os.WriteFile(filepath.Join(bin, "brew"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	doc := brewOutdatedDoc{Formulae: []map[string]string{}, Casks: []map[string]string{}}
	for _, name := range strings.Split(outdated, `\n`) {
		if name != "" {
			doc.Formulae = append(doc.Formulae, map[string]string{"name": name})
		}
	}
	writeJSON(t, filepath.Join(homebrew, "outdated.json"), doc)
	writeJSON(t, filepath.Join(homebrew, "info.json"), brewInfoDoc{Casks: []brewInfoCask{}})
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	noOtherBrew(t)
	dir := t.TempDir()
	oldV, oldS := sysVersionPlist, suPlist
	sysVersionPlist, suPlist = filepath.Join(dir, "SystemVersion.plist"), filepath.Join(dir, "su.plist")
	t.Cleanup(func() { sysVersionPlist, suPlist = oldV, oldS })
	write(t, sysVersionPlist, plistXML(`<dict><key>ProductVersion</key><string>26.0.1</string></dict>`))
	return homebrew
}

// The documents the stub brew prints, in the shape of brew's --json=v2.
type brewOutdatedDoc struct {
	Formulae []map[string]string `json:"formulae"`
	Casks    []map[string]string `json:"casks"`
}
type brewInfoDoc struct {
	Casks []brewInfoCask `json:"casks"`
}
type brewInfoCask struct {
	Token     string           `json:"token"`
	Artifacts []map[string]any `json:"artifacts"`
}

func writeJSON(t *testing.T, path string, v any) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	write(t, path, string(b))
}

func readJSON(t *testing.T, path string, v any) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatal(err)
	}
}

// brewCask makes the stub brew list a cask as outdated, with latest as its
// newest version. Each of apps is the version of one app the cask installs,
// in an Info.plist under homebrew/Applications, at the target that the stub's
// info gives; "" is an app with no Info.plist there. With no apps the cask
// installs a pkg, as zoom does.
func brewCask(t *testing.T, homebrew, token, latest string, apps ...string) {
	t.Helper()
	var out brewOutdatedDoc
	readJSON(t, filepath.Join(homebrew, "outdated.json"), &out)
	out.Casks = append(out.Casks, map[string]string{"name": token, "current_version": latest})
	writeJSON(t, filepath.Join(homebrew, "outdated.json"), out)

	cask := brewInfoCask{Token: token, Artifacts: []map[string]any{{"uninstall": []any{map[string]any{"quit": "com.example." + token}}}}}
	if len(apps) == 0 {
		cask.Artifacts = append(cask.Artifacts, map[string]any{"pkg": []string{token + ".pkg"}})
	}
	for i, version := range apps {
		app := fmt.Sprintf("%s %d.app", token, i)
		target := filepath.Join(homebrew, "Applications", app)
		cask.Artifacts = append(cask.Artifacts, map[string]any{"app": []string{app}, "target": target})
		if version != "" {
			write(t, filepath.Join(target, "Contents", "Info.plist"), plistXML(
				`<dict><key>CFBundleShortVersionString</key><string>`+version+`</string></dict>`))
		}
	}
	var info brewInfoDoc
	readJSON(t, filepath.Join(homebrew, "info.json"), &info)
	info.Casks = append(info.Casks, cask)
	writeJSON(t, filepath.Join(homebrew, "info.json"), info)
}

func plistXML(body string) string {
	return `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">` + body + `</plist>`
}

func TestUpkeepCheckoutAgainstOrigin(t *testing.T) {
	upkeepFixtures(t, "")
	repo, origin := mimacRepoWithOrigin(t)
	bin := t.TempDir()

	if l, ok := line(checkUpkeep(repo, t.TempDir(), bin), "level with origin/main"); !ok || l.sev != sevOK {
		t.Errorf("a checkout level with origin should be OK")
	}

	// Another clone pushes; this one fetches but does not pull.
	other := filepath.Join(t.TempDir(), "other")
	run(t, filepath.Dir(other), "git", "clone", "-q", origin, other)
	write(t, filepath.Join(other, "README"), "upstream\n")
	run(t, other, "git", "commit", "-qam", "upstream")
	run(t, other, "git", "push", "-q")
	run(t, repo, "git", "fetch", "-q")
	g := checkUpkeep(repo, t.TempDir(), bin)
	if l, ok := line(g, "1 commit behind origin/main, fetched"); !ok || l.sev != sevWarn || l.fix != fixPull {
		t.Errorf("a checkout behind origin should warn with %q:\n%s", fixPull, texts(g))
	}

	run(t, repo, "git", "switch", "-q", "-c", "work")
	if l, ok := line(checkUpkeep(repo, t.TempDir(), bin), "is on work, not main"); !ok || l.sev != sevInfo {
		t.Errorf("on another branch, the comparison should be information, not a warning")
	}
}

func TestUpkeepToolFreshness(t *testing.T) {
	upkeepFixtures(t, "")
	repo := mimacRepo(t)
	bin := t.TempDir()
	// Explicit times, a half hour apart, so the comparison never rests on
	// whether two files written in the same second differ.
	sources, built := time.Now().Add(-time.Hour), time.Now().Add(-30*time.Minute)
	for _, d := range []string{"picker", "mimac-status", "theme"} {
		src := filepath.Join(repo, "tools", d, "main.go")
		write(t, src, "package main\n")
		if err := os.Chtimes(src, sources, sources); err != nil {
			t.Fatal(err)
		}
	}
	for _, b := range []string{"mimac-picker", "mimac-status"} {
		write(t, filepath.Join(bin, b), "#!/bin/sh\n")
		if err := os.Chtimes(filepath.Join(bin, b), built, built); err != nil {
			t.Fatal(err)
		}
	}
	if l, ok := line(checkUpkeep(repo, t.TempDir(), bin), "Go tools built from the current source"); !ok || l.sev != sevOK {
		t.Errorf("binaries newer than every source should be OK:\n%s", texts(checkUpkeep(repo, t.TempDir(), bin)))
	}

	// Each tool is held to its own directory, and mimac-picker's is
	// tools/picker. A go.mod or a go.sum counts as a source: a dependency bump
	// changes the binary without touching a .go file (mrk audit 20, X-11).
	for _, c := range []struct{ file, stale string }{
		{"picker/go.mod", "mimac-picker"},
		{"mimac-status/go.sum", "mimac-status"},
		{"mimac-status/extra.go", "mimac-status"},
	} {
		changed := filepath.Join(repo, "tools", c.file)
		write(t, changed, "changed\n")
		g := checkUpkeep(repo, t.TempDir(), bin)
		want := "Older than their source: " + c.stale
		if l, ok := line(g, "Older than their source"); !ok || l.text != want || l.fix != fixBuildTools {
			t.Errorf("a newer tools/%s should make %s stale, and it alone:\n%s", c.file, c.stale, texts(g))
		}
		if err := os.Remove(changed); err != nil {
			t.Fatal(err)
		}
	}

	// A change to the shared theme makes every tool stale.
	write(t, filepath.Join(repo, "tools", "theme", "main.go"), "package main // changed\n")
	g := checkUpkeep(repo, t.TempDir(), bin)
	if l, ok := line(g, "Older than their source: mimac-picker, mimac-status"); !ok || l.fix != fixBuildTools {
		t.Errorf("a theme change should make both stale, with %q:\n%s", fixBuildTools, texts(g))
	}

	if err := os.Remove(filepath.Join(bin, "mimac-status")); err != nil {
		t.Fatal(err)
	}
	if l, ok := line(checkUpkeep(repo, t.TempDir(), bin), "Not built: mimac-status"); !ok || l.fix != fixBuildTools {
		t.Errorf("a missing binary should warn with %q", fixBuildTools)
	}
}

// The formulae and the casks each have a line and a fix of their own, the
// formulae first, so that they can be upgraded without the casks, which
// replace apps that may be open. With one kind outdated, the other's line says
// it is up to date.
func TestUpkeepHomebrewOutdated(t *testing.T) {
	// zoom is a cask that updates itself: brew outdated lists it only with --greedy.
	homebrew := upkeepFixtures(t, `wget\njq\n`)
	brewCask(t, homebrew, "zoom", "7.2.5.90525")
	brewCask(t, homebrew, "brave-browser", "1.98.63.0")
	repo := mimacRepo(t)
	g := checkUpkeep(repo, t.TempDir(), t.TempDir())
	f := lineIndex(g, "2 Homebrew formulae outdated: jq, wget")
	c := lineIndex(g, "2 Homebrew casks outdated: brave-browser, zoom")
	if f < 0 || c != f+1 || g.lines[f].fix != fixUpdateFormulae || g.lines[c].fix != fixUpdateCasks ||
		g.lines[f].sev != sevWarn || g.lines[c].sev != sevWarn {
		t.Errorf("formulae then casks should each warn, with %q and %q — and the stub refuses to run without HOMEBREW_NO_AUTO_UPDATE, --greedy or --json=v2:\n%s", fixUpdateFormulae, fixUpdateCasks, texts(g))
	}
	if strings.Contains(texts(g), "Homebrew package") {
		t.Errorf("no line should count the two kinds together:\n%s", texts(g))
	}

	upkeepFixtures(t, `wget\n`)
	g = checkUpkeep(repo, t.TempDir(), t.TempDir())
	f = lineIndex(g, "1 Homebrew formula outdated: wget")
	if f < 0 || g.lines[f].fix != fixUpdateFormulae || f+1 >= len(g.lines) ||
		g.lines[f+1].text != "Homebrew casks up to date" || g.lines[f+1].sev != sevOK {
		t.Errorf("with formulae alone outdated, the next line should say the casks are up to date:\n%s", texts(g))
	}

	brewCask(t, upkeepFixtures(t, ""), "zoom", "7.2.5.90525")
	g = checkUpkeep(repo, t.TempDir(), t.TempDir())
	c = lineIndex(g, "1 Homebrew cask outdated: zoom")
	if c < 1 || g.lines[c].fix != fixUpdateCasks ||
		g.lines[c-1].text != "Homebrew formulae up to date" || g.lines[c-1].sev != sevOK {
		t.Errorf("with casks alone outdated, the line before should say the formulae are up to date:\n%s", texts(g))
	}

	write(t, filepath.Join(upkeepFixtures(t, ""), "outdated.json"), "Error: not JSON")
	g = checkUpkeep(repo, t.TempDir(), t.TempDir())
	if l, ok := line(g, "brew outdated: cannot read its JSON"); !ok || l.sev != sevWarn {
		t.Errorf("output that is not JSON should warn, not read as up to date:\n%s", texts(g))
	}

	upkeepFixtures(t, "")
	g = checkUpkeep(repo, t.TempDir(), t.TempDir())
	if l, ok := line(g, "Homebrew packages up to date"); !ok || l.sev != sevOK {
		t.Errorf("nothing outdated should be OK")
	}
	if strings.Contains(texts(g), "fetched") || strings.Contains(texts(g), "last checked") {
		t.Errorf("with no FETCH_HEAD the Homebrew lines should name no fetch:\n%s", texts(g))
	}
}

// A cask whose apps on disk all have its latest version updated itself, and
// only Homebrew's record is behind: it is not counted, and a detail line under
// the casks line names it, or under the line that says all are up to date.
// Anything that leaves the app's version unknown or different keeps the cask
// counted.
func TestUpkeepHomebrewSelfUpdated(t *testing.T) {
	repo := mimacRepo(t)
	homebrew := upkeepFixtures(t, `jq\n`)
	brewCask(t, homebrew, "claude", "4.16336.0,61c5bb50", "4.16336.0") // updated itself
	brewCask(t, homebrew, "brave-browser", "1.98.63.0", "156.1.98.62") // its own version scheme
	brewCask(t, homebrew, "firefox", "159.0.1", "159.0")               // behind
	brewCask(t, homebrew, "zoom", "7.2.5.90525")                       // a pkg, with no app to read
	brewCask(t, homebrew, "suite", "2.0", "2.0", "1.9")                // one app of two behind
	brewCask(t, homebrew, "ghost", "3.0", "")                          // no Info.plist at the target
	g := checkUpkeep(repo, t.TempDir(), t.TempDir())
	head := lineIndex(g, "5 Homebrew casks outdated: brave-browser, firefox, ghost, suite, zoom")
	if head < 0 || g.lines[head].sev != sevWarn {
		t.Fatalf("every cask but claude should be counted:\n%s", texts(g))
	}
	const one = "  not counted, as the app updated itself, and make update reinstalls it: claude"
	if head+1 >= len(g.lines) || g.lines[head+1].text != one || g.lines[head+1].sev != sevInfo {
		t.Errorf("the detail line should come right under the casks line, as info:\n%s", texts(g))
	}

	// With formulae alone outdated, the detail goes under the casks line that
	// says they are up to date, not under the formulae line.
	homebrew = upkeepFixtures(t, `jq\n`)
	brewCask(t, homebrew, "claude", "4.16336.0,61c5bb50", "4.16336.0")
	g = checkUpkeep(repo, t.TempDir(), t.TempDir())
	head = lineIndex(g, "Homebrew casks up to date")
	if head < 1 || !strings.HasPrefix(g.lines[head-1].text, "1 Homebrew formula outdated") ||
		head+1 >= len(g.lines) || g.lines[head+1].text != one {
		t.Errorf("the detail line should come under the casks line:\n%s", texts(g))
	}

	homebrew = upkeepFixtures(t, "")
	brewCask(t, homebrew, "raycast", "2.11.1.0", "2.11.1.0")
	brewCask(t, homebrew, "claude", "4.16336.0,61c5bb50", "4.16336.0")
	g = checkUpkeep(repo, t.TempDir(), t.TempDir())
	head = lineIndex(g, "Homebrew packages up to date")
	if head < 0 || g.lines[head].sev != sevOK {
		t.Fatalf("with every listed app current, Homebrew should be up to date:\n%s", texts(g))
	}
	const two = "  not counted, as the apps updated themselves, and make update reinstalls them: claude, raycast"
	if head+1 >= len(g.lines) || g.lines[head+1].text != two {
		t.Errorf("the detail line should name both, sorted:\n%s", texts(g))
	}

	// When brew info fails, nothing shows an app to be current.
	homebrew = upkeepFixtures(t, "")
	brewCask(t, homebrew, "claude", "4.16336.0,61c5bb50", "4.16336.0")
	write(t, filepath.Join(homebrew, "info.json"), "Error: not JSON")
	g = checkUpkeep(repo, t.TempDir(), t.TempDir())
	if _, ok := line(g, "1 Homebrew cask outdated: claude"); !ok || strings.Contains(texts(g), "not counted") {
		t.Errorf("without brew info the cask should stay counted:\n%s", texts(g))
	}
}

// The Homebrew lines say when brew update last checked, from FETCH_HEAD in
// Homebrew's repository, and a check two days old warns on a line of its own.
func TestUpkeepHomebrewFetched(t *testing.T) {
	fixed := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	oldNow := now
	now = func() time.Time { return fixed }
	t.Cleanup(func() { now = oldNow })
	repo := mimacRepo(t)
	fetched := func(homebrew string, age time.Duration) {
		t.Helper()
		p := filepath.Join(homebrew, ".git", "FETCH_HEAD")
		write(t, p, "")
		if err := os.Chtimes(p, fixed.Add(-age), fixed.Add(-age)); err != nil {
			t.Fatal(err)
		}
	}
	const stale = "Homebrew last checked for new versions"

	fetched(upkeepFixtures(t, ""), 3*time.Hour)
	g := checkUpkeep(repo, t.TempDir(), t.TempDir())
	if l, ok := line(g, "Homebrew packages up to date, fetched 3 hours ago"); !ok || l.sev != sevOK {
		t.Errorf("a fresh check should show its age on the OK line:\n%s", texts(g))
	}
	if _, ok := line(g, stale); ok {
		t.Errorf("a check 3 hours old should not warn:\n%s", texts(g))
	}

	homebrew := upkeepFixtures(t, `wget\n`)
	brewCask(t, homebrew, "zoom", "7.2.5.90525")
	fetched(homebrew, 47*time.Hour)
	g = checkUpkeep(repo, t.TempDir(), t.TempDir())
	if l, ok := line(g, "1 Homebrew formula outdated, fetched 47 hours ago: wget"); !ok || l.fix != fixUpdateFormulae {
		t.Errorf("the age should come before the names:\n%s", texts(g))
	}
	if l, ok := line(g, "1 Homebrew cask outdated: zoom"); !ok || l.fix != fixUpdateCasks {
		t.Errorf("the age should be on the first Homebrew line alone:\n%s", texts(g))
	}
	if _, ok := line(g, stale); ok {
		t.Errorf("a check 47 hours old should not warn:\n%s", texts(g))
	}

	homebrew = upkeepFixtures(t, "")
	brewCask(t, homebrew, "zoom", "7.2.5.90525")
	fetched(homebrew, 47*time.Hour)
	g = checkUpkeep(repo, t.TempDir(), t.TempDir())
	if _, ok := line(g, "Homebrew formulae up to date, fetched 47 hours ago"); !ok {
		t.Errorf("with casks alone outdated, the age should be on the formulae line, which comes first:\n%s", texts(g))
	}

	fetched(upkeepFixtures(t, ""), 48*time.Hour)
	g = checkUpkeep(repo, t.TempDir(), t.TempDir())
	if l, ok := line(g, stale+" 2 days ago: the list above can miss an update"); !ok || l.sev != sevWarn || l.fix != fixUpdate {
		t.Errorf("a check 2 days old should warn with %q:\n%s", fixUpdate, texts(g))
	}

	// /usr/local/bin/brew is a link into /usr/local/Homebrew: the repository
	// is the link's target's, not the link's.
	homebrew = upkeepFixtures(t, "")
	fetched(homebrew, time.Hour)
	links := filepath.Join(t.TempDir(), "bin")
	if err := os.MkdirAll(links, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(homebrew, "bin", "brew"), filepath.Join(links, "brew")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", links+string(os.PathListSeparator)+os.Getenv("PATH"))
	g = checkUpkeep(repo, t.TempDir(), t.TempDir())
	if _, ok := line(g, "Homebrew packages up to date, fetched 1 hour ago"); !ok {
		t.Errorf("a brew linked into the repository should find its FETCH_HEAD:\n%s", texts(g))
	}
}

func TestUpkeepMacOSUpdates(t *testing.T) {
	upkeepFixtures(t, "")
	update := func(name, ver string) string {
		return `<dict><key>Display Name</key><string>` + name + `</string><key>Display Version</key><string>` + ver + `</string></dict>`
	}
	write(t, suPlist, plistXML(`<dict><key>LastSuccessfulDate</key><date>2026-09-30T08:00:00Z</date>
		<key>RecommendedUpdates</key><array>`+update("macOS Tahoe 26.0.2", "26.0.2")+update("macOS 27.0.1", "27.0.1")+`</array></dict>`))
	lines := macOSUpdateLines()
	g := group{"x", linesSev(lines), lines, ""}
	if l, ok := line(g, "1 macOS update for macOS 26"); !ok || l.fix != fixUpdates || !strings.Contains(l.text, "macOS Tahoe 26.0.2") {
		t.Errorf("an update for the installed major version should warn with %q:\n%s", fixUpdates, texts(g))
	}
	if l, ok := line(g, "being a major upgrade: macOS 27.0.1"); !ok || l.sev != sevInfo {
		t.Errorf("a major upgrade should be named, as information, and never counted:\n%s", texts(g))
	}

	write(t, suPlist, plistXML(`<dict><key>RecommendedUpdates</key><array>`+update("macOS 27.0.1", "27.0.1")+`</array></dict>`))
	lines = macOSUpdateLines()
	g = group{"x", linesSev(lines), lines, ""}
	if g.sev != sevOK {
		t.Errorf("only a major upgrade on offer should leave the check OK, got %v:\n%s", g.sev, texts(g))
	}

	if err := os.Remove(suPlist); err != nil {
		t.Fatal(err)
	}
	if lines := macOSUpdateLines(); len(lines) != 1 || lines[0].sev != sevInfo {
		t.Errorf("no record of a check should be one line of information, got %+v", lines)
	}
}

// Safari and the Command Line Tools carry versions ahead of the OS, and make
// updates installs them: macos-updates applies its version test to macOS
// alone. mrk-status once applied it to every entry, said "No macOS update", and
// named both as major upgrades (mrk audit 20, X-3). This Mac's own record
// offered Safari 27.0 on macOS 15 on 2026-10-03.
func TestUpkeepOnlyMacOSIsEverAMajorUpgrade(t *testing.T) {
	upkeepFixtures(t, "") // macOS 26.0.1 is installed
	entry := func(name, ver, id string) string {
		s := `<dict><key>Display Version</key><string>` + ver + `</string><key>Identifier</key><string>` + id + `</string>`
		if name != "" {
			s += `<key>Display Name</key><string>` + name + `</string>`
		}
		return s + `</dict>`
	}
	record := func(entries ...string) {
		t.Helper()
		write(t, suPlist, plistXML(`<dict><key>RecommendedUpdates</key><array>`+strings.Join(entries, "")+`</array></dict>`))
	}
	safari := entry("Safari", "27.0", "Safari27.0TahoeAuto-27.0")
	clt := entry("Command Line Tools for Xcode", "27.0", "Command Line Tools for Xcode-27.0")
	// The entry this Mac's record held on 2026-10-01.
	upgrade := entry("macOS 27.0.1", "27.0.1", "MSU_UPDATE_26A5434_full_27.0.1_major")

	record(safari, clt, upgrade)
	lines := macOSUpdateLines()
	g := group{"x", linesSev(lines), lines, ""}
	if l, ok := line(g, "2 macOS updates for macOS 26"); !ok || l.sev != sevWarn || l.fix != fixUpdates ||
		!strings.Contains(l.text, "Safari 27.0") || !strings.Contains(l.text, "Command Line Tools for Xcode 27.0") {
		t.Errorf("Safari and the Command Line Tools should be counted as updates, with %q:\n%s", fixUpdates, texts(g))
	}
	if l, ok := line(g, "being a major upgrade:"); !ok || l.text != "  offered, and never installed by MiMac, being a major upgrade: macOS 27.0.1" {
		t.Errorf("only macOS 27.0.1 should be named as a major upgrade:\n%s", texts(g))
	}

	// Safari alone: an update, and no major upgrade to name.
	record(safari)
	lines = macOSUpdateLines()
	g = group{"x", linesSev(lines), lines, ""}
	if _, ok := line(g, "1 macOS update for macOS 26"); !ok || len(lines) != 1 {
		t.Errorf("Safari alone should be one update and nothing else:\n%s", texts(g))
	}

	// macOS is known by its identifier too, and an entry with no name is taken
	// for macOS: each is judged by its version.
	record(entry("Tahoe 27.0", "27.0", "macOS 27-26A428"), entry("", "27.1", "x"), entry("", "26.1", "y"))
	lines = macOSUpdateLines()
	g = group{"x", linesSev(lines), lines, ""}
	if l, ok := line(g, "1 macOS update for macOS 26"); !ok || !strings.HasSuffix(l.text, ": macOS 26.1") {
		t.Errorf("a nameless 26.1 should be the one update:\n%s", texts(g))
	}
	if l, ok := line(g, "being a major upgrade:"); !ok || !strings.HasSuffix(l.text, ": Tahoe 27.0, macOS 27.1") {
		t.Errorf("an entry whose identifier says macOS, and a nameless 27.1, should be the major upgrades:\n%s", texts(g))
	}
}

// ── Time Machine ────────────────────────────────────────────────────────────

func TestTimeMachine(t *testing.T) {
	dir := t.TempDir()
	old, oldNow := tmPlist, now
	tmPlist = filepath.Join(dir, "tm.plist")
	fixed := time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC)
	now = func() time.Time { return fixed }
	t.Cleanup(func() { tmPlist, now = old, oldNow })

	at := func(d time.Duration) string { return fixed.Add(-d).Format(time.RFC3339) }
	dest := func(inner string) string {
		return `<dict><key>AutoBackup</key><true/><key>Destinations</key><array><dict>` + inner + `</dict></array></dict>`
	}
	for _, tc := range []struct {
		name, plist, want string
		sev               severity
	}{
		{"no destination", `<dict><key>PreferencesVersion</key><integer>6</integer></dict>`,
			"No destination: Time Machine is not backing up", sevWarn},
		{"a backup two hours old", dest(`<key>SnapshotDates</key><array><date>` + at(30*time.Hour) + `</date><date>` + at(2*time.Hour) + `</date></array>`),
			"Last backup 2 hours ago", sevOK},
		{"three days old", dest(`<key>SnapshotDates</key><array><date>` + at(72*time.Hour) + `</date></array>`),
			"Last backup 3 days ago", sevWarn},
		{"ten days old", dest(`<key>SnapshotDates</key><array><date>` + at(240*time.Hour) + `</date></array>`),
			"Last backup 10 days ago", sevErr},
		{"only the reference snapshot date", dest(`<key>ReferenceLocalSnapshotDate</key><date>` + at(time.Hour) + `</date>`),
			"Last backup 1 hour ago", sevOK},
		{"a destination with no backup yet", dest(`<key>DestinationID</key><string>X</string>`),
			"No completed backup recorded, on 1 destination", sevWarn},
		{"automatic backups off", `<dict><key>AutoBackup</key><false/><key>Destinations</key><array><dict><key>SnapshotDates</key><array><date>` + at(time.Hour) + `</date></array></dict></array></dict>`,
			"Automatic backups are off", sevWarn},
		// This Mac's record on 2026-10-03: the last backup to TM, two
		// destinations, and later attempts that recorded none.
		{"the destination named, and an attempt that did not complete",
			`<dict><key>AutoBackup</key><true/><key>Destinations</key><array>` +
				`<dict><key>LastKnownVolumeName</key><string>Backups of MacBook Pro</string><key>AttemptDates</key><array><date>` + at(7*24*time.Hour) + `</date></array></dict>` +
				`<dict><key>LastKnownVolumeName</key><string>TM</string><key>SnapshotDates</key><array><date>` + at(18*24*time.Hour) + `</date></array>` +
				`<key>AttemptDates</key><array><date>` + at(18*24*time.Hour+5*time.Minute) + `</date><date>` + at(7*24*time.Hour) + `</date></array></dict>` +
				`</array></dict>`,
			"Last backup 18 days ago", sevErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			write(t, tmPlist, plistXML(tc.plist))
			g := checkTimeMachine()
			if _, ok := line(g, tc.want); !ok || g.sev != tc.sev {
				t.Errorf("want %q at sev %v, got sev %v:\n%s", tc.want, tc.sev, g.sev, texts(g))
			}
		})
	}

	// The record above, in full: where the last backup went, and the attempt.
	g := checkTimeMachine()
	if l, ok := line(g, "Last backup 18 days ago"); !ok || !strings.HasSuffix(l.text, ", to TM; 2 destinations") {
		t.Errorf("the last backup should name its destination and count both:\n%s", texts(g))
	}
	if l, ok := line(g, "the last attempt, 7 days ago, did not complete"); !ok || l.sev != sevInfo {
		t.Errorf("an attempt after the last backup should be named, as information:\n%s", texts(g))
	}

	// The attempt of a backup that finished is not one that failed, whether
	// Time Machine stamps it at the start, before the snapshot, or at the end,
	// a few minutes after it. Its record keeps only a week of attempts, so
	// which one it does could not be read from this Mac's.
	for _, offset := range []time.Duration{10 * time.Minute, -5 * time.Minute} {
		write(t, tmPlist, plistXML(`<dict><key>AutoBackup</key><true/><key>Destinations</key><array><dict>`+
			`<key>AttemptDates</key><array><date>`+at(2*time.Hour+offset)+`</date></array>`+
			`<key>SnapshotDates</key><array><date>`+at(2*time.Hour)+`</date></array></dict></array></dict>`))
		if _, ok := line(checkTimeMachine(), "did not complete"); ok {
			t.Errorf("an attempt %v from its backup was reported as not completing:\n%s", -offset, texts(checkTimeMachine()))
		}
	}

	// A destination that never completed one, and an attempt.
	write(t, tmPlist, plistXML(`<dict><key>AutoBackup</key><true/><key>Destinations</key><array><dict>`+
		`<key>AttemptDates</key><array><date>`+at(3*24*time.Hour)+`</date></array></dict></array></dict>`))
	g = checkTimeMachine()
	if _, ok := line(g, "No completed backup recorded, on 1 destination"); !ok || g.sev != sevWarn {
		t.Errorf("no backup at all should warn:\n%s", texts(g))
	}
	if _, ok := line(g, "the last attempt, 3 days ago, did not complete"); !ok {
		t.Errorf("the attempt should be named:\n%s", texts(g))
	}
}

// ── Installation ────────────────────────────────────────────────────────────

func TestFoldKeepsProblemsAndOffersOnlyARepair(t *testing.T) {
	parts := []group{
		{"Fine", sevOK, []statusLine{sl(sevOK, "all good"), sl(sevOK, "detail that should not show")}, ""},
		{"Optional", sevInfo, []statusLine{sl(sevInfo, "Not applied — run: make defaults")}, "make defaults"},
		{"Broken", sevWarn, []statusLine{sl(sevInfo, "3 linked, 1 broken"), sl(sevWarn, "x (broken)"), sl(sevInfo, "an aside")}, "make fix-exec"},
		{"Worse", sevErr, []statusLine{sl(sevErr, "gone")}, "make worse"},
	}
	g := fold("Installation", parts)
	if g.sev != sevErr {
		t.Errorf("the panel should take the worst severity, got %v", g.sev)
	}
	if g.fix != "make fix-exec" {
		t.Errorf("the panel's fix should be the first among checks that warn or err, got %q", g.fix)
	}
	got := texts(g)
	for _, want := range []string{"Fine — all good", "Optional — Not applied", "Broken — 3 linked, 1 broken", "  x (broken)", "Worse — gone"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q:\n%s", want, got)
		}
	}
	for _, not := range []string{"detail that should not show", "an aside"} {
		if strings.Contains(got, not) {
			t.Errorf("a line that neither warns nor errs should not be folded in: %q", not)
		}
	}
	if l, _ := line(g, "Optional"); l.fix != "" {
		t.Errorf("an informational check's suggestion is not a repair, and should carry no fix, got %q", l.fix)
	}
}

// ── The whole dashboard ─────────────────────────────────────────────────────

func TestPanelsComeDailyFirst(t *testing.T) {
	upkeepFixtures(t, "")
	old := tmPlist
	tmPlist = filepath.Join(t.TempDir(), "tm.plist")
	t.Cleanup(func() { tmPlist = old })
	write(t, tmPlist, plistXML(`<dict/>`))
	repo := mimacRepo(t)
	write(t, filepath.Join(repo, "scripts", "sync"), "#!/bin/sh\nexit 0\n")
	if err := os.Chmod(filepath.Join(repo, "scripts", "sync"), 0o755); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, g := range collect(repo, t.TempDir(), t.TempDir()) {
		got = append(got, g.name)
	}
	if want := "Unrecorded,Upkeep,Time Machine Backups,Installation"; strings.Join(got, ",") != want {
		t.Errorf("panels = %s, want %s", strings.Join(got, ","), want)
	}
}

func TestPlainPrintsEveryPanelAndFix(t *testing.T) {
	groups := []group{
		{"Unrecorded", sevWarn, []statusLine{slFix(sevWarn, "1 package installed but not in the Brewfile: jq", fixSyncAdd), sl(sevOK, "~/MiMac: committed and pushed")}, fixSyncAdd},
		{"Time Machine Backups", sevOK, []statusLine{sl(sevOK, "Last backup 1 hour ago")}, ""},
	}
	var b bytes.Buffer
	renderPlain(&b, groups)
	out := b.String()
	for _, want := range []string{"mimac-status  1 warning", "\n⚠ Unrecorded\n", "    ⚠ 1 package installed but not in the Brewfile: jq  → make sync ARGS=-c",
		"    ✓ ~/MiMac: committed and pushed", "\n✓ Time Machine Backups\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "\x1b[") {
		t.Errorf("output to something that is not a terminal should carry no colour codes:\n%q", out)
	}
}

// ── Property lists ──────────────────────────────────────────────────────────

func TestDecodePlistXML(t *testing.T) {
	v, err := decodePlistXML([]byte(plistXML(`<dict>
		<key>s</key><string>a &amp; b</string>
		<key>i</key><integer>-3</integer>
		<key>r</key><real>1.5</real>
		<key>t</key><true/><key>f</key><false/>
		<key>d</key><date>2026-09-30T08:00:00Z</date>
		<key>b</key><data>aGVs
		bG8=</data>
		<key>a</key><array><string>x</string><dict><key>k</key><string>v</string></dict></array>
		<key>empty</key><dict/>
	</dict>`)))
	if err != nil {
		t.Fatal(err)
	}
	m := pDict(v)
	if pString(m["s"]) != "a & b" || m["i"] != int64(-3) || m["r"] != 1.5 {
		t.Errorf("scalars: %#v", m)
	}
	if b, ok := pBool(m["t"]); !ok || !b {
		t.Errorf("<true/> = %#v", m["t"])
	}
	if b, ok := pBool(m["f"]); !ok || b {
		t.Errorf("<false/> = %#v", m["f"])
	}
	if d, ok := pTime(m["d"]); !ok || !d.Equal(time.Date(2026, 9, 30, 8, 0, 0, 0, time.UTC)) {
		t.Errorf("<date> = %#v", m["d"])
	}
	if string(m["b"].([]byte)) != "hello" {
		t.Errorf("<data> = %q", m["b"])
	}
	a := pArray(m["a"])
	if len(a) != 2 || pString(a[0]) != "x" || pString(pDict(a[1])["k"]) != "v" {
		t.Errorf("<array> = %#v", a)
	}
	if e := pDict(m["empty"]); e == nil || len(e) != 0 {
		t.Errorf("<dict/> = %#v", m["empty"])
	}
	for _, bad := range []string{"not xml", plistXML(`<dict><string>no key</string></dict>`), plistXML(`<integer>x</integer>`)} {
		if _, err := decodePlistXML([]byte(bad)); err == nil {
			t.Errorf("%q should not decode", bad)
		}
	}
}

func TestPanelSeverityIgnoresAsides(t *testing.T) {
	for _, tc := range []struct {
		in   []severity
		want severity
	}{
		{[]severity{sevOK, sevInfo}, sevOK},
		{[]severity{sevInfo, sevInfo}, sevInfo},
		{[]severity{sevInfo, sevWarn, sevOK}, sevWarn},
		{[]severity{sevErr, sevInfo}, sevErr},
		{nil, sevOK},
	} {
		if got := panelSev(tc.in...); got != tc.want {
			t.Errorf("panelSev(%v) = %v, want %v", tc.in, got, tc.want)
		}
	}
}
