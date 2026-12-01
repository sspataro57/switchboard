// Package swbpush decides when to nudge a local Claude Code session that its
// swb queue has something new (swb-push, 2026-09-24).
//
// Salvador: "just new stuff on the q, claude would figure out" and "if the
// session is idle can start working if not queue behind current work". So a
// nudge carries no details, only which queue changed; the session reads the
// queue and starts. An idle session gets it typed into its input box. Since
// swb 4639 (Salvador, 2026-11-23: "make it send the messages no matter if the
// console is bussy. It would just queue and pickup at the end") a busy one is
// typed into too, when its input box is on screen and empty: Claude Code
// queues the line behind the running turn. A busy session whose box holds his
// own text, or shows a dialog, gets it from ~/.claude/swb-hook.py when its
// current turn ends instead.
//
// Everything here is pure, a function of values the command reads (the hook's
// session files, tmux captures, one read-only SELECT). cmd/swb-push does the I/O.
package swbpush

import (
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
)

// Config is ~/.claude/swb/push.json.
type Config struct {
	PollS    int                 `json:"poll_s"`
	MinIdleS int                 `json:"min_idle_s"`
	Windows  map[string][]string `json:"windows"` // tmux window name -> project slugs
	// MailEveryS batches the "no console" email (swb #610): at most one per
	// this many seconds, listing every unattended task since the last one.
	MailEveryS int `json:"mail_every_s"`
	// NotifySkip lists projects whose unattended tasks never email.
	NotifySkip []string `json:"notify_skip"`
	// Only, when set, limits this watcher to these projects: no nudge and no
	// "no console" mail for any other. A second machine runs a watcher for the
	// projects whose consoles live there (lenovo: hda).
	Only []string `json:"only"`
	// Skip removes projects from this watcher entirely: no nudge, no mail. The
	// workstation skips what another machine's watcher owns (hda, on lenovo).
	Skip []string `json:"skip"`
}

// Watches reports whether this watcher handles slug at all (Only, then Skip).
func (c Config) Watches(slug string) bool {
	if len(c.Only) > 0 && !slices.Contains(c.Only, slug) {
		return false
	}
	return !slices.Contains(c.Skip, slug)
}

// Filter drops the projects and tasks this watcher does not handle, before
// Plan and Unattended see them.
func (c Config) Filter(projects []string, tasks []Task) ([]string, []Task) {
	if len(c.Only) == 0 && len(c.Skip) == 0 {
		return projects, tasks
	}
	var ps []string
	for _, p := range projects {
		if c.Watches(p) {
			ps = append(ps, p)
		}
	}
	var ts []Task
	for _, t := range tasks {
		if c.Watches(t.Slug) {
			ts = append(ts, t)
		}
	}
	return ps, ts
}

// Defaults fills unset fields.
func (c Config) Defaults() Config {
	if c.PollS <= 0 {
		c.PollS = 30
	}
	if c.MinIdleS <= 0 {
		c.MinIdleS = 20
	}
	if c.MailEveryS <= 0 {
		c.MailEveryS = 600
	}
	return c
}

// Session is one live Claude session: what ~/.claude/swb-hook.py recorded,
// joined to what tmux says about its pane right now.
type Session struct {
	SID        string
	Pane       string    // hook: $TMUX_PANE
	Window     string    // hook: the session name it computed (tmux window name)
	Turn       string    // hook: busy | idle | prompt | gone
	TurnAt     time.Time // hook: when Turn last changed
	LiveWindow string    // tmux, now
	LiveCmd    string    // tmux pane_current_command, now
	// Projects is what the session's repo declares in .claude/swb-project
	// (the hook reads it), so a renamed window keeps its queues (swb 758).
	Projects []string
	// Own is every task this session created, logged to or signalled (the hook
	// records them from its ops tool calls). Never news to it (swb 2644: the eks
	// console was nudged about #2643, which it made itself and left waiting on
	// Salvador without a light).
	Own map[int64]bool
}

