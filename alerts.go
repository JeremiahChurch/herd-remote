package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Push alerts: tell the phone, through a Home Assistant webhook, when an agent needs
// you (turns blocked) or finishes a turn (leaves working for idle or done).
//
// herdr-core is followed live through `hc events`; herdr classic has no event stream,
// so its sessions are read from the same 5-second listing the name sync uses. Both feed
// one alertTracker, which keeps every session's last status and decides what to send:
//
//   - needs you: the status turns blocked (or error) and stays that way for
//     blockedDelay, so a prompt someone answers at the desk at once sends nothing.
//   - finished: the status leaves working for idle or done and stays out of working for
//     finishedDelay, so a pause between tool calls is not a finish. One per turn: it
//     needs a fresh working spell before the next finished alert.
//
// Sessions open when the server starts are taken as they are, so a restart sends
// nothing. The webhook URL is read from a 0600 file at send time and never logged; with
// no file, alerts are off and the app still runs.

const (
	blockedDelay  = 3 * time.Second
	finishedDelay = 8 * time.Second
	alertBurstMax = 20 // alerts per minute; more means something is wrong, so drop them
)

// alertsEnvOff is HERD_REMOTE_ALERTS=0: no watchers run at all.
func alertsEnvOff() bool { return os.Getenv("HERD_REMOTE_ALERTS") == "0" }

func alertsOffPath() string { return filepath.Join(configDir(), "alerts_off") }

// alertsEnabled is the phone's toggle: alerts are on unless alerts_off exists.
func alertsEnabled() bool {
	if alertsEnvOff() {
		return false
	}
	_, err := os.Stat(alertsOffPath())
	return err != nil
}

func setAlertsEnabled(on bool) error {
	if on {
		if err := os.Remove(alertsOffPath()); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	if err := os.MkdirAll(configDir(), 0o700); err != nil {
		return err
	}
	return os.WriteFile(alertsOffPath(), []byte("alerts are off; delete this file or use the phone's bell to turn them on\n"), 0o600)
}

// webhookPath is the file holding the Home Assistant webhook URL.
func webhookPath() string {
	if p := os.Getenv("HERD_REMOTE_WEBHOOK_FILE"); p != "" {
		return p
	}
	return filepath.Join(configDir(), "ha_webhook_url")
}

// webhookURL reads the URL, or "" when there is no usable one.
func webhookURL() string {
	b, err := os.ReadFile(webhookPath())
	if err != nil {
		return ""
	}
	u := strings.TrimSpace(string(b))
	if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		return ""
	}
	return u
}

// publicURL is where the phone reaches this server; alert links start with it.
func publicURL() string {
	if u := strings.TrimRight(os.Getenv("HERD_REMOTE_PUBLIC_URL"), "/"); u != "" {
		return u
	}
	return "http://10.10.69.99:8787"
}

// alertSkip matches sessions that never alert: herd-remote's own throwaway test
// sessions are named hrtest-*. HERD_REMOTE_ALERT_SKIP replaces the pattern.
var alertSkip = func() *regexp.Regexp {
	if p := os.Getenv("HERD_REMOTE_ALERT_SKIP"); p != "" {
		if re, err := regexp.Compile(p); err == nil {
			return re
		}
		log.Printf("alerts: HERD_REMOTE_ALERT_SKIP is not a valid pattern; using the default")
	}
	return regexp.MustCompile(`(?i)^hrtest`)
}()

func skipAlerts(s Session) bool {
	for _, n := range []string{s.Label, s.Name, s.Title} {
		if n != "" && alertSkip.MatchString(n) {
			return true
		}
	}
	return false
}

// --- tracker ---

type alertKind string

const (
	kindNeedsYou alertKind = "needs you"
	kindFinished alertKind = "finished"
)

// pendingAlert is a session whose status has changed and is waiting out its delay.
type pendingAlert struct {
	Kind    alertKind
	Session Session
}

type trackedSession struct {
	s          Session
	status     string
	sawWorking bool // a working spell since the last finished alert: a finish may alert
	pending    alertKind
	since      time.Time
	seq        int64     // herdr classic's state_change_seq when last seen
	turnStart  time.Time // when the current turn was first seen (working, or a missed turn's done)
}

// quietTurns holds sessions whose next turn is the phone's own doing (a rename typed the
// agent's rename command, which runs as a short turn): key -> when it was typed.
var quietTurns = struct {
	sync.Mutex
	m map[string]time.Time
}{m: map[string]time.Time{}}

