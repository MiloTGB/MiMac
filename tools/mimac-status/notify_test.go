package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// asked is one dialog the stub was shown.
type asked struct {
	title, text string
	timeout     time.Duration
}

// notifyStub answers dialogs with answer, records each one and each open of
// the dashboard, and fixes the clock at *at.
type notifyStub struct {
	answer  dialogAnswer
	dialogs []asked
	opened  []string
	state   string
}

func stubNotify(t *testing.T, at *time.Time) *notifyStub {
	t.Helper()
	s := &notifyStub{answer: answerLater, state: filepath.Join(t.TempDir(), ".mimac", "notify-state")}
	oldAsk, oldOpen, oldNow := askDialog, openStatus, now
	askDialog = func(title, text string, timeout time.Duration) (dialogAnswer, error) {
		s.dialogs = append(s.dialogs, asked{title, text, timeout})
		return s.answer, nil
	}
	openStatus = func(statusPath string) error {
		s.opened = append(s.opened, statusPath)
		return nil
	}
	now = func() time.Time { return *at }
	t.Cleanup(func() { askDialog, openStatus, now = oldAsk, oldOpen, oldNow })
	return s
}

// run is runNotify with the stub's state file and a fixed status path.
func (s *notifyStub) run(t *testing.T, groups []group) string {
	t.Helper()
	var log bytes.Buffer
	if err := runNotify(&log, groups, s.state, "/home/bin/status"); err != nil {
		t.Fatal(err)
	}
	return log.String()
}

func panels(lines ...statusLine) []group {
	return []group{{"Upkeep", linesSev(lines), lines, ""}}
}

var (
	tmError    = statusLine{sev: sevErr, text: "Last backup 85 days ago (2026-09-15 11:10), to TM; 2 destinations"}
	macOSWarn  = statusLine{sev: sevWarn, text: "2 macOS updates for macOS 15: macOS Sequoia 15.8.3, Safari 27.2", fix: fixUpdates}
	formulae   = statusLine{sev: sevWarn, text: "27 Homebrew formulae outdated: gh, go", fix: fixUpdateFormulae}
	casks      = statusLine{sev: sevWarn, text: "6 Homebrew casks outdated: discord", fix: fixUpdateCasks}
	staleBrew  = statusLine{sev: sevWarn, text: "Homebrew last checked for new versions 9 days ago: the list above can miss an update", fix: fixUpdate}
	infoLine   = statusLine{sev: sevInfo, text: "App preferences: last change recorded 67 days ago"}
	behindLine = statusLine{sev: sevWarn, text: "~/MiMac is 3 commits behind origin/main", fix: fixPull}
)

