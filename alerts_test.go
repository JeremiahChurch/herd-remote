package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func asess(backend, id, status string) Session {
	return Session{Backend: backend, PaneID: id, WorkspaceID: id, Status: status, Label: "task " + id, Agent: "claude", Cwd: "/home/u/app"}
}

// step observes a status and returns the alerts due after the given pause.
func step(tr *alertTracker, now *time.Time, s Session, pause time.Duration) []pendingAlert {
	tr.observe(s, *now)
	*now = now.Add(pause)
	return tr.due(*now)
}

func kinds(as []pendingAlert) string {
	var out []string
	for _, a := range as {
		out = append(out, a.Session.PaneID+" "+string(a.Kind))
	}
	return strings.Join(out, ",")
}

func TestAlertTrackerTurns(t *testing.T) {
	tr := newAlertTracker()
	now := time.Unix(1000, 0)
	// First listing: taken as it is, even blocked or idle.
	tr.observeListing("hc", []Session{asess("hc", "t1", "idle"), asess("hc", "t2", "blocked"), asess("hc", "t3", "working")},
		map[string]bool{"": true}, now)
	now = now.Add(time.Minute)
	if got := tr.due(now); len(got) != 0 {
		t.Fatalf("alerts at startup: %s", kinds(got))
	}
	// A turn already running at startup still gets its finish.
	if got := kinds(step(tr, &now, asess("hc", "t3", "done"), 9*time.Second)); got != "t3 finished" {
		t.Errorf("running turn: %q", got)
	}
	// t1: working, then done, then idle: one alert.
	step(tr, &now, asess("hc", "t1", "working"), 30*time.Second)
	if got := kinds(step(tr, &now, asess("hc", "t1", "done"), 2*time.Second)); got != "" {
		t.Errorf("finished before its delay: %q", got)
	}
	if got := kinds(step(tr, &now, asess("hc", "t1", "idle"), 7*time.Second)); got != "t1 finished" {
		t.Errorf("finish: %q", got)
	}
	if got := kinds(step(tr, &now, asess("hc", "t1", "done"), time.Minute)); got != "" {
		t.Errorf("second alert for the same turn: %q", got)
	}
	// A pause between tool calls (working, idle for 2 s, working) is not a finish.
	step(tr, &now, asess("hc", "t1", "working"), time.Second)
	step(tr, &now, asess("hc", "t1", "idle"), 2*time.Second)
	if got := kinds(step(tr, &now, asess("hc", "t1", "working"), time.Minute)); got != "" {
		t.Errorf("blip alerted: %q", got)
	}
	// Blocked: alert once it has held for blockedDelay; answered at once: nothing.
	if got := kinds(step(tr, &now, asess("hc", "t1", "blocked"), time.Second)); got != "" {
		t.Errorf("blocked before delay: %q", got)
	}
	if got := kinds(step(tr, &now, asess("hc", "t1", "working"), time.Minute)); got != "" {
		t.Errorf("answered prompt alerted: %q", got)
	}
	if got := kinds(step(tr, &now, asess("hc", "t1", "blocked"), 4*time.Second)); got != "t1 needs you" {
		t.Errorf("blocked: %q", got)
	}
	if got := kinds(step(tr, &now, asess("hc", "t1", "blocked"), time.Minute)); got != "" {
		t.Errorf("blocked twice: %q", got)
	}
	// An error is news too.
	if got := kinds(step(tr, &now, asess("hc", "t1", "error"), 4*time.Second)); got != "t1 needs you" {
		t.Errorf("error: %q", got)
	}
	// A session that appears later is new: its first turn alerts, its idle start does not.
	if got := kinds(step(tr, &now, asess("hc", "t9", "idle"), time.Minute)); got != "" {
		t.Errorf("new idle session alerted: %q", got)
	}
	step(tr, &now, asess("hc", "t9", "working"), time.Second)
	if got := kinds(step(tr, &now, asess("hc", "t9", "idle"), 9*time.Second)); got != "t9 finished" {
		t.Errorf("new session turn: %q", got)
	}
}

