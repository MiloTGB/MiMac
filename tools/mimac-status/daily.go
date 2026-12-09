package main

// The daily panels, first in the dashboard: what this Mac holds that the next
// one would not get (Unrecorded), what has fallen behind (Upkeep), and whether
// Time Machine is keeping a copy. The installation checks, which on a Mac set
// up months ago are green every day and say nothing about the day's work, are
// folded into one Installation panel, last. Ported from mrk-status.
//
// Where another MiMac command already decides a question, the panel asks that
// command rather than deciding it again: Brewfile drift is `sync --check`, and
// build freshness is lib.sh's tool_freshness. doctor asks the same two, so the
// three cannot disagree.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The fixes the daily panels offer. Each runs as `cd <repoRoot> && <fix>`;
// TestEveryFixCommandResolves holds each one to resolving there.
const (
	fixSyncAdd    = "make sync ARGS=-c"
	fixPush       = "git push"
	fixSnapshot   = "make snapshot-prefs"
	fixPull       = "make pull"
	fixUpdate     = "make update"
	fixUpdates    = "make updates"
	fixBuildTools = "make build-tools"
	// The Homebrew packages of one kind, with brew alone (run_update).
	fixUpdateFormulae = "make update ARGS=--formulae"
	fixUpdateCasks    = "make update ARGS=--casks"
)

var dailyFixes = []string{fixSyncAdd, fixPush, fixSnapshot, fixPull,
	fixUpdate, fixUpdates, fixBuildTools, fixUpdateFormulae, fixUpdateCasks}

// Paths the checks read, variables so the tests can point them at fixtures.
var (
	tmPlist         = "/Library/Preferences/com.apple.TimeMachine.plist"
	suPlist         = "/Library/Preferences/com.apple.SoftwareUpdate.plist"
	sysVersionPlist = "/System/Library/CoreServices/SystemVersion.plist"
	now             = time.Now
)

// slFix is a status line that carries its own fix.
func slFix(sev severity, text, fix string) statusLine {
	return statusLine{sev: sev, text: text, fix: fix}
}

// firstFix is the fix the f key runs for a panel: the first one on a line that
// warns or errs. A fix on an informational line is a suggestion, not a repair.
func firstFix(lines []statusLine) string {
	for _, l := range lines {
		if l.sev >= sevWarn && l.fix != "" {
			return l.fix
		}
	}
	return ""
}

// panelSev is a panel's severity: the worst of its lines that pass, warn or
// err, and information only when it holds nothing else. worst() ranks an
// information line above a pass, which is right for one check's lines and wrong
// for a panel: an aside, a major upgrade named and not counted, would turn a
// healthy panel grey.
func panelSev(sevs ...severity) severity {
	s, any := sevOK, false
	for _, v := range sevs {
		if v == sevInfo {
			continue
		}
		any = true
		if v > s {
			s = v
		}
	}
	if !any && len(sevs) > 0 {
		return sevInfo
	}
	return s
}

func linesSev(lines []statusLine) severity {
	sevs := make([]severity, len(lines))
	for i, l := range lines {
		sevs[i] = l.sev
	}
	return panelSev(sevs...)
}

// tilde shortens a path under home to ~/….
func tilde(home, p string) string {
	if home != "" && (p == home || strings.HasPrefix(p, home+"/")) {
		return "~" + strings.TrimPrefix(p, home)
	}
	return p
}

// names lists up to five names, then how many more.
func names(ns []string) string {
	if len(ns) <= 5 {
		return strings.Join(ns, ", ")
	}
	return strings.Join(ns[:5], ", ") + fmt.Sprintf(" and %d more", len(ns)-5)
}

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

func ago(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return plural(int(d/time.Minute), "minute", "minutes") + " ago"
	case d < 48*time.Hour:
		return plural(int(d/time.Hour), "hour", "hours") + " ago"
	default:
		return plural(int(d/(24*time.Hour)), "day", "days") + " ago"
	}
}

func git(dir string, args ...string) (string, error) {
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).Output()
	return strings.TrimSpace(string(out)), err
}

func countNonEmpty(s string) int {
	n := 0
	for _, l := range strings.Split(s, "\n") {
		if strings.TrimSpace(l) != "" {
			n++
		}
	}
	return n
}