const quietTurnFor = 30 * time.Second

// quietNextFinish swallows the finished alert of a turn the phone is about to start
// itself. Call it before typing the command; a finish whose turn began earlier still
// alerts.
func quietNextFinish(s Session) { quietNextFinishAt(s, time.Now()) }

func quietNextFinishAt(s Session, at time.Time) {
	quietTurns.Lock()
	for k, t := range quietTurns.m {
		if at.Sub(t) > quietTurnFor+finishedDelay {
			delete(quietTurns.m, k)
		}
	}
	quietTurns.m[alertKey(s)] = at
	quietTurns.Unlock()
}

// unquiet drops a quiet marker whose command was never sent.
func unquiet(s Session) {
	quietTurns.Lock()
	delete(quietTurns.m, alertKey(s))
	quietTurns.Unlock()
}

// takeQuiet reports whether a finished turn that began at turnStart is one the phone
// started, and uses the marker up. A turn that began before the command keeps its alert
// and leaves the marker for the rename's own turn.
func takeQuiet(key string, turnStart, now time.Time) bool {
	quietTurns.Lock()
	defer quietTurns.Unlock()
	at, ok := quietTurns.m[key]
	if !ok {
		return false
	}
	if now.Sub(at) > quietTurnFor+finishedDelay {
		delete(quietTurns.m, key)
		return false
	}
	if turnStart.Before(at) {
		return false
	}
	delete(quietTurns.m, key)
	return true
}

// alertTracker decides which status changes become alerts. Safe for concurrent use.
type alertTracker struct {
	mu       sync.Mutex
	sessions map[string]*trackedSession // alertKey
	primed   map[string]bool            // scopes (backend + machine) whose first listing is in
}

func newAlertTracker() *alertTracker {
	return &alertTracker{sessions: map[string]*trackedSession{}, primed: map[string]bool{}}
}

func alertKey(s Session) string   { return s.Backend + "|" + s.Machine + "|" + s.PaneID }
func alertScope(s Session) string { return s.Backend + "|" + s.Machine }

func needsYou(status string) bool { return status == "blocked" || status == "error" }
func stopped(status string) bool  { return status == "idle" || status == "done" }

// observe records a session's current status at time now.
func (t *alertTracker) observe(s Session, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.observeLocked(s, now)
}

func (t *alertTracker) observeLocked(s Session, now time.Time) {
	key := alertKey(s)
	ts := t.sessions[key]
	if ts == nil {
		ts = &trackedSession{}
		t.sessions[key] = ts
		if !t.primed[alertScope(s)] {
			// Open when watching began: take it as it is. A turn already running still
			// gets its finished alert.
			ts.s, ts.status, ts.sawWorking, ts.seq = s, s.Status, s.Status == "working", s.StateSeq
			ts.turnStart = now
			return
		}
	}
	prev, prevSeq := ts.status, ts.seq
	ts.s, ts.status, ts.seq = s, s.Status, s.StateSeq
	if s.Status == prev {
		// herdr classic is polled, so a short turn can start and end between two
		// listings. Its "done" means a finished turn nobody has looked at, so done again
		// with a newer state_change_seq is another finished turn.
		if s.Backend == "herdr" && s.Status == "done" && prevSeq != 0 && s.StateSeq != prevSeq && ts.pending == "" {
			ts.pending, ts.since, ts.turnStart = kindFinished, now, now
		}
		return
	}
	switch {
	case s.Status == "working":
		ts.sawWorking, ts.pending, ts.turnStart = true, "", now
	case needsYou(s.Status):
		ts.pending, ts.since = kindNeedsYou, now
	case stopped(s.Status):
		// done then idle is one finish: keep the pending one and its start time.
		if ts.pending == kindFinished {
			return
		}
		ts.pending = ""
		// On herdr classic a turn short enough to fall between two listings shows up
		// only as the arrival of "done" (finished, not yet looked at).
		missedTurn := s.Backend == "herdr" && s.Status == "done" && prev != "done"
		if missedTurn && !ts.sawWorking {
			ts.turnStart = now
		}
		if ts.sawWorking || missedTurn {
			ts.pending, ts.since = kindFinished, now
		}
	default:
		ts.pending = ""
	}
}