func TestAlertTrackerSkipAndQuiet(t *testing.T) {
	tr := newAlertTracker()
	now := time.Unix(1000, 0)
	tr.prime("hc|")
	test := asess("hc", "t5", "idle")
	test.Label, test.Name = "hrtest-claude", "hrtest-claude"
	step(tr, &now, test, time.Second)
	step(tr, &now, withStatus(test, "working"), time.Second)
	if got := kinds(step(tr, &now, withStatus(test, "idle"), 9*time.Second)); got != "" {
		t.Errorf("test session alerted: %q", got)
	}
	// A phone rename's own turn finishes quietly; the next real turn alerts.
	s := asess("hc", "t6", "idle")
	step(tr, &now, s, time.Second)
	quietNextFinishAt(s, now)
	step(tr, &now, withStatus(s, "working"), time.Second)
	if got := kinds(step(tr, &now, withStatus(s, "done"), 9*time.Second)); got != "" {
		t.Errorf("rename turn alerted: %q", got)
	}
	step(tr, &now, withStatus(s, "working"), time.Second)
	if got := kinds(step(tr, &now, withStatus(s, "done"), 9*time.Second)); got != "t6 finished" {
		t.Errorf("turn after rename: %q", got)
	}
	// A real finish still waiting out its delay when the rename is typed keeps its alert;
	// the rename's own turn after it stays quiet.
	step(tr, &now, withStatus(s, "working"), time.Second)
	step(tr, &now, withStatus(s, "done"), 2*time.Second)
	quietNextFinishAt(s, now)
	if got := kinds(tr.due(now.Add(7 * time.Second))); got != "t6 finished" {
		t.Errorf("older finish swallowed: %q", got)
	}
	now = now.Add(8 * time.Second)
	step(tr, &now, withStatus(s, "working"), time.Second)
	if got := kinds(step(tr, &now, withStatus(s, "idle"), 9*time.Second)); got != "" {
		t.Errorf("rename turn after a pending finish alerted: %q", got)
	}
}

func withStatus(s Session, st string) Session { s.Status = st; return s }

func TestAlertTrackerClassicMissedTurn(t *testing.T) {
	tr := newAlertTracker()
	now := time.Unix(1000, 0)
	a := asess("herdr", "w1:p1", "idle")
	a.StateSeq = 10
	tr.observeListing("herdr", []Session{a}, map[string]bool{"": true}, now)
	// A turn shorter than the poll: idle, then done with a newer seq.
	a.Status, a.StateSeq = "done", 12
	if got := kinds(step(tr, &now, a, 9*time.Second)); got != "w1:p1 finished" {
		t.Errorf("missed turn: %q", got)
	}
	// Looked at (done -> idle) is not a turn.
	a.Status, a.StateSeq = "idle", 13
	if got := kinds(step(tr, &now, a, time.Minute)); got != "" {
		t.Errorf("seen alerted: %q", got)
	}
	// Two unseen turns in a row: done, done with a newer seq.
	a.Status, a.StateSeq = "done", 15
	step(tr, &now, a, 9*time.Second)
	a.StateSeq = 18
	if got := kinds(step(tr, &now, a, 9*time.Second)); got != "w1:p1 finished" {
		t.Errorf("second unseen turn: %q", got)
	}
	// Gone from a machine that answered: forgotten. Gone from one that did not: kept.
	b := asess("herdr", "w2:p1", "idle")
	b.Machine = "m1"
	tr.observeListing("herdr", []Session{a, b}, map[string]bool{"": true, "m1": true}, now)
	tr.observeListing("herdr", []Session{a}, map[string]bool{"": true}, now)
	if tr.sessions[alertKey(b)] == nil {
		t.Error("session on a silent machine was forgotten")
	}
	tr.observeListing("herdr", nil, map[string]bool{"": true, "m1": true}, now)
	if len(tr.sessions) != 0 {
		t.Errorf("left %d sessions", len(tr.sessions))
	}
}

