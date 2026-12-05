package main

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// hcTerm decodes a terminal the way hc prints it.
func hcTerm(t *testing.T, js string) hcTerminal {
	t.Helper()
	var tm hcTerminal
	if err := json.Unmarshal([]byte(js), &tm); err != nil {
		t.Fatal(err)
	}
	return tm
}

func TestHCAddr(t *testing.T) {
	for _, ok := range []string{"t7", "t1b", "t123", "jc-devbox/t2", "shop/t10"} {
		if !reHcAddr.MatchString(ok) {
			t.Errorf("%q should be a valid address", ok)
		}
	}
	for _, bad := range []string{"", "-t7", "t", "x7", "../t1", "a/b/t1", "jc devbox/t2", "t7;rm", "--help", "/t7", "w24Q:p1"} {
		if reHcAddr.MatchString(bad) {
			t.Errorf("%q should be refused", bad)
		}
	}
}

func TestHCSession(t *testing.T) {
	// A desktop-app Claude tab: status app claude-code, title is its session name.
	s, ok := hcSession(hcTerm(t, `{"address":"t8","cwd":"/home/u/compliance","name":null,"state":"live",
		"status":{"app":"claude-code","state":"idle"},"status_ms":1796325557612,"title":"checker","turn":4,
		"labels":{"where":"compliance / 1"},"foreground":{"name":"claude","cwd":"/home/u/compliance"}}`))
	if !ok {
		t.Fatal("claude terminal not listed")
	}
	want := Session{Backend: "hc", WorkspaceID: "t8", PaneID: "t8", Label: "checker", Agent: "claude",
		Status: "idle", Cwd: "/home/u/compliance", Number: 8, Title: "checker", StateSeq: 1796325557612}
	if !reflect.DeepEqual(s, want) {
		t.Errorf("got %+v\nwant %+v", s, want)
	}

	// Unnamed Claude ("Claude Code" title) on a remote machine: the phone's label wins.
	s, ok = hcSession(hcTerm(t, `{"address":"jc-devbox/t2","cwd":"/home/u","name":"hrtest-a","state":"live",
		"status":{"app":"claude-code","state":"working","msg":"2 shells still running"},"title":"Claude Code",
		"labels":{"herd.name":"my task"},"foreground":{"name":"claude","cwd":"/home/u/app"}}`))
	if !ok || s.Machine != "jc-devbox" || s.MachineLabel != "jc-devbox" || s.Label != "my task" ||
		s.Cwd != "/home/u/app" || s.StatusMsg != "2 shells still running" || s.Number != 2 {
		t.Errorf("remote session: %+v", s)
	}

	// Codex without a status report is recognised by name; its status item is dropped
	// from the title.
	s, ok = hcSession(hcTerm(t, `{"address":"t9","cwd":"/home/u/ha","state":"live","status":null,
		"title":"[ . ] Action Required | ha | Plan an alarm","foreground":{"name":"codex","cwd":"/home/u/ha"}}`))
	if !ok || s.Agent != "codex" || s.Status != "unknown" || s.Label != "Plan an alarm" {
		t.Errorf("codex session: %+v", s)
	}

	// No agent: a plain shell, an agent that exited back to its shell, a finished terminal.
	for _, js := range []string{
		`{"address":"t10","state":"live","foreground":{"name":"bash","cwd":"/tmp"}}`,
		`{"address":"t11","state":"live","status":{"app":"claude-code","state":"done"},"foreground":{"name":"bash","cwd":"/tmp"}}`,
		`{"address":"t12","state":"finished","status":{"app":"claude-code","state":"done"},"foreground":null}`,
	} {
		if s, ok := hcSession(hcTerm(t, js)); ok {
			t.Errorf("listed a terminal with no agent: %+v", s)
		}
	}
}