// QueuesOf is the project slugs a session watches: its repo's declaration
// when it has one, else push.json's mapping for its window. A window mapped in
// push.json whose session declares nothing keeps working unchanged.
func (c Config) QueuesOf(s Session) []string {
	if len(s.Projects) > 0 {
		return s.Projects
	}
	return c.Windows[s.LiveWindow]
}

// Task is one in-play task of a mapped project. At is the newest of
// created_at, activity_at and surfaced_at; Session is working_session while
// working_state is set, else "".
type Task struct {
	ID      int64
	Slug    string
	Session string
	At      time.Time
	Title   string // for the "no console" email only; a nudge never carries it
	// ByConsole: an interactive Claude session created it (its create_task
	// audit row's actor is mcp:manual:*). That session is on it, so it never
	// emails "no console" (swb 767: #764, keto-track's own task, mailed). It
	// still nudges the console that watches its project.
	ByConsole bool
	// InboundAt is the newest instant an inbound message (an email, a Jira or
	// Slack comment) moved the task: activity_at or surfaced_at when a message
	// set it, else zero. A session's own task is silent on everything it did
	// itself, but a message that arrived after the session last saw the task is
	// news to it too (swb 5317: Walter's reply revived #4689, which the
	// hda-plan console had closed, and the console was never told).
	InboundAt time.Time
}

// Seen is the watcher's memory, per (window, project): the At it last settled
// for each task. Per task rather than one high-water mark, so a transaction
// that commits late (its now() older than a task already seen) still counts.
type Seen map[string]map[int64]time.Time

// Nudge is one line for a session, and what it settles once delivered.
//
// It is typed into the input box (Typed) when the box was on screen and empty:
// an IDLE session, or since swb 4639 a BUSY one, where Claude Code queues the
// submitted line behind the running turn. A keystroke could still land on a
// permission dialog or a menu that opens mid-turn, so cmd/swb-push re-reads the
// screen just before typing (TypeStep). A busy session whose box is not free
// gets the nudge in a file that ~/.claude/swb-hook.py hands to Claude when the
// turn ends (a Stop-hook continuation).
type Nudge struct {
	SID, Pane, Window, Text string
	Typed                   bool
	Busy                    bool // the session was mid-turn when planned
	Settle                  Seen
}

// TypeAction is what cmd/swb-push does with a Typed nudge right before typing.
type TypeAction int

const (
	TypeIt   TypeAction = iota // the box is still empty: type it (merged with any waiting hook file)
	ToHook                     // busy: add it to the hook file instead
	TryLater                   // idle and the box is no longer free: next pass, nothing settled
)

// TypeStep re-decides a Typed nudge on a screen read just before the keystrokes
// (swb 4639 review). boxEmpty is that fresh read; hookWaiting says an
// undelivered nudge file exists for the session.
//
// A BUSY session with a waiting file gets the file (merged), so it never hears
// the same change twice (a typed line queued AND a Stop continuation at one
// turn end). An IDLE session is typed into even with a file waiting: only the
// Stop hook reads that file, a turn ended by Esc never runs Stop, so the file
// can outlive the turn, and an idle session has no turn end coming. The caller
// merges the file's queues into the typed line and deletes it once Enter lands.
func TypeStep(busy, boxEmpty, hookWaiting bool) TypeAction {
	switch {
	case busy && hookWaiting:
		return ToHook
	case boxEmpty:
		return TypeIt
	case busy:
		return ToHook
	default:
		return TryLater
	}
}

// PendingAction is what to do with a typed-but-unsubmitted nudge on a later pass.
type PendingAction int

const (
	PendingWait   PendingAction = iota // no box (a dialog), or a prompt/gone session
	PendingSubmit                      // the box holds exactly the line: press Enter
	PendingSeen                        // the box is empty: he submitted or cleared it
	PendingDrop                        // the box holds other text: forget the nudge
)