func TestLastLines(t *testing.T) {
	claude := "\x1b[1m● Done. Two diffs wait for review.\x1b[0m\n  Your list is updated with this.\n\n" +
		"✻ Worked for 23s · done 11:29 AM\n\n" + strings.Repeat("─", 80) + " my task ─\n❯ \n" +
		strings.Repeat("─", 80) + "\n  ⏵⏵ bypass permissions on (shift+tab to cycle)\n"
	if got := lastLines(claude, 2); got != "● Done. Two diffs wait for review.\nYour list is updated with this." {
		t.Errorf("claude: %q", got)
	}
	codexMenu := "  Reason: May I inspect the project?\n\n  $ ls -la\n\n\n› 1. Yes, proceed (y)\n  2. No (esc)\n\n  Press enter to confirm or esc to cancel\n"
	if got := lastLines(codexMenu, 2); got != "Reason: May I inspect the project?\n$ ls -la" {
		t.Errorf("codex menu: %q", got)
	}
	codexIdle := "• The report is done.\n\n  Worked for 7s • 11:29 AM\n\n› Ask Codex to do anything\n\n  gpt-6.1-sol high · ~/x\n"
	if got := lastLines(codexIdle, 2); got != "• The report is done." {
		t.Errorf("codex idle: %q", got)
	}
	if got := lastLines("one\ntwo\nthree\n", 2); got != "two\nthree" {
		t.Errorf("plain: %q", got)
	}
	if got := lastLines(strings.Repeat("x", 300), 1); len([]rune(got)) != 160 {
		t.Errorf("long line not clipped: %d", len(got))
	}
}

func TestBuildPayload(t *testing.T) {
	t.Setenv("HERD_REMOTE_PUBLIC_URL", "http://10.10.69.99:8787/")
	s := Session{Backend: "hc", Machine: "jc-devbox", MachineLabel: "jc-devbox", PaneID: "jc-devbox/t2",
		Label: "checker", Agent: "claude", Cwd: "/srv/app", StatusMsg: "replied ok"}
	p := buildPayload(pendingAlert{Kind: kindFinished, Session: s}, "ignored when there is a status note")
	want := alertPayload{Title: "checker finished", Message: "jc-devbox, /srv/app\nreplied ok",
		URL: "http://10.10.69.99:8787/?b=hc&id=jc-devbox%2Ft2", Tag: p.Tag}
	if p != want || !strings.HasPrefix(p.Tag, "herd-hc-jc-devbox-t2-") {
		t.Errorf("got %+v\nwant %+v", p, want)
	}
	c := Session{Backend: "herdr", Machine: "6a3031c5b0493838", MachineLabel: "Shop PC", PaneID: "w16:p1", WorkspaceID: "w16", Agent: "codex", Cwd: "/x"}
	p = buildPayload(pendingAlert{Kind: kindNeedsYou, Session: c}, "Allow it?\n› 1. Yes\n")
	if p.Title != "codex needs you" || p.Message != "Shop PC, /x\nAllow it?" || !strings.HasPrefix(p.Tag, "herd-herdr-6a3031c5-w16-p1-") ||
		p.URL != "http://10.10.69.99:8787/?b=herdr&id=w16%3Ap1&m=6a3031c5b0493838&w=w16" {
		t.Errorf("classic payload: %+v", p)
	}
	// A local hc terminal keeps the plain tag; look-alike machine names do not collide.
	if got := alertTag(Session{Backend: "hc", PaneID: "t7"}); got != "herd-hc-t7" {
		t.Errorf("local tag: %q", got)
	}
	a := alertTag(Session{Backend: "hc", Machine: "dev.one", PaneID: "dev.one/t7"})
	b := alertTag(Session{Backend: "hc", Machine: "dev-one", PaneID: "dev-one/t7"})
	if a == b {
		t.Errorf("tags collide: %q", a)
	}
}

