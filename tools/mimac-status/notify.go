package main

// --notify: the dashboard, for someone who does not open it. The
// com.user.status_notify agent runs it every day, and it asks, in a dialog,
// when the panels hold a problem, so nothing waits on a terminal being opened.
// On 2026-12-09 the Time Machine panel had shown an error for 74 days, the
// last backup was 85 days old, and nobody had seen it.
//
// A dialog, not a notification. osascript's notifications come from Script
// Editor, and on this Mac Notification Center accepted them and showed nothing
// (usernoted: "visibility: []", as for every non-system app's). A dialog
// passes no notification setting, and its button opens the dashboard, which a
// notification posted by osascript cannot.
//
// A problem is an error line, or a warning line other than the outdated
// Homebrew formulae and casks: something is outdated nearly every day, and a
// daily notification for it would teach its reader to ignore the rest, as
// mrk's Dipstick leaves them out of its icon. They stay in the dashboard.
//
// The same problems are not asked about again until a week has passed: the
// state file holds a key for the set last answered and when. Numbers are taken
// out of the key, so "Last backup 85 days ago" and "86 days ago" are the same
// problem, while a problem that is new, or gone and back, is asked about the
// day it appears. A dialog nobody answers records nothing, so the next day's
// run asks again.

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// notifyRepeat is how long the same problems wait before they are asked about
// again.
const notifyRepeat = 7 * 24 * time.Hour

// notifyShown is how many problems the dialog names.
const notifyShown = 6

// dialogTimeout is how long the dialog waits for an answer before it closes
// itself, so a Mac left alone does not hold the agent's run for days.
const dialogTimeout = 4 * time.Hour

// problem is a line worth a notification, with the panel it came from.
type problem struct {
	panel, text string
	sev         severity
}

// problems are the error lines, then the warning lines, of every panel in
// order, leaving out the outdated Homebrew formulae and casks.
func problems(groups []group) []problem {
	var errs, warns []problem
	for _, g := range groups {
		for _, l := range g.lines {
			switch {
			case l.sev == sevErr:
				errs = append(errs, problem{g.name, strings.TrimSpace(l.text), l.sev})
			case l.sev == sevWarn && l.fix != fixUpdateFormulae && l.fix != fixUpdateCasks:
				warns = append(warns, problem{g.name, strings.TrimSpace(l.text), l.sev})
			}
		}
	}
	return append(errs, warns...)
}

var digits = regexp.MustCompile(`[0-9]+`)