func TestHCName(t *testing.T) {
	cases := map[string]string{
		"failing-simplemdm-test": "failing-simplemdm-test",
		"My Task: fix it":        "my-task-fix-it",
		"__x__":                  "x",
		"...":                    "",
		strings.Repeat("ab", 30): strings.Repeat("ab", 16),
	}
	for in, want := range cases {
		if got := hcName(in); got != want {
			t.Errorf("hcName(%q) = %q, want %q", in, got, want)
		}
	}
	name := func(s string) *string { return &s }
	terms := []hcTerminal{
		{Address: "t1", Name: name("fix"), State: "live"},
		{Address: "t2", Name: name("fix-2"), State: "live"},
		{Address: "jc-devbox/t1", Name: name("other"), State: "live"},
		{Address: "t3", Name: name("old"), State: "finished"},
	}
	for _, c := range []struct{ base, machine, want string }{
		{"fix", "", "fix-3"},
		{"other", "", "other"},
		{"other", "jc-devbox", "other-2"},
		{"old", "", "old"},
		{"", "", ""},
	} {
		if got := uniqueHCName(c.base, c.machine, terms); got != c.want {
			t.Errorf("uniqueHCName(%q, %q) = %q, want %q", c.base, c.machine, got, c.want)
		}
	}
	long := strings.Repeat("a", 32)
	if got := uniqueHCName(long, "", []hcTerminal{{Address: "t1", Name: &long, State: "live"}}); len(got) > 32 || got == long {
		t.Errorf("long name collision gave %q", got)
	}
}

func TestHCAgentArgv(t *testing.T) {
	cases := []struct {
		agent, model, effort, name, resume, prompt string
		want                                       []string
	}{
		{"claude", "", "", "", "", "", []string{"claude", "--dangerously-skip-permissions"}},
		{"claude", "opus", "", "my task", "", "-rf do it", []string{"claude", "--dangerously-skip-permissions", "--model", "opus", "--name", "my task", "--", "-rf do it"}},
		{"claude", "opus", "", "x", "5f31ce02-aaaa-bbbb", "", []string{"claude", "--dangerously-skip-permissions", "--resume", "5f31ce02-aaaa-bbbb"}},
		{"codex", "gpt-6.1-sol", "high", "x", "", "go", []string{"codex", "--yolo", "--no-daemon", "--no-alt-screen", "-m", "gpt-6.1-sol", "-c", "model_reasoning_effort=high", "--", "go"}},
		{"codex", "", "", "", "019c8760-1234-5678", "", []string{"codex", "--yolo", "--no-daemon", "--no-alt-screen", "resume", "019c8760-1234-5678"}},
	}
	for _, c := range cases {
		got, err := hcAgentArgv(c.agent, c.model, c.effort, c.name, c.resume, c.prompt)
		if err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %q, %v; want %q", c.agent, got, err, c.want)
		}
	}
	for _, bad := range [][6]string{
		{"hermes", "", "", "", "", ""},
		{"claude", "op us", "", "", "", ""},
		{"codex", "", "huge", "", "", ""},
		{"claude", "", "", "", "../x", ""},
	} {
		if _, err := hcAgentArgv(bad[0], bad[1], bad[2], bad[3], bad[4], bad[5]); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestHCKeysCoverPhoneKeys(t *testing.T) {
	// Every key the phone can send to herdr classic has an hc name too.
	for k := range allowedKeys {
		if _, ok := hcKeyNames[k]; !ok {
			t.Errorf("phone key %q has no hc name", k)
		}
	}
	if allowedKeys["Shift+Tab"] {
		t.Error("Shift+Tab must stay off herdr classic: it sends a plain tab there")
	}
}

func TestHCDir(t *testing.T) {
	if got, err := hcDir("", "/home/u/x/../y"); err != nil || got != "/home/u/y" {
		t.Errorf("got %q, %v", got, err)
	}
	for _, bad := range []string{"relative", "", "-rf", "/a\x00b"} {
		if _, err := hcDir("", bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestSortSessionsMixesBackends(t *testing.T) {
	ss := []Session{
		{Backend: "hc", Status: "idle", Number: 1},
		{Backend: "herdr", Status: "idle", Machine: "m1", Number: 1},
		{Backend: "herdr", Status: "idle", Number: 5},
		{Backend: "hc", Status: "error", Number: 9},
		{Backend: "herdr", Status: "working", Number: 2},
	}
	sortSessions(ss)
	got := []string{}
	for _, s := range ss {
		got = append(got, s.Backend+":"+s.Status+":"+s.Machine)
	}
	want := []string{"hc:error:", "herdr:working:", "herdr:idle:", "herdr:idle:m1", "hc:idle:"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v want %v", got, want)
	}
}

func TestHerdrAgentName(t *testing.T) {
	for in, want := range map[string]string{
		"Follow prod9 study brief": "follow-prod9-study-brief",
		"herd-remote core":         "herd-remote-core",
		"2026 plan":                "a-2026-plan",
		"...":                      "a",
	} {
		if got := herdrAgentName(in); got != want {
			t.Errorf("herdrAgentName(%q) = %q, want %q", in, got, want)
		}
	}
}