// Errors, then warnings, and never the outdated formulae and casks, which
// warn nearly every day; information and OK lines are not problems either.
func TestProblemsLeaveOutOutdatedPackages(t *testing.T) {
	groups := []group{
		{"Upkeep", sevWarn, []statusLine{formulae, casks, staleBrew, macOSWarn, infoLine}, ""},
		{"Time Machine Backups", sevErr, []statusLine{tmError, sl(sevInfo, "  the last attempt did not complete")}, ""},
	}
	var got []string
	for _, p := range problems(groups) {
		got = append(got, p.sev.icon()+" "+p.panel+": "+p.text)
	}
	want := []string{
		"✗ Time Machine Backups: " + tmError.text,
		"⚠ Upkeep: " + staleBrew.text,
		"⚠ Upkeep: " + macOSWarn.text,
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("problems:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if len(problems(panels(formulae, casks, infoLine))) != 0 {
		t.Errorf("outdated packages and information alone should be no problem")
	}
}

// The dialog names the counts and each problem, errors first, and waits
// dialogTimeout for an answer.
func TestNotifyDialogText(t *testing.T) {
	at := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	s := stubNotify(t, &at)
	log := s.run(t, panels(macOSWarn, tmError))
	if len(s.dialogs) != 1 {
		t.Fatalf("the first run with problems should ask once, got %d", len(s.dialogs))
	}
	d := s.dialogs[0]
	want := "The dashboard shows 1 error and 1 warning:\n\n✗ " + tmError.text + "\n⚠ " + macOSWarn.text +
		"\n\nOpen status to see the fix for each."
	if d.title != "MiMac" || d.text != want || d.timeout != dialogTimeout {
		t.Errorf("dialog:\n%+v\nwant text:\n%s", d, want)
	}
	if !strings.Contains(log, "asked (The dashboard shows 1 error and 1 warning:), answered Later") {
		t.Errorf("the log should say what was asked and the answer: %q", log)
	}

	// Past notifyShown problems the dialog says how many more.
	var many []statusLine
	for i := 0; i < notifyShown+2; i++ {
		many = append(many, statusLine{sev: sevWarn, text: "problem " + string(rune('a'+i))})
	}
	s.run(t, panels(many...))
	if text := s.dialogs[1].text; !strings.Contains(text, "⚠ problem f\nand 2 more\n") || strings.Contains(text, "problem g") {
		t.Errorf("the dialog should name %d problems and count the rest:\n%s", notifyShown, text)
	}
}

// "Open status" opens the dashboard; "Later" opens nothing. Either answer is
// recorded, so the same problems wait a week.
func TestNotifyOpenStatus(t *testing.T) {
	at := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	s := stubNotify(t, &at)
	s.answer = answerOpen
	log := s.run(t, panels(tmError))
	if len(s.opened) != 1 || s.opened[0] != "/home/bin/status" || !strings.Contains(log, "answered Open status") {
		t.Errorf("Open status should open the dashboard once: opened %q, log %q", s.opened, log)
	}
	at = at.Add(time.Hour)
	s.run(t, panels(tmError))
	if len(s.dialogs) != 1 {
		t.Errorf("an answered dialog should not be asked again within the week, got %d", len(s.dialogs))
	}

	s2 := stubNotify(t, &at)
	s2.run(t, panels(tmError))
	if len(s2.opened) != 0 {
		t.Errorf("Later should open nothing: %q", s2.opened)
	}
}

func TestNotifyAsksOnceAWeekForTheSameProblems(t *testing.T) {
	at := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	s := stubNotify(t, &at)
	s.run(t, panels(tmError, macOSWarn))

	// The next day the backup is a day older: the same problem, not asked.
	at = at.Add(24 * time.Hour)
	day2 := strings.Replace(tmError.text, "85 days", "86 days", 1)
	log := s.run(t, panels(statusLine{sev: sevErr, text: day2}, macOSWarn))
	if len(s.dialogs) != 1 {
		t.Errorf("the same problems a day later should not be asked again, got %d dialogs", len(s.dialogs))
	}
	if !strings.Contains(log, "2 problems, answered 24 hours ago: not asked again") {
		t.Errorf("the log should say why nothing was asked: %q", log)
	}

	// A week after the answer, the same problems are asked about again.
	at = time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	s.run(t, panels(tmError, macOSWarn))
	if len(s.dialogs) != 2 {
		t.Errorf("the same problems a week later should be asked again, got %d dialogs", len(s.dialogs))
	}
}

func TestNotifyAsksANewProblemAtOnce(t *testing.T) {
	at := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	s := stubNotify(t, &at)
	s.run(t, panels(macOSWarn))
	at = at.Add(time.Hour)
	s.run(t, panels(macOSWarn, behindLine))
	if len(s.dialogs) != 2 || !strings.HasPrefix(s.dialogs[1].text, "The dashboard shows 2 warnings:") {
		t.Errorf("a new problem should be asked about at once, with the set it joins:\n%+v", s.dialogs)
	}
}

// A dialog nobody answers closes itself and records nothing, so the next
// day's run asks again.
func TestNotifyNoAnswerAsksAgain(t *testing.T) {
	at := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	s := stubNotify(t, &at)
	s.answer = answerNone
	log := s.run(t, panels(tmError))
	if !strings.Contains(log, "no answer: asking again tomorrow") || len(s.opened) != 0 {
		t.Errorf("an unanswered dialog should open nothing and say so: %q", log)
	}
	if _, err := os.Stat(s.state); !os.IsNotExist(err) {
		t.Errorf("an unanswered dialog should record nothing, stat: %v", err)
	}
	at = at.Add(24 * time.Hour)
	s.run(t, panels(tmError))
	if len(s.dialogs) != 2 {
		t.Errorf("the next run should ask again, got %d dialogs", len(s.dialogs))
	}
}

// All clear forgets the last answer, so a problem that comes back is asked
// about the day it returns, not a week after it was first asked.
func TestNotifyAllClearForgetsTheLastAnswer(t *testing.T) {
	at := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	s := stubNotify(t, &at)
	s.run(t, panels(tmError))
	at = at.Add(24 * time.Hour)
	log := s.run(t, panels(formulae, infoLine))
	if _, err := os.Stat(s.state); !os.IsNotExist(err) {
		t.Errorf("all clear should remove the state file, stat: %v", err)
	}
	if !strings.Contains(log, "all clear: nothing to ask") || len(s.dialogs) != 1 {
		t.Errorf("outdated packages alone should ask nothing: %q, %d dialogs", log, len(s.dialogs))
	}
	at = at.Add(24 * time.Hour)
	s.run(t, panels(tmError))
	if len(s.dialogs) != 2 {
		t.Errorf("a problem back after all clear should be asked about at once, got %d dialogs", len(s.dialogs))
	}
}

// A dialog that fails is the error and records nothing.
func TestNotifyFailedDialog(t *testing.T) {
	at := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	s := stubNotify(t, &at)
	askDialog = func(string, string, time.Duration) (dialogAnswer, error) {
		return answerNone, errors.New("osascript: No user interaction allowed. (-1713)")
	}
	err := runNotify(&bytes.Buffer{}, panels(tmError), s.state, "/home/bin/status")
	if err == nil || !strings.Contains(err.Error(), "-1713") {
		t.Errorf("a failed dialog should be the error: %v", err)
	}
	if _, err := os.Stat(s.state); !os.IsNotExist(err) {
		t.Errorf("a failed dialog should record nothing, stat: %v", err)
	}
}