// observeListing records a full listing of one backend. answered holds the machines that
// listed (""= this box); sessions gone from an answered machine are forgotten, and each
// answered machine counts as primed from then on.
func (t *alertTracker) observeListing(backend string, sessions []Session, answered map[string]bool, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	seen := map[string]bool{}
	for _, s := range sessions {
		seen[alertKey(s)] = true
		t.observeLocked(s, now)
	}
	for key, ts := range t.sessions {
		if ts.s.Backend == backend && answered[ts.s.Machine] && !seen[key] {
			delete(t.sessions, key)
		}
	}
	for m := range answered {
		t.primed[backend+"|"+m] = true
	}
}

// forget drops a session (it finished or was removed).
func (t *alertTracker) forget(s Session) {
	t.mu.Lock()
	delete(t.sessions, alertKey(s))
	t.mu.Unlock()
	unquiet(s)
}

// prime marks a scope as listed, so sessions that appear in it later are new ones.
func (t *alertTracker) prime(scope string) {
	t.mu.Lock()
	t.primed[scope] = true
	t.mu.Unlock()
}

// due returns the alerts whose delay has passed with the status unchanged, and clears
// them. Skipped sessions are cleared without an alert.
func (t *alertTracker) due(now time.Time) []pendingAlert {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []pendingAlert
	for _, ts := range t.sessions {
		if ts.pending == "" {
			continue
		}
		delay := blockedDelay
		if ts.pending == kindFinished {
			delay = finishedDelay
		}
		if now.Sub(ts.since) < delay {
			continue
		}
		kind := ts.pending
		ts.pending = ""
		if kind == kindFinished {
			ts.sawWorking = false
			if takeQuiet(alertKey(ts.s), ts.turnStart, now) {
				continue
			}
		}
		if !skipAlerts(ts.s) {
			out = append(out, pendingAlert{Kind: kind, Session: ts.s})
		}
	}
	return out
}

// --- sending ---

type alertPayload struct {
	Title   string `json:"title"`
	Message string `json:"message"`
	URL     string `json:"url"`
	Tag     string `json:"tag"`
}

var reTagStrip = regexp.MustCompile(`[^A-Za-z0-9_-]+`)

// alertTag identifies the session for Home Assistant (a newer alert for the same
// session replaces the older one on the phone). A local hc terminal reads herd-hc-t7.
// Anywhere else the readable part loses characters (machine names, the ':' in a herdr
// pane id), so a short hash of the full key keeps two sessions from sharing a tag.
func alertTag(s Session) string {
	id := s.PaneID
	if s.Backend != "hc" && s.Machine != "" {
		m := s.Machine
		if len(m) > 8 {
			m = m[:8]
		}
		id = m + "-" + id
	}
	clean := strings.Trim(reTagStrip.ReplaceAllString(id, "-"), "-")
	if clean != id {
		h := fnv.New32a()
		h.Write([]byte(alertKey(s)))
		clean += fmt.Sprintf("-%08x", h.Sum32())
	}
	return "herd-" + s.Backend + "-" + clean
}

// sessionLink is the phone URL that opens this session's detail view.
func sessionLink(s Session) string {
	q := url.Values{}
	q.Set("b", s.Backend)
	q.Set("id", s.PaneID)
	if s.Backend != "hc" {
		if s.Machine != "" {
			q.Set("m", s.Machine)
		}
		if s.WorkspaceID != "" && s.WorkspaceID != s.PaneID {
			q.Set("w", s.WorkspaceID) // rename and kill act on the workspace
		}
	}
	return publicURL() + "/?" + q.Encode()
}

var localHost = func() string {
	h, err := os.Hostname()
	if err != nil || h == "" {
		return "this PC"
	}
	return h
}()

func shortHome(p string) string {
	if home, err := os.UserHomeDir(); err == nil && home != "" && (p == home || strings.HasPrefix(p, home+"/")) {
		return "~" + strings.TrimPrefix(p, home)
	}
	return regexp.MustCompile(`^/home/[^/]+`).ReplaceAllString(p, "~")
}

// buildPayload makes the webhook body. screen is the session's screen text (may be "").
func buildPayload(a pendingAlert, screen string) alertPayload {
	s := a.Session
	name := s.Label
	if name == "" {
		name = s.Agent
	}
	machine := s.MachineLabel
	if machine == "" {
		machine = localHost
	}
	msg := machine + ", " + shortHome(s.Cwd)
	// An hc agent's own note on its status ("replied 'ok' as requested", "trust this
	// folder") says it best; otherwise the last lines of its screen.
	if s.StatusMsg != "" {
		msg += "\n" + s.StatusMsg
	} else if tail := lastLines(screen, 2); tail != "" {
		msg += "\n" + tail
	}
	return alertPayload{
		Title:   name + " " + string(a.Kind),
		Message: msg,
		URL:     sessionLink(s),
		Tag:     alertTag(s),
	}
}