// PendingStep decides a pending nudge from the session's turn and the screen:
// box (the input box is on screen), holds (it holds exactly the nudge line) and
// text (what it holds). Enter goes to an idle or, since swb 4639, a busy
// session; never to one on a prompt.
func PendingStep(turn string, box, holds bool, text string) PendingAction {
	switch {
	case !box || (turn != "idle" && turn != "busy"):
		return PendingWait
	case holds:
		return PendingSubmit
	case text == "":
		return PendingSeen
	default:
		return PendingDrop
	}
}

// Key is Seen's key: one per (window, project).
func Key(window, slug string) string { return window + "|" + slug }

// Text is the nudge. No details by design.
func Text(slugs []string) string {
	return fmt.Sprintf("swb: new in the %s queue — check it and start on what's yours", strings.Join(slugs, ", "))
}

// Apply settles s into seen.
func (seen Seen) Apply(s Seen) {
	for k, m := range s {
		if seen[k] == nil {
			seen[k] = map[int64]time.Time{}
		}
		for id, at := range m {
			seen[k][id] = at
		}
	}
}

// Plan decides this pass's nudges and updates seen for everything that needs
// no nudge: a queue seen for the first time (only what arrives after counts),
// the session's own tasks (lit by it, or in Own: so releasing one later is not
// news; an inbound message on one since it was last seen still is), and tasks that
// left play (pruned). What a nudge would settle is returned in Nudge.Settle;
// the caller applies it only after the nudge was submitted, so a missed chance
// is retried next pass.
//
// A session is nudged only when all of these hold:
//   - it watches a queue (QueuesOf: its repo's declaration, else its window's
//     push.json mapping), the hook's name for it is still the pane's window
//     name, and it is the window's ONLY live session (two Claude panes in one
//     window would both be told to start on the same work);
//   - the pane runs claude;
//   - it is busy, or idle for at least MinIdleS (a moment for him to start
//     typing after a turn ends); never on a permission prompt.
//
// It is typed (Typed) when composerEmpty(pane): the input box on screen and
// empty. An idle session without that waits for a later pass; a busy one gets
// the hook nudge instead (swb 4639: busy is typed into, Claude Code queues it).
func Plan(cfg Config, sessions []Session, tasks []Task, seen Seen, now time.Time,
	composerEmpty func(pane string) bool) []Nudge {
	cfg = cfg.Defaults()
	perWindow := map[string]int{}
	for _, s := range sessions {
		if s.LiveCmd == "claude" { // a dead session's leftover file must not freeze the window
			perWindow[s.LiveWindow]++
		}
	}
	var out []Nudge
	for _, s := range sessions {
		slugs := cfg.QueuesOf(s)
		if len(slugs) == 0 || s.Window != s.LiveWindow || perWindow[s.LiveWindow] != 1 {
			continue
		}
		var changed []string
		settle := Seen{}
		for _, slug := range slugs {
			key := Key(s.LiveWindow, slug)
			first := seen[key] == nil
			if first {
				seen[key] = map[int64]time.Time{}
			}
			live := map[int64]bool{}
			for _, t := range tasks {
				if t.Slug != slug {
					continue
				}
				live[t.ID] = true
				prev, known := seen[key][t.ID]
				switch {
				case (t.Session == s.LiveWindow || s.Own[t.ID]) && !(known && t.InboundAt.After(prev)):
					// its own work, unless a message came in since it last saw it
					seen[key][t.ID] = t.At
				case first && !awaitingMail(seen, t):
					seen[key][t.ID] = t.At
				case now.Sub(t.At) < Grace:
					// Too fresh to judge: decided next pass, recorded nowhere.
				case !known || t.At.After(prev):
					if settle[key] == nil {
						settle[key] = map[int64]time.Time{}
					}
					settle[key][t.ID] = t.At
				}
			}
			for id := range seen[key] {
				if !live[id] {
					delete(seen[key], id)
				}
			}
			if len(settle[key]) > 0 {
				changed = append(changed, slug)
			}
		}
		if len(changed) == 0 || s.LiveCmd != "claude" {
			continue
		}
		typed := false
		switch s.Turn {
		case "busy":
			typed = composerEmpty(s.Pane) // else the hook delivers it at turn end
		case "idle":
			if now.Sub(s.TurnAt) < time.Duration(cfg.MinIdleS)*time.Second || !composerEmpty(s.Pane) {
				continue
			}
			typed = true
		default: // prompt, gone, unknown
			continue
		}
		sort.Strings(changed)
		out = append(out, Nudge{SID: s.SID, Pane: s.Pane, Window: s.LiveWindow, Text: Text(changed), Typed: typed,
			Busy: s.Turn == "busy", Settle: settle})
	}
	return out
}