func TestPostAlert(t *testing.T) {
	var got alertPayload
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
	}))
	p := alertPayload{Title: "a finished", Message: "m", URL: "http://x/?b=hc&id=t1", Tag: "herd-hc-t1"}
	if err := postAlert(srv.URL+"/api/webhook/secret-id", p); err != nil || got != p {
		t.Fatalf("post: %v, got %+v", err, got)
	}
	srv.Close()
	// A redirect is not followed (it would pass the URL on in a Referer) and counts as a failure.
	followed := false
	dest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { followed = true }))
	defer dest.Close()
	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, dest.URL, http.StatusTemporaryRedirect)
	}))
	defer redir.Close()
	if err := postAlert(redir.URL+"/api/webhook/secret-id", p); err == nil || followed {
		t.Errorf("redirect: err %v, followed %v", err, followed)
	}
	// A failed post never repeats the URL (it holds the webhook's secret id).
	err := postAlert(srv.URL+"/api/webhook/secret-id", p)
	if err == nil || strings.Contains(err.Error(), "secret-id") || strings.Contains(err.Error(), srv.URL) {
		t.Errorf("error leaks the URL: %v", err)
	}
}

func TestWebhookFileAndToggle(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("HERD_REMOTE_WEBHOOK_FILE", "")
	if webhookURL() != "" {
		t.Error("no file should mean no URL")
	}
	if !alertsEnabled() {
		t.Error("alerts should default on")
	}
	if err := setAlertsEnabled(false); err != nil || alertsEnabled() {
		t.Errorf("turn off: %v", err)
	}
	if err := setAlertsEnabled(true); err != nil || !alertsEnabled() {
		t.Errorf("turn on: %v", err)
	}
	t.Setenv("HERD_REMOTE_ALERTS", "0")
	if alertsEnabled() {
		t.Error("env off must win")
	}
}

func TestHCEventApply(t *testing.T) {
	st := &hcEventState{terms: map[string]*hcTerminal{}}
	ev := func(js string) hcEventLine {
		var e hcEventLine
		if err := json.Unmarshal([]byte(js), &e); err != nil {
			t.Fatal(err)
		}
		return e
	}
	_, term, _ := st.apply(ev(`{"jsonrpc":"2.0","method":"event","params":{"data":{"address":"t11","cwd":"/tmp","state":"live","labels":{},"name":"x"},"seq":1,"terminal":"t11","type":"created"}}`), 1)
	if term == nil || term.Address != "t11" {
		t.Fatalf("created: %+v", term)
	}
	st.apply(ev(`{"method":"event","params":{"data":{"argv":["claude"],"cwd":"/tmp/a","name":"claude","pid":4},"terminal":"t11","type":"foreground"}}`), 2)
	st.apply(ev(`{"method":"event","params":{"data":{"title":"my task"},"terminal":"t11","type":"title"}}`), 3)
	_, term, _ = st.apply(ev(`{"method":"event","params":{"data":{"reported":true,"status":{"app":"claude-code","state":"working"}},"terminal":"t11","type":"status"}}`), 4)
	s, ok := hcSession(*term)
	if !ok || s.Status != "working" || s.Label != "my task" || s.Cwd != "/tmp/a" || s.StateSeq != 4 {
		t.Errorf("after events: %+v", s)
	}
	_, _, gone := st.apply(ev(`{"method":"event","params":{"data":{"exit_code":0},"terminal":"t11","type":"finished"}}`), 5)
	if !gone || st.terms["t11"] != nil {
		t.Error("finished terminal kept")
	}
	if addr, term, _ := st.apply(ev(`{"method":"event","params":{"data":{},"terminal":"t99","type":"status"}}`), 6); addr != "t99" || term != nil {
		t.Error("unknown terminal should come back without a terminal")
	}
}