var (
	reCSI      = regexp.MustCompile(`\x1b\[[0-9;?:]*[ -/]*[@-~]`)
	reOSC      = regexp.MustCompile(`\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)
	reEsc      = regexp.MustCompile(`\x1b[@-Z\\-_]`)
	reRuleLine = regexp.MustCompile(`^[\s─━═┄┅┈┉╌╍│┃╭╮╰╯┌┐└┘├┤▔▁\-_=]*$|[─━═]{8}`)
	// "✻ Worked for 23s · done 11:29 AM", "Worked for 7s • 11:29 AM", "Cooked for 1m 3s".
	reTimingLine = regexp.MustCompile(`^(?:\S\s+)?\w+ for (?:\d+h\s*)?(?:\d+m\s*)?\d+s\b`)
	rePromptLine = regexp.MustCompile(`^[›❯>]`)
)

func stripANSI(s string) string {
	s = reOSC.ReplaceAllString(s, "")
	s = reCSI.ReplaceAllString(s, "")
	s = reEsc.ReplaceAllString(s, "")
	return strings.NewReplacer("\r\n", "\n", "\r", "").Replace(s)
}

// lastLines picks the last n lines of what the agent said, from its screen: above the
// bottom-most prompt or menu line (the composer, or the highlighted choice of a
// question), skipping rules, blanks and "Worked for 12s" lines. Without a prompt line it
// takes the last n lines of text.
func lastLines(screen string, n int) string {
	lines := strings.Split(stripANSI(screen), "\n")
	end := len(lines)
	for i := len(lines) - 1; i >= 0; i-- {
		if rePromptLine.MatchString(strings.TrimSpace(lines[i])) {
			end = i
			break
		}
	}
	var picked []string
	for i := end - 1; i >= 0 && len(picked) < n; i-- {
		l := strings.TrimSpace(strings.ReplaceAll(lines[i], " ", " "))
		if l == "" || reRuleLine.MatchString(l) || reTimingLine.MatchString(l) {
			continue
		}
		if r := []rune(l); len(r) > 160 {
			l = string(r[:157]) + "..."
		}
		picked = append([]string{l}, picked...)
	}
	return strings.Join(picked, "\n")
}

// screenFor reads a session's screen for an alert message. Best effort.
func screenFor(s Session) string {
	var (
		text string
		err  error
	)
	if s.Backend == "hc" {
		text, err = HCRead(s.PaneID)
	} else {
		text, err = ReadPane(s.Machine, s.PaneID, 60)
	}
	if err != nil {
		return ""
	}
	return text
}

// alertHTTP never follows a redirect: a redirect would hand the webhook URL (and its
// secret id) to another host in a Referer header, or repost the alert there.
var alertHTTP = &http.Client{
	Timeout:       10 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// postAlert sends one payload. Errors never carry the URL: *url.Error is unwrapped.
func postAlert(target string, p alertPayload) error {
	var body bytes.Buffer
	enc := json.NewEncoder(&body)
	enc.SetEscapeHTML(false) // keep the link's & readable
	if err := enc.Encode(p); err != nil {
		return err
	}
	resp, err := alertHTTP.Post(target, "application/json", &body)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			return ue.Err
		}
		return errors.New("request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("webhook answered %d", resp.StatusCode)
	}
	return nil
}

// alertSender sends due alerts, one at a time, within the burst cap.
type alertSender struct {
	mu   sync.Mutex
	sent []time.Time
}

func (as *alertSender) send(a pendingAlert) {
	if !alertsEnabled() {
		return
	}
	target := webhookURL()
	if target == "" {
		return
	}
	as.mu.Lock()
	now := time.Now()
	kept := as.sent[:0]
	for _, t := range as.sent {
		if now.Sub(t) < time.Minute {
			kept = append(kept, t)
		}
	}
	as.sent = kept
	if len(as.sent) >= alertBurstMax {
		as.mu.Unlock()
		log.Printf("alert: dropped %q (more than %d in a minute)", alertTag(a.Session), alertBurstMax)
		return
	}
	as.sent = append(as.sent, now)
	as.mu.Unlock()
	p := buildPayload(a, screenFor(a.Session))
	if err := postAlert(target, p); err != nil {
		log.Printf("alert: %s %q not sent: %v", p.Tag, p.Title, err)
		return
	}
	log.Printf("alert: %s %q", p.Tag, p.Title)
}

// --- watchers ---

var alerts = newAlertTracker()

// startWatchers runs the background loops: the herdr classic listing (name sync and
// classic alerts), the hc event stream (herdr-core alerts) and the alert sender.
func startWatchers() {
	nameSync := os.Getenv("HERD_REMOTE_NAME_SYNC") != "0"
	alertsOn := !alertsEnvOff()
	if !nameSync {
		log.Printf("name sync: off (HERD_REMOTE_NAME_SYNC=0)")
	}
	if !alertsOn {
		log.Printf("alerts: off (HERD_REMOTE_ALERTS=0)")
	} else {
		if webhookURL() == "" {
			log.Printf("alerts: no webhook URL in %s; alerts stay off until it exists", webhookPath())
		}
		go func() {
			sender := &alertSender{}
			for {
				time.Sleep(time.Second)
				for _, a := range alerts.due(time.Now()) {
					sender.send(a)
				}
			}
		}()
		if hcEnabled() {
			go watchHCEvents(alerts)
		}
	}
	if nameSync || alertsOn {
		go classicLoop(nameSync, alertsOn)
	}
}

// classicLoop lists herdr classic every nameSyncInterval for the name sync and alerts.
func classicLoop(nameSync, alertsOn bool) {
	ns := newNameSyncer()
	for {
		sessions, statuses, err := ListClassicSessions()
		if err == nil {
			answered := map[string]bool{"": true}
			for _, m := range statuses {
				if m.Error == "" {
					answered[m.ID] = true
				}
			}
			if alertsOn {
				alerts.observeListing("herdr", sessions, answered, time.Now())
			}
			if nameSync {
				for _, a := range ns.tick(sessions, answered) {
					if err := renamePanel(a); err != nil {
						ns.failed(a)
						log.Printf("name sync: %s %s -> %q: %v", a.Machine, a.PaneID, a.Label, err)
					} else {
						log.Printf("name sync: %s %s -> %q", a.Machine, a.PaneID, a.Label)
					}
				}
			}
		}
		time.Sleep(nameSyncInterval)
	}
}

// watchHCEvents follows `hc events` for the life of the server, restarting it with a
// growing pause when it ends.
func watchHCEvents(t *alertTracker) {
	pause := 2 * time.Second
	for {
		start := time.Now()
		err := followHCEvents(t)
		if time.Since(start) > 5*time.Minute {
			pause = 2 * time.Second
		}
		log.Printf("alerts: hc events ended (%v); again in %s", err, pause)
		time.Sleep(pause)
		if pause < time.Minute {
			pause *= 2
		}
	}
}

// hcEventLine is one line of `hc events --json` after the first (the snapshot).
type hcEventLine struct {
	Method string `json:"method"`
	Params struct {
		Type     string          `json:"type"`
		Terminal string          `json:"terminal"`
		Data     json.RawMessage `json:"data"`
	} `json:"params"`
}

// hcEventState folds hc events into the terminals they describe.
type hcEventState struct {
	terms map[string]*hcTerminal
}

// apply folds one event in and returns the terminal it touched (nil if it is gone).
func (st *hcEventState) apply(ev hcEventLine, nowMs int64) (addr string, term *hcTerminal, gone bool) {
	addr = ev.Params.Terminal
	if addr == "" {
		return "", nil, false
	}
	t := st.terms[addr]
	switch ev.Params.Type {
	case "created":
		var nt hcTerminal
		if json.Unmarshal(ev.Params.Data, &nt) != nil {
			return addr, nil, false
		}
		if nt.Address == "" {
			nt.Address = addr
		}
		st.terms[addr] = &nt
		return addr, &nt, false
	case "finished", "removed", "lost":
		delete(st.terms, addr)
		return addr, t, true
	}
	if t == nil {
		return addr, nil, false
	}
	switch ev.Params.Type {
	case "status":
		var d struct {
			Status *hcStatus `json:"status"`
		}
		if json.Unmarshal(ev.Params.Data, &d) == nil {
			t.Status = d.Status
			t.StatusMs = &nowMs
		}
	case "title":
		var d struct {
			Title string `json:"title"`
		}
		if json.Unmarshal(ev.Params.Data, &d) == nil {
			t.Title = d.Title
		}
	case "labels":
		var d struct {
			Labels map[string]string `json:"labels"`
		}
		if json.Unmarshal(ev.Params.Data, &d) == nil {
			t.Labels = d.Labels
		}
	case "foreground":
		var d struct {
			Name string `json:"name"`
			Cwd  string `json:"cwd"`
		}
		if string(bytes.TrimSpace(ev.Params.Data)) == "null" {
			t.Foreground = nil
		} else if json.Unmarshal(ev.Params.Data, &d) == nil {
			t.Foreground = &struct {
				Name string `json:"name"`
				Cwd  string `json:"cwd"`
			}{d.Name, d.Cwd}
		}
	case "turn":
		var d struct {
			Turn int64 `json:"turn"`
		}
		if json.Unmarshal(ev.Params.Data, &d) == nil {
			t.Turn = d.Turn
		}
	}
	return addr, t, false
}

// followHCEvents runs one `hc events` process until it ends or goes quiet. hc sends a
// heartbeat every 15 s, so 50 s of silence means the stream is stuck.
func followHCEvents(t *alertTracker) error {
	cmd := exec.Command(hcBin, "events", "--json")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()

	var mu sync.Mutex
	last := time.Now()
	done := make(chan struct{})
	defer close(done)
	go func() {
		tick := time.NewTicker(10 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-tick.C:
				mu.Lock()
				quiet := time.Since(last)
				mu.Unlock()
				if quiet > 50*time.Second {
					_ = cmd.Process.Kill()
					return
				}
			}
		}
	}()

	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 0, 256*1024), 64*1024*1024) // the snapshot lists every terminal
	if !sc.Scan() {
		if err := sc.Err(); err != nil {
			return err
		}
		return errors.New("no snapshot")
	}
	var snap struct {
		Terminals []hcTerminal `json:"terminals"`
	}
	if err := json.Unmarshal(sc.Bytes(), &snap); err != nil {
		return fmt.Errorf("parse snapshot: %w", err)
	}
	st := &hcEventState{terms: map[string]*hcTerminal{}}
	var sessions []Session
	for i := range snap.Terminals {
		tm := snap.Terminals[i]
		st.terms[tm.Address] = &tm
		if s, ok := hcSession(tm); ok {
			sessions = append(sessions, s)
		}
	}
	// One listing covers this machine and every connected one, so the whole backend
	// counts as answered. Machines are keyed by name; anything not in the snapshot is
	// forgotten, whichever machine it was on.
	answered := map[string]bool{"": true}
	for _, tm := range snap.Terminals {
		m, _ := hcSplit(tm.Address)
		answered[m] = true
	}
	t.mu.Lock()
	for _, ts := range t.sessions {
		if ts.s.Backend == "hc" {
			answered[ts.s.Machine] = true
		}
	}
	t.mu.Unlock()
	t.observeListing("hc", sessions, answered, time.Now())

	for sc.Scan() {
		mu.Lock()
		last = time.Now()
		mu.Unlock()
		var ev hcEventLine
		if json.Unmarshal(sc.Bytes(), &ev) != nil {
			continue
		}
		switch ev.Method {
		case "missed":
			return errors.New("fell behind; starting over")
		case "event":
		default:
			continue
		}
		addr, term, gone := st.apply(ev, time.Now().UnixMilli())
		if addr == "" {
			continue
		}
		if gone {
			if term != nil {
				if s, ok := hcSession(*term); ok {
					t.forget(s)
				}
			}
			continue
		}
		if term == nil {
			// A terminal the snapshot did not have (a machine that connected later):
			// read it once, then follow its events like the rest.
			ft, err := hcGet(agentLookupTimeout, addr)
			if err != nil || ft.Address == "" {
				continue
			}
			st.terms[addr] = &ft
			term = &ft
		}
		s, ok := hcSession(*term)
		if !ok {
			// No agent any more (it exited back to its shell): stop tracking it, so a
			// pending alert from before cannot fire.
			m, _ := hcSplit(addr)
			t.forget(Session{Backend: "hc", Machine: m, PaneID: addr})
			continue
		}
		{
			// A machine with no terminals in the snapshot was never primed; prime it now,
			// so its new sessions count as new and only fresh changes alert.
			t.prime(alertScope(s))
			t.observe(s, time.Now())
		}
	}
	if err := sc.Err(); err != nil {
		return err
	}
	return errors.New("stream closed")
}