var (
	ansi    = regexp.MustCompile(`\x1b\[[0-9;?]*[A-Za-z]`)
	dimSpan = regexp.MustCompile(`\x1b\[2m.*?(\x1b\[0m|\x1b\[22m|$)`)
	// prompt is Claude's input-box marker: U+276F then a NO-BREAK SPACE, built
	// from their values (an NBSP pasted into source is invisible).
	prompt = string(rune(0x276F)) + string(rune(0x00A0))
)

func isRule(line string) bool {
	p := strings.TrimSpace(ansi.ReplaceAllString(line, ""))
	return p != "" && strings.Trim(p, "─") == ""
}

// Composer reads `tmux capture-pane -e -p` output and returns the text in
// Claude's input box, and whether the box is on screen. The box is the lines
// between two rules of "─", the first starting with the prompt marker. Dim
// spans are Claude's suggestion placeholder, not his typing, and are dropped.
// No box (a permission dialog, a menu, not Claude) is ok=false.
func Composer(capture string) (text string, ok bool) {
	lines := strings.Split(strings.TrimRight(capture, "\n"), "\n")
	if len(lines) > 40 {
		lines = lines[len(lines)-40:]
	}
	for b := len(lines) - 1; b > 1; b-- {
		if !isRule(lines[b]) {
			continue
		}
		for a := b - 2; a >= 0; a-- {
			if !isRule(lines[a]) {
				continue
			}
			if !strings.Contains(lines[a+1], prompt) {
				break
			}
			var parts []string
			for i := a + 1; i < b; i++ {
				l := lines[i]
				if i == a+1 {
					l = strings.SplitN(l, prompt, 2)[1]
				}
				parts = append(parts, ansi.ReplaceAllString(dimSpan.ReplaceAllString(l, ""), ""))
			}
			return strings.TrimSpace(strings.Join(parts, "\n")), true
		}
		return "", false // the bottom-most rule has no box above it
	}
	return "", false
}

// ComposerEmpty: the input box is on screen with nothing typed in it.
func ComposerEmpty(capture string) bool {
	text, ok := Composer(capture)
	return ok && text == ""
}

// ComposerHolds: the input box is on screen and holds exactly text (Claude
// wraps long input, so whitespace is not compared). The watcher presses Enter
// only when this is true, so an Enter never lands on a dialog that opened, or
// a draft he started, between typing the nudge and submitting it.
func ComposerHolds(capture, text string) bool {
	got, ok := Composer(capture)
	return ok && squash(got) == squash(text)
}

func squash(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, s)
}

// UnattendedWindow is Seen's pseudo-window for tasks no console watches.
const UnattendedWindow = "_no_console"

// Grace is how old a task (its At) must be before it nudges or mails. A
// session creates its own task and signals it a second later; a pass landing
// in between saw the session's own work as new (swb 758, 11:53:35: #758
// nudged the session that had just created it).
const Grace = 15 * time.Second