// bashLib runs a lib.sh function from the checkout, its output on stdout.
func bashLib(repoRoot, script string, args ...string) (string, error) {
	full := `source "$1/scripts/lib.sh" || exit 1; shift; ` + script
	cmd := exec.Command("bash", append([]string{"-c", full, "bash", repoRoot}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil && stderr.Len() > 0 {
		err = fmt.Errorf("%v: %s", err, strings.TrimSpace(stderr.String()))
	}
	return string(out), err
}

// ── Homebrew drift ────────────────────────────────────────────────────────

// brewDrift is `sync --check`: what sync would offer to add to the Brewfile
// and what sync -p would offer to remove, by sync's own rules.
type brewDrift struct {
	adds, prunes []string // "name", casks as "name (cask)"
	noBrew       bool
	err          error
}

// brewPaths are where sync looks for Homebrew when PATH does not have it. A
// variable so the tests can say there is none.
var brewPaths = []string{"/opt/homebrew/bin/brew", "/usr/local/bin/brew"}

// brewBin is the brew to run, or "" when there is no Homebrew.
func brewBin() string {
	if p, err := exec.LookPath("brew"); err == nil {
		return p
	}
	for _, p := range brewPaths {
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return p
		}
	}
	return ""
}

// brewStaleAfter is how old Homebrew's last check for new versions can be
// before Upkeep warns. The com.user.brew_update agent checks every morning and
// at login, so a check two days old means the agent did not run.
const brewStaleAfter = 48 * time.Hour

// brewFetched is when brew update last checked for new versions: the
// modification time of FETCH_HEAD in Homebrew's repository. brew update
// touches it on every check, also when nothing is new (Library/Homebrew/cmd/
// update.sh), and brew's own auto-update reads it the same way. The repository
// holds bin/brew: /opt/homebrew/bin/brew is in it, and /usr/local/bin/brew is
// a link into /usr/local/Homebrew. ok is false when there is no FETCH_HEAD.
func brewFetched(brew string) (at time.Time, ok bool) {
	real, err := filepath.EvalSymlinks(brew)
	if err != nil {
		return time.Time{}, false
	}
	fi, err := os.Stat(filepath.Join(filepath.Dir(filepath.Dir(real)), ".git", "FETCH_HEAD"))
	if err != nil {
		return time.Time{}, false
	}
	return fi.ModTime(), true
}

// brewJSON runs brew with args and returns its stdout. HOMEBREW_NO_AUTO_UPDATE:
// it reads what the last update fetched, and must not start one.
func brewJSON(brew string, args ...string) ([]byte, error) {
	cmd := exec.Command(brew, args...)
	cmd.Env = append(os.Environ(), "HOMEBREW_NO_AUTO_UPDATE=1")
	return cmd.Output()
}

// brewOutdated is `brew outdated --greedy`: the formulae and the casks that
// have a newer version, each sorted, apart because each kind has its own fix.
// --greedy, because make update upgrades the casks that update themselves too
// (topgrade's greedy_cask, and greedy: true on every cask in the Brewfile),
// and outdated without it leaves such a cask out. It returns apart too the
// casks whose apps on disk already have that version (selfUpdated). An app
// that updates itself does not tell Homebrew, so Homebrew's record keeps the
// version it installed, and --greedy lists the cask until make update installs
// the same version again. Its error is the line to show. Ported from mrk.
func brewOutdated(brew string) (formulae, casks, selfUpdated []string, err error) {
	out, err := brewJSON(brew, "outdated", "--greedy", "--json=v2")
	if err != nil {
		return nil, nil, nil, fmt.Errorf("brew outdated failed: %v", err)
	}
	var doc struct {
		Formulae []struct {
			Name string `json:"name"`
		} `json:"formulae"`
		Casks []struct {
			Name           string `json:"name"`
			CurrentVersion string `json:"current_version"`
		} `json:"casks"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		return nil, nil, nil, fmt.Errorf("brew outdated: cannot read its JSON: %v", err)
	}
	for _, f := range doc.Formulae {
		formulae = append(formulae, f.Name)
	}
	var listed []string
	for _, c := range doc.Casks {
		listed = append(listed, c.Name)
	}
	onDisk := appVersions(brew, listed)
	for _, c := range doc.Casks {
		// A cask's version can carry a build after a comma, as
		// "4.16336.0,61c5bb50…"; the app's own version is the part before it.
		latest, _, _ := strings.Cut(c.CurrentVersion, ",")
		vs, read := onDisk[c.Name]
		if read && latest != "" && !slices.ContainsFunc(vs, func(v string) bool { return v != latest }) {
			selfUpdated = append(selfUpdated, c.Name)
		} else {
			casks = append(casks, c.Name)
		}
	}
	sort.Strings(formulae)
	sort.Strings(casks)
	sort.Strings(selfUpdated)
	return formulae, casks, selfUpdated, nil
}

// appVersions reads, for each cask, the version of each app it installs:
// CFBundleShortVersionString in the app's own Info.plist, at the target that
// brew info gives for the app. A cask is left out when it installs no app, as
// a pkg or a binary does, or when one of its apps cannot be read, and so is
// every cask when brew info fails: then nothing shows the app to be newer than
// Homebrew's record, and the cask stays counted.
func appVersions(brew string, casks []string) map[string][]string {
	if len(casks) == 0 {
		return nil
	}
	out, err := brewJSON(brew, append([]string{"info", "--json=v2", "--cask"}, casks...)...)
	if err != nil {
		return nil
	}
	var doc struct {
		Casks []struct {
			Token     string                       `json:"token"`
			Artifacts []map[string]json.RawMessage `json:"artifacts"`
		} `json:"casks"`
	}
	if json.Unmarshal(out, &doc) != nil {
		return nil
	}
	versions := map[string][]string{}
next:
	for _, c := range doc.Casks {
		var vs []string
		for _, a := range c.Artifacts {
			if _, ok := a["app"]; !ok {
				continue
			}
			var target string
			if json.Unmarshal(a["target"], &target) != nil || target == "" {
				continue next
			}
			p, err := readPlist(filepath.Join(target, "Contents", "Info.plist"))
			v := pString(pDict(p)["CFBundleShortVersionString"])
			if err != nil || v == "" {
				continue next
			}
			vs = append(vs, v)
		}
		if len(vs) > 0 {
			versions[c.Token] = vs
		}
	}
	return versions
}

func readBrewDrift(repoRoot string) brewDrift {
	if brewBin() == "" {
		return brewDrift{noBrew: true}
	}
	cmd := exec.Command(filepath.Join(repoRoot, "scripts", "sync"), "--check")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if i := strings.LastIndex(msg, "\n"); i >= 0 {
			msg = strings.TrimSpace(msg[i+1:])
		}
		if msg == "" {
			msg = err.Error()
		}
		return brewDrift{err: fmt.Errorf("sync --check failed: %s", msg)}
	}
	var d brewDrift
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Split(line, "\t")
		if len(f) != 3 {
			continue
		}
		name := f[2]
		if f[1] == "cask" {
			name += " (cask)"
		}
		switch f[0] {
		case "add":
			d.adds = append(d.adds, name)
		case "prune":
			d.prunes = append(d.prunes, name)
		}
	}
	return d
}

// ── The checkout ──────────────────────────────────────────────────────────

// repoState is a repository's unrecorded work: tracked changes, untracked
// files, and commits its upstream lacks.
type repoState struct {
	uncommitted, untracked, unpushed int
	noUpstream                       bool
	err                              error
}

func readRepoState(dir string) repoState {
	var s repoState
	out, err := git(dir, "status", "--porcelain", "--untracked-files=no")
	if err != nil {
		return repoState{err: err}
	}
	s.uncommitted = countNonEmpty(out)
	if out, err := git(dir, "ls-files", "--others", "--exclude-standard"); err == nil {
		s.untracked = countNonEmpty(out)
	}
	if out, err := git(dir, "rev-list", "--count", "@{upstream}..HEAD"); err != nil {
		s.noUpstream = true
	} else {
		s.unpushed, _ = strconv.Atoi(out)
	}
	return s
}

// newestFile is the latest modification time of any file under dir, and false
// when dir holds no file.
func newestFile(dir string) (time.Time, bool) {
	var newest time.Time
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if fi, err := d.Info(); err == nil && fi.ModTime().After(newest) {
			newest = fi.ModTime()
		}
		return nil
	})
	return newest, !newest.IsZero()
}

// ── Unrecorded ────────────────────────────────────────────────────────────

func checkUnrecorded(repoRoot, home string, drift brewDrift) group {
	var lines []statusLine

	// Homebrew, by sync's own reckoning.
	switch {
	case drift.noBrew:
		lines = append(lines, sl(sevInfo, "Homebrew is not installed: nothing to compare with the Brewfile"))
	case drift.err != nil:
		lines = append(lines, sl(sevWarn, "Brewfile: "+drift.err.Error()))
	default:
		if len(drift.adds) > 0 {
			lines = append(lines, slFix(sevWarn,
				plural(len(drift.adds), "package installed but not in the Brewfile", "packages installed but not in the Brewfile")+": "+names(drift.adds),
				fixSyncAdd))
		}
		if len(drift.prunes) > 0 {
			// No fix for the f key: on this Mac a missing package was most likely
			// removed, and on a new one it is not installed yet, and the two
			// repairs are opposites. sync-clean offers each entry before removing it.
			lines = append(lines,
				sl(sevWarn, plural(len(drift.prunes), "package in the Brewfile is not installed", "packages in the Brewfile are not installed")+": "+names(drift.prunes)),
				sl(sevInfo, "  removed on purpose: make sync-clean · not installed yet: make brew"))
		}
		if len(drift.adds) == 0 && len(drift.prunes) == 0 {
			lines = append(lines, sl(sevOK, "The Brewfile matches what Homebrew has installed"))
		}
	}

	// ~/MiMac: the dotfiles, scripts and Brewfile the next Mac is set up from.
	mimac := tilde(home, repoRoot)
	if s := readRepoState(repoRoot); s.err != nil {
		lines = append(lines, sl(sevWarn, fmt.Sprintf("%s: cannot read its git state: %v", mimac, s.err)))
	} else {
		clean := true
		if s.uncommitted > 0 {
			// No fix: what to commit, and how to describe it, is a decision.
			clean = false
			lines = append(lines, sl(sevWarn, mimac+": "+plural(s.uncommitted, "uncommitted change", "uncommitted changes")))
		}
		if s.unpushed > 0 {
			clean = false
			lines = append(lines, slFix(sevWarn, mimac+": "+plural(s.unpushed, "commit not pushed", "commits not pushed"), fixPush))
		}
		if s.noUpstream {
			clean = false
			lines = append(lines, sl(sevWarn, mimac+": the branch has no upstream, so nothing pushes it"))
		}
		if clean {
			lines = append(lines, sl(sevOK, mimac+": committed and pushed"))
		}
		if s.untracked > 0 {
			lines = append(lines, sl(sevInfo, "  "+plural(s.untracked, "untracked file", "untracked files")))
		}
	}

	lines = append(lines, prefsLines(home)...)

	return group{"Unrecorded", linesSev(lines), lines, firstFix(lines)}
}

// prefsLines reports ~/.mimac/preferences, which snapshot-prefs commits and
// pushes to mimac-prefs and post-install imports from. A snapshot commit the
// remote lacks is what the next Mac would not get, so it warns. When it is a
// clone, the age of its last commit is the last time a setting changed, and is
// information; before it is one, the newest file's age is.
func prefsLines(home string) []statusLine {
	prefsDir := filepath.Join(home, ".mimac", "preferences")
	if fi, err := os.Stat(filepath.Join(prefsDir, ".git")); err == nil && fi.IsDir() {
		var lines []statusLine
		s := readRepoState(prefsDir)
		unpushed := s.unpushed
		if s.noUpstream {
			n, _ := git(prefsDir, "rev-list", "--count", "HEAD")
			unpushed, _ = strconv.Atoi(n)
		}
		if unpushed > 0 {
			lines = append(lines, slFix(sevWarn,
				"App preferences: "+plural(unpushed, "snapshot commit", "snapshot commits")+" not pushed to mimac-prefs", fixSnapshot))
		}
		if ct, err := git(prefsDir, "log", "-1", "--format=%ct"); err == nil {
			if sec, err := strconv.ParseInt(ct, 10, 64); err == nil {
				lines = append(lines, slFix(sevInfo,
					"App preferences: last change recorded "+ago(now().Sub(time.Unix(sec, 0))), fixSnapshot))
			}
		}
		return lines
	}
	if t, ok := newestFile(prefsDir); ok {
		return []statusLine{slFix(sevInfo, "App preferences snapshotted "+ago(now().Sub(t))+", never pushed: make snapshot-prefs sets up mimac-prefs", fixSnapshot)}
	}
	return []statusLine{slFix(sevInfo, "App preferences never snapshotted to "+tilde(home, prefsDir), fixSnapshot)}
}

// ── Upkeep ────────────────────────────────────────────────────────────────

func checkUpkeep(repoRoot, home, binDir string) group {
	var lines []statusLine
	mimac := tilde(home, repoRoot)

	// ~/MiMac against origin, as of the last fetch. check-updates fetches in
	// the background once a day; nothing here waits for the network.
	def, _ := git(repoRoot, "symbolic-ref", "--quiet", "--short", "refs/remotes/origin/HEAD")
	def = strings.TrimPrefix(def, "origin/")
	if def == "" {
		def = "main"
	}
	branch, _ := git(repoRoot, "symbolic-ref", "--quiet", "--short", "HEAD")
	fetched := ""
	if p, err := git(repoRoot, "rev-parse", "--git-path", "FETCH_HEAD"); err == nil {
		if !filepath.IsAbs(p) {
			p = filepath.Join(repoRoot, p)
		}
		if fi, err := os.Stat(p); err == nil {
			fetched = ", fetched " + ago(now().Sub(fi.ModTime()))
		}
	}
	switch behind, err := git(repoRoot, "rev-list", "--count", "HEAD..origin/"+def); {
	case err != nil:
		lines = append(lines, sl(sevInfo, fmt.Sprintf("%s: no origin/%s to compare with", mimac, def)))
	case branch != def:
		lines = append(lines, sl(sevInfo, fmt.Sprintf("%s is on %s, not %s: make pull and check-updates wait for %s", mimac, orDetached(branch), def, def)))
	case behind != "0":
		n, _ := strconv.Atoi(behind)
		lines = append(lines, slFix(sevWarn, fmt.Sprintf("%s is %s behind origin/%s%s", mimac, plural(n, "commit", "commits"), def, fetched), fixPull))
	default:
		lines = append(lines, sl(sevOK, fmt.Sprintf("%s is level with origin/%s%s", mimac, def, fetched)))
	}

	// The Go tools against their source, by the rule doctor uses.
	if out, err := bashLib(repoRoot, `tool_freshness "$1" "$2"`, repoRoot, binDir); err != nil {
		lines = append(lines, sl(sevWarn, "Go tools: cannot check their builds: "+err.Error()))
	} else {
		var stale, missing []string
		for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
			f := strings.Split(l, "\t")
			if len(f) != 2 {
				continue
			}
			switch f[1] {
			case "stale":
				stale = append(stale, f[0])
			case "missing":
				missing = append(missing, f[0])
			}
		}
		if len(stale) > 0 {
			lines = append(lines, slFix(sevWarn, "Older than their source: "+names(stale), fixBuildTools))
		}
		if len(missing) > 0 {
			lines = append(lines, slFix(sevWarn, "Not built: "+names(missing), fixBuildTools))
		}
		if len(stale) == 0 && len(missing) == 0 {
			lines = append(lines, sl(sevOK, "Go tools built from the current source"))
		}
	}

	// Homebrew, as of the last brew update: outdated must not start one
	// (brewJSON). The com.user.brew_update agent runs one every morning, so
	// the data is a day old at most. Until 2026-12-09 nothing ran one on a
	// schedule, and this line counted 32 outdated from data 9 days old.
	// The first line says how old that data is, as the ~/MiMac line does for
	// its fetch, and a check older than brewStaleAfter warns on a line of its
	// own. A cask whose app already has the latest version is not counted, and
	// a detail line names it (brewOutdated).
	//
	// Once anything is outdated, the formulae and the casks each have a line
	// and a fix of their own. A cask upgrade replaces an app in /Applications,
	// which may be open, and a formula upgrade replaces nothing that is, so
	// the formulae can be upgraded at any time and the casks when it suits.
	if brew := brewBin(); brew == "" {
		lines = append(lines, sl(sevInfo, "Homebrew is not installed"))
	} else {
		fetched := ""
		var age time.Duration
		at, known := brewFetched(brew)
		if known {
			age = now().Sub(at)
			fetched = ", fetched " + ago(age)
		}
		formulae, casks, selfUpdated, err := brewOutdated(brew)
		switch {
		case err != nil:
			lines = append(lines, sl(sevWarn, err.Error()))
		case len(formulae) == 0 && len(casks) == 0:
			lines = append(lines, sl(sevOK, "Homebrew packages up to date"+fetched))
		default:
			if len(formulae) > 0 {
				lines = append(lines, slFix(sevWarn, plural(len(formulae), "Homebrew formula outdated", "Homebrew formulae outdated")+fetched+": "+names(formulae), fixUpdateFormulae))
			} else {
				lines = append(lines, sl(sevOK, "Homebrew formulae up to date"+fetched))
			}
			if len(casks) > 0 {
				lines = append(lines, slFix(sevWarn, plural(len(casks), "Homebrew cask outdated", "Homebrew casks outdated")+": "+names(casks), fixUpdateCasks))
			} else {
				lines = append(lines, sl(sevOK, "Homebrew casks up to date"))
			}
		}
		// Under the casks line, or under the line that says all are up to date.
		switch n := len(selfUpdated); {
		case n == 1:
			lines = append(lines, sl(sevInfo, "  not counted, as the app updated itself, and make update reinstalls it: "+names(selfUpdated)))
		case n > 1:
			lines = append(lines, sl(sevInfo, "  not counted, as the apps updated themselves, and make update reinstalls them: "+names(selfUpdated)))
		}
		if known && age >= brewStaleAfter {
			lines = append(lines, slFix(sevWarn, "Homebrew last checked for new versions "+ago(age)+": the list above can miss an update", fixUpdate))
		}
	}

	lines = append(lines, macOSUpdateLines()...)
	return group{"Upkeep", linesSev(lines), lines, firstFix(lines)}
}

func orDetached(branch string) string {
	if branch == "" {
		return "a detached HEAD"
	}
	return branch
}

// isMacOSUpdate is macos-updates' is_macos, for an entry of RecommendedUpdates:
// the update is macOS itself when one of its names says so, anywhere in it. An
// entry with no name at all is taken for macOS, and judged by its version.
func isMacOSUpdate(d map[string]any) bool {
	if pString(d["Display Name"]) == "" {
		return true
	}
	for _, k := range []string{"Display Name", "Identifier", "Product Key"} {
		if strings.Contains(strings.ToLower(pString(d[k])), "macos") {
			return true
		}
	}
	return false
}

// macOSUpdateLines reads the updates macOS found at its last check, from its
// own record, which costs no network and no softwareupdate run. A macOS update
// whose major version is not the running one is a major upgrade: named, never
// counted, as macos-updates treats it.
//
// The version test is for macOS alone, as it is there. Safari and the Command
// Line Tools carry versions ahead of the OS — this Mac's record offered
// Safari 27.0 on macOS 15 — and are not upgrades: make updates installs them.
// mrk-status once took every entry through the test and named Safari as a
// major upgrade (mrk audit 20, X-3).
func macOSUpdateLines() []statusLine {
	v, err := readPlist(sysVersionPlist)
	current := pString(pDict(v)["ProductVersion"])
	if err != nil || current == "" {
		return []statusLine{sl(sevInfo, "macOS updates: cannot read the installed version")}
	}
	major := strings.SplitN(current, ".", 2)[0]
	su, err := readPlist(suPlist)
	if err != nil {
		return []statusLine{sl(sevInfo, "macOS has no record of an update check yet")}
	}
	as := ""
	if t, ok := pTime(pDict(su)["LastSuccessfulDate"]); ok {
		as = ", as of its check " + ago(now().Sub(t))
	}
	var updates, majors []string
	for _, u := range pArray(pDict(su)["RecommendedUpdates"]) {
		d := pDict(u)
		name, ver := pString(d["Display Name"]), pString(d["Display Version"])
		switch {
		case !isMacOSUpdate(d):
			// macOS's name carries its version; Safari's does not.
			if ver != "" && !strings.Contains(name, ver) {
				name += " " + ver
			}
			updates = append(updates, name)
		case strings.SplitN(ver, ".", 2)[0] == major:
			if name == "" {
				name = "macOS " + ver
			}
			updates = append(updates, name)
		default:
			if name == "" {
				name = "macOS " + ver
			}
			majors = append(majors, name)
		}
	}
	var lines []statusLine
	if len(updates) > 0 {
		lines = append(lines, slFix(sevWarn, plural(len(updates), "macOS update", "macOS updates")+" for macOS "+major+as+": "+names(updates), fixUpdates))
	} else {
		lines = append(lines, sl(sevOK, "No macOS update for macOS "+major+as))
	}
	if len(majors) > 0 {
		lines = append(lines, sl(sevInfo, "  offered, and never installed by MiMac, being a major upgrade: "+names(majors)))
	}
	return lines
}

// ── Time Machine ──────────────────────────────────────────────────────────

const (
	tmWarnAge = 24 * time.Hour
	tmErrAge  = 7 * 24 * time.Hour
)

// checkTimeMachine reads Time Machine's own record: its destinations, whether
// it backs up on its own, and the dates of the backups each destination holds.
// The newest of those is the last backup. Attempts are recorded apart from
// backups, so an attempt newer than the last backup is one that did not finish.
func checkTimeMachine() group {
	const name = "Time Machine Backups"
	v, err := readPlist(tmPlist)
	if err != nil {
		return group{name, sevWarn, []statusLine{sl(sevWarn, "Cannot read Time Machine's settings: "+err.Error())}, ""}
	}
	root := pDict(v)
	dests := pArray(root["Destinations"])
	if len(dests) == 0 {
		return group{name, sevWarn, []statusLine{
			sl(sevWarn, "No destination: Time Machine is not backing up"),
			sl(sevInfo, "  set one up in System Settings → General → Time Machine"),
		}, ""}
	}
	var lines []statusLine
	if auto, ok := pBool(root["AutoBackup"]); ok && !auto {
		lines = append(lines, sl(sevWarn, "Automatic backups are off: Time Machine backs up only when asked"))
	}
	var last, attempt time.Time
	lastVolume := ""
	for _, d := range dests {
		dd := pDict(d)
		var dates []any
		dates = append(dates, pArray(dd["SnapshotDates"])...)
		dates = append(dates, dd["ReferenceLocalSnapshotDate"])
		for _, s := range dates {
			if t, ok := pTime(s); ok && t.After(last) {
				last, lastVolume = t, pString(dd["LastKnownVolumeName"])
			}
		}
		for _, s := range pArray(dd["AttemptDates"]) {
			if t, ok := pTime(s); ok && t.After(attempt) {
				attempt = t
			}
		}
	}
	dest := plural(len(dests), "destination", "destinations")
	// An attempt counts as unfinished only when it is clearly after the last
	// backup: a backup that finished records its snapshot shortly after the
	// attempt that started it.
	unfinished := !attempt.IsZero() && attempt.Sub(last) > time.Hour
	if last.IsZero() {
		lines = append(lines, sl(sevWarn, "No completed backup recorded, on "+dest))
		if unfinished {
			lines = append(lines, sl(sevInfo, "  the last attempt, "+ago(now().Sub(attempt))+", did not complete"))
		}
		return group{name, linesSev(lines), lines, ""}
	}
	age := now().Sub(last)
	to := ""
	if lastVolume != "" {
		to = " to " + lastVolume + ";"
	}
	when := fmt.Sprintf("Last backup %s (%s),%s %s", ago(age), last.Local().Format("2006-01-02 15:04"), to, dest)
	switch {
	case age > tmErrAge:
		lines = append(lines, sl(sevErr, when))
	case age > tmWarnAge:
		lines = append(lines, sl(sevWarn, when))
	default:
		lines = append(lines, sl(sevOK, when))
	}
	if unfinished {
		lines = append(lines, sl(sevInfo, "  the last attempt, "+ago(now().Sub(attempt))+", did not complete: is the backup disk connected?"))
	}
	return group{name, linesSev(lines), lines, ""}
}

// ── Installation ──────────────────────────────────────────────────────────

// brewfileSummary is the Brewfile's part of Installation: how much it tracks,
// and how much of that is installed, from the same drift Unrecorded reports.
func brewfileSummary(repoRoot string, drift brewDrift) group {
	path := filepath.Join(repoRoot, "Brewfile")
	f, err := os.Open(path)
	if err != nil {
		return group{"Brewfile", sevWarn, []statusLine{sl(sevWarn, "Not found at "+path)}, ""}
	}
	defer f.Close()
	formulae, casks := 0, 0
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		l := strings.TrimSpace(sc.Text())
		switch {
		case reBrewPkg.MatchString(l):
			formulae++
		case reCaskPkg.MatchString(l):
			casks++
		}
	}
	if err := sc.Err(); err != nil {
		return group{"Brewfile", sevWarn, []statusLine{sl(sevWarn, "Cannot read "+path+": "+err.Error())}, ""}
	}
	tracked := fmt.Sprintf("%d formulae and %d casks tracked", formulae, casks)
	switch {
	case drift.noBrew:
		return group{"Brewfile", sevInfo, []statusLine{sl(sevInfo, tracked+"; Homebrew is not installed")}, ""}
	case drift.err != nil:
		return group{"Brewfile", sevWarn, []statusLine{sl(sevWarn, tracked+"; "+drift.err.Error())}, ""}
	case len(drift.prunes) > 0:
		return group{"Brewfile", sevInfo, []statusLine{sl(sevInfo, fmt.Sprintf("%s, %d not installed: see Unrecorded", tracked, len(drift.prunes)))}, ""}
	}
	return group{"Brewfile", sevOK, []statusLine{sl(sevOK, tracked+", all installed")}, ""}
}

// fold makes one panel of several checks: a line for each, its severity and
// its first line, then each of its lines that warns or errs, indented. The
// panel's fix is the first fix among the checks that warn or err.
func fold(name string, parts []group) group {
	var lines []statusLine
	var sevs []severity
	fix := ""
	for _, p := range parts {
		sevs = append(sevs, p.sev)
		head := p.name
		if len(p.lines) > 0 {
			head += " — " + p.lines[0].text
		}
		partFix := ""
		if p.sev >= sevWarn {
			partFix = p.fix
			if fix == "" {
				fix = p.fix
			}
		}
		lines = append(lines, slFix(p.sev, head, partFix))
		for _, l := range p.lines[min(1, len(p.lines)):] {
			if l.sev >= sevWarn {
				lines = append(lines, sl(l.sev, "  "+l.text))
			}
		}
	}
	return group{name, panelSev(sevs...), lines, fix}
}

func checkInstallation(repoRoot, home, binDir string, drift brewDrift) group {
	stateDir := filepath.Join(home, ".mimac")
	parts := []group{
		checkDotfiles(repoRoot, home),
		checkTools(repoRoot, binDir),
		checkShell(),
		checkPATH(home, binDir),
		checkHomebrew(),
		brewfileSummary(repoRoot, drift),
		checkDefaults(stateDir),
		checkHardening(stateDir),
	}
	if g, ok := checkBackups(stateDir); ok {
		g.name = "Displaced files"
		parts = append(parts, g)
	}
	return fold("Installation", parts)
}

// ── All of it ─────────────────────────────────────────────────────────────

// collect runs every panel, the slow ones side by side: sync --check and brew
// outdated each take about a second.
func collect(repoRoot, home, binDir string) []group {
	var (
		wg    sync.WaitGroup
		drift brewDrift
		up    group
		tm    group
	)
	wg.Add(3)
	go func() { defer wg.Done(); drift = readBrewDrift(repoRoot) }()
	go func() { defer wg.Done(); up = checkUpkeep(repoRoot, home, binDir) }()
	go func() { defer wg.Done(); tm = checkTimeMachine() }()
	wg.Wait()
	var un, inst group
	wg.Add(2)
	go func() { defer wg.Done(); un = checkUnrecorded(repoRoot, home, drift) }()
	go func() { defer wg.Done(); inst = checkInstallation(repoRoot, home, binDir, drift) }()
	wg.Wait()
	return []group{un, up, tm, inst}
}