// problemsKey names a set of problems, with their numbers taken out.
func problemsKey(ps []problem) string {
	h := sha256.New()
	for _, p := range ps {
		fmt.Fprintf(h, "%s\t%s\n", p.panel, digits.ReplaceAllString(p.text, "#"))
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// notifyState is what the last post recorded: the key of its problems and
// when. The zero value is "never posted".
type notifyState struct {
	key string
	at  time.Time
}

func readNotifyState(path string) notifyState {
	b, err := os.ReadFile(path)
	if err != nil {
		return notifyState{}
	}
	f := strings.Fields(string(b))
	if len(f) != 2 {
		return notifyState{}
	}
	sec, err := strconv.ParseInt(f[1], 10, 64)
	if err != nil {
		return notifyState{}
	}
	return notifyState{f[0], time.Unix(sec, 0)}
}

func writeNotifyState(path string, s notifyState) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(fmt.Sprintf("%s %d\n", s.key, s.at.Unix())), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// dialogText is what the dialog says: the counts, then the problems, errors
// first.
func dialogText(ps []problem) string {
	errs, warns := 0, 0
	for _, p := range ps {
		if p.sev == sevErr {
			errs++
		} else {
			warns++
		}
	}
	var parts []string
	if errs > 0 {
		parts = append(parts, plural(errs, "error", "errors"))
	}
	if warns > 0 {
		parts = append(parts, plural(warns, "warning", "warnings"))
	}
	lines := []string{"The dashboard shows " + strings.Join(parts, " and ") + ":", ""}
	for i, p := range ps {
		if i == notifyShown {
			lines = append(lines, fmt.Sprintf("and %d more", len(ps)-notifyShown))
			break
		}
		lines = append(lines, p.sev.icon()+" "+p.text)
	}
	return strings.Join(append(lines, "", "Open status to see the fix for each."), "\n")
}

// dialogAnswer is what the person did with the dialog.
type dialogAnswer int

const (
	answerNone  dialogAnswer = iota // it closed itself after dialogTimeout
	answerLater                     // "Later"
	answerOpen                      // "Open status"
)

func (a dialogAnswer) String() string {
	switch a {
	case answerOpen:
		return "Open status"
	case answerLater:
		return "Later"
	}
	return "no answer"
}

// askDialog shows the dialog through osascript and returns the button chosen.
// The text goes in as arguments, so no quoting of it can break the script.
// Neither button is a cancel button, which would make "Later" an error
// (-128). A variable so the tests can answer instead.
var askDialog = func(title, text string, timeout time.Duration) (dialogAnswer, error) {
	out, err := exec.Command("osascript",
		"-e", "on run argv",
		"-e", "activate",
		"-e", `set r to display dialog (item 2 of argv) with title (item 1 of argv) buttons {"Later", "Open status"} default button "Open status" with icon caution giving up after ((item 3 of argv) as integer)`,
		"-e", `if gave up of r then return ""`,
		"-e", "return button returned of r",
		"-e", "end run",
		title, text, strconv.Itoa(int(timeout/time.Second))).CombinedOutput()
	if err != nil {
		return answerNone, fmt.Errorf("osascript: %v: %s", err, strings.TrimSpace(string(out)))
	}
	switch strings.TrimSpace(string(out)) {
	case "Open status":
		return answerOpen, nil
	case "Later":
		return answerLater, nil
	}
	return answerNone, nil
}

// openStatus opens the dashboard in a new Terminal window. Terminal, because
// it is on every Mac. A variable so the tests can record the call instead.
var openStatus = func(statusPath string) error {
	out, err := exec.Command("open", "-a", "Terminal", statusPath).CombinedOutput()
	if err != nil {
		return fmt.Errorf("open: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// runNotify decides whether the panels are worth asking about, asks, opens the
// dashboard (statusPath) when asked to, and records an answered dialog in
// statePath. It writes one line on w saying what it did, for the agent's log.
// Its error is a dialog, an open or a state file that failed.
func runNotify(w io.Writer, groups []group, statePath, statusPath string) error {
	ps := problems(groups)
	stamp := now().Format("2006-01-02 15:04")
	if len(ps) == 0 {
		// Forget the last answer, so a problem that comes back is new.
		if err := os.Remove(statePath); err != nil && !os.IsNotExist(err) {
			return err
		}
		fmt.Fprintf(w, "%s  all clear: nothing to ask\n", stamp)
		return nil
	}
	key := problemsKey(ps)
	last := readNotifyState(statePath)
	if last.key == key && now().Sub(last.at) < notifyRepeat {
		fmt.Fprintf(w, "%s  %s, answered %s: not asked again until a week has passed\n",
			stamp, plural(len(ps), "problem", "problems"), ago(now().Sub(last.at)))
		return nil
	}
	asked := now()
	text := dialogText(ps)
	answer, err := askDialog("MiMac", text, dialogTimeout)
	if err != nil {
		return err
	}
	summary := strings.ReplaceAll(strings.SplitN(text, "\n\n", 2)[0], "\n", " ")
	if answer == answerNone {
		fmt.Fprintf(w, "%s  asked (%s), no answer: asking again tomorrow\n", stamp, summary)
		return nil
	}
	if err := writeNotifyState(statePath, notifyState{key, asked}); err != nil {
		return err
	}
	fmt.Fprintf(w, "%s  asked (%s), answered %s\n", stamp, summary, answer)
	if answer == answerOpen {
		return openStatus(statusPath)
	}
	return nil
}