// awaitingMail: the no-console memory holds t as NOT yet settled (Unattended
// returned it, and the batched mail has not gone out). A first sight of a
// (window, slug) key must not swallow it: Unattended settles a watched slug
// silently in the same pass, so t would be neither nudged nor mailed (swb 758
// review). A slug the no-console memory has never seen is not awaiting.
func awaitingMail(seen Seen, t Task) bool {
	m := seen[Key(UnattendedWindow, t.Slug)]
	if m == nil {
		return false
	}
	at, ok := m[t.ID]
	return !ok || t.At.After(at)
}

// Unattended is swb #610's second half (Salvador: "the watcher should notify me
// a task landed and there is no console for it"): the tasks that are new since
// last settled, in projects with NO live Claude session in a window mapped to
// them, minus NotifySkip. Same memory rules as Plan: a project seen for the
// first time counts only what arrives after, out-of-play tasks are pruned, and
// the caller applies the returned Seen only after the email went out.
//
// projects is every project slug: a project with no task in play yet is still
// "seen", so its FIRST task emails (town-ai's case) instead of passing as a
// first sight.
func Unattended(cfg Config, sessions []Session, projects []string, tasks []Task, seen Seen, now time.Time) ([]Task, Seen) {
	cfg = cfg.Defaults()
	// Watched means Plan can nudge it: the window's ONLY live Claude session
	// (Plan skips a window with two), under its own name.
	perWindow := map[string]int{}
	for _, s := range sessions {
		if s.LiveCmd == "claude" {
			perWindow[s.LiveWindow]++
		}
	}
	watched := map[string]bool{}
	for _, s := range sessions {
		if s.LiveCmd != "claude" || s.Window != s.LiveWindow || perWindow[s.LiveWindow] != 1 {
			continue
		}
		for _, slug := range cfg.QueuesOf(s) {
			watched[slug] = true
		}
	}
	skip := map[string]bool{}
	for _, slug := range cfg.NotifySkip {
		skip[slug] = true
	}
	bySlug := map[string][]Task{}
	for _, slug := range projects {
		bySlug[slug] = nil
	}
	for _, t := range tasks {
		bySlug[t.Slug] = append(bySlug[t.Slug], t)
	}
	var out []Task
	settle := Seen{}
	for slug, ts := range bySlug {
		key := Key(UnattendedWindow, slug)
		first := seen[key] == nil
		if first {
			seen[key] = map[int64]time.Time{}
		}
		live := map[int64]bool{}
		for _, t := range ts {
			live[t.ID] = true
			prev, known := seen[key][t.ID]
			switch {
			case first || skip[slug] || t.ByConsole:
				seen[key][t.ID] = t.At
			case now.Sub(t.At) < Grace:
				// Too fresh: Plan defers it too, so recording it as watched here
				// would lose it if the console is gone next pass. Decided then.
			case watched[slug]:
				// a console has it (its nudge is the notice)
				seen[key][t.ID] = t.At
			case !known || t.At.After(prev):
				if settle[key] == nil {
					settle[key] = map[int64]time.Time{}
				}
				settle[key][t.ID] = t.At
				out = append(out, t)
			}
		}
		for id := range seen[key] {
			if !live[id] {
				delete(seen[key], id)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Slug != out[j].Slug {
			return out[i].Slug < out[j].Slug
		}
		return out[i].ID < out[j].ID
	})
	return out, settle
}

// Mail is the "no console" email: subject and body.
func Mail(tasks []Task) (subject, body string) {
	subject = fmt.Sprintf("swb: %d new task(s) with no console", len(tasks))
	var b strings.Builder
	b.WriteString("New in swb, and no Claude session is watching these projects:\n\n")
	for _, t := range tasks {
		fmt.Fprintf(&b, "  #%d  %-14s %s\n", t.ID, t.Slug, t.Title)
	}
	b.WriteString("\nOpen a session for it. A session watches the projects its repo names in .claude/swb-project,\n" +
		"else those ~/.claude/swb/push.json maps to its tmux window.\n")
	return subject, b.String()
}
