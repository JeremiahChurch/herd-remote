package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// herdr.go wraps the `herdr` socket-API CLI and the `herd-spawn` helper.
// Every call shells out to the already-running herdr server, so this process
// needs no privileged access beyond the user's own herdr socket.

const (
	herdrBin  = "herdr"      // resolved from PATH (~/.local/bin/herdr)
	spawnBin  = "herd-spawn" // resolved from PATH
	cliTimout = 15 * time.Second
)

// Session is the flattened view the UI consumes: one agent-bearing pane.
// Pane and workspace ids are scoped to one herdr server, so a session is identified by
// (Machine, PaneID): the Shop PC and this box can both have a w2:p1.
type Session struct {
	// Backend is "herdr" (herdr classic: the herdr TUI server) or "hc" (herdr-core, the
	// Herdr desktop app's server). For "hc", PaneID and WorkspaceID are both the terminal
	// address (t7 or machine/t7) and Machine is the hc machine name.
	Backend      string `json:"backend"`
	Machine      string `json:"machine"`       // saved herdr machine id; "" = this box
	MachineLabel string `json:"machine_label"` // that machine's label, e.g. "Shop PC"
	WorkspaceID  string `json:"workspace_id"`
	PaneID       string `json:"pane_id"`
	Label        string `json:"label"`   // workspace label = what shows in herdr's nav
	Name         string `json:"name"`    // agent-reported name (often folder/worktree)
	Agent        string `json:"agent"`   // claude | codex | ...
	Status       string `json:"status"`  // idle | working | blocked | done | unknown
	Cwd          string `json:"cwd"`     // foreground cwd
	Number       int    `json:"number"`  // stable-ish nav number
	Focused      bool   `json:"focused"` // currently focused in the TUI
	// Title is the agent's own session name, read from the terminal title it sets:
	// Claude shows its /rename name (else its ai-title), Codex "<folder> | <thread>".
	// It tracks renames made inside the agent, so the phone can search on it.
	Title string `json:"title,omitempty"`
	// StateSeq is herdr's state_change_seq: it grows each time any pane's status
	// changes, so a higher number means this pane started or stopped more recently.
	// Only comparable between sessions on the same machine.
	StateSeq int64 `json:"state_seq"`
	// StatusMsg is an hc program's own note on its status ("2 shells still running").
	StatusMsg string `json:"status_msg,omitempty"`
}

// run executes a herdr subcommand and returns raw stdout.
func run(bin string, args ...string) ([]byte, error) {
	return runT(cliTimout, bin, args...)
}

// runT is run with an explicit timeout.
func runT(timeout time.Duration, bin string, args ...string) ([]byte, error) {
	ctx, cancel := contextWithTimeout(timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	out, err := cmd.Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return out, fmt.Errorf("%s %s: %s", bin, strings.Join(args, " "), strings.TrimSpace(string(ee.Stderr)))
		}
		return out, fmt.Errorf("%s %s: %w", bin, strings.Join(args, " "), err)
	}
	return out, nil
}

// --- remote machines ---
//
// herdr 0.9 saves SSH machines (`herdr machine add`) and forwards any API command to one
// with the global `--machine <id>` prefix, over its own persistent SSH link. Every pane
// operation here goes through that, so a Shop PC pane is driven exactly like a local one.
// Two things herdr does not forward: listing folders and running herd-spawn. Those go
// over plain ssh to the machine's saved target (see sshRun).

// Machine is one enabled saved herdr machine.
type Machine struct {
	ID     string `json:"id"`
	Label  string `json:"label"`
	Target string `json:"-"` // ssh destination (an ~/.ssh/config Host); never sent to the phone
}

// remoteListTimeout bounds one machine's part of the session list, so an offline Shop PC
// costs the phone a few seconds instead of the full CLI timeout on every refresh.
const remoteListTimeout = 6 * time.Second

var machinesCache = struct {
	sync.Mutex
	at   time.Time
	list []Machine
}{}

// Machines lists enabled saved machines. Cached briefly: it is a local config read, but
// it sits in front of every remote request for id validation.
func Machines() []Machine {
	machinesCache.Lock()
	defer machinesCache.Unlock()
	if machinesCache.list != nil && time.Since(machinesCache.at) < 30*time.Second {
		return machinesCache.list
	}
	list := []Machine{}
	if out, err := run(herdrBin, "machine", "list", "--json"); err == nil {
		var raw []struct {
			ID      string `json:"id"`
			Label   string `json:"label"`
			Target  string `json:"target"`
			Enabled bool   `json:"enabled"`
		}
		if json.Unmarshal(out, &raw) == nil {
			for _, m := range raw {
				if m.Enabled && reMachineID.MatchString(m.ID) {
					list = append(list, Machine{ID: m.ID, Label: m.Label, Target: m.Target})
				}
			}
		}
	}
	machinesCache.at, machinesCache.list = time.Now(), list
	return list
}

// reMachineID: herdr machine ids are hex digests. Checked before an id becomes argv.
var reMachineID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// reSSHTarget guards the ssh destination; no leading '-' so it can never read as a flag.
var reSSHTarget = regexp.MustCompile(`^[A-Za-z0-9_.@][A-Za-z0-9_.@-]*$`)

// lookupMachine resolves a machine id from the phone. "" is this box and always valid;
// anything else must be an enabled saved machine, so the HTTP layer can't point
// `--machine` or ssh at an arbitrary host.
func lookupMachine(id string) (Machine, error) {
	if id == "" {
		return Machine{}, nil
	}
	for _, m := range Machines() {
		if m.ID == id {
			return m, nil
		}
	}
	return Machine{}, fmt.Errorf("unknown machine: %q", id)
}

// herdrOn runs a herdr API command on a machine ("" = this box).
func herdrOn(machine string, args ...string) ([]byte, error) {
	return herdrOnT(cliTimout, machine, args...)
}

func herdrOnT(timeout time.Duration, machine string, args ...string) ([]byte, error) {
	if machine != "" {
		args = append([]string{"--machine", machine}, args...)
	}
	return runT(timeout, herdrBin, args...)
}

// shellQuote single-quotes s for the remote shell ssh hands its command line to.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// sshRun runs a command line on a machine's ssh target. BatchMode so a missing key or
// an unapproved 1Password prompt fails fast instead of hanging the request.
func sshRun(m Machine, timeout time.Duration, cmdline string) ([]byte, error) {
	if !reSSHTarget.MatchString(m.Target) {
		return nil, fmt.Errorf("machine %q has no usable ssh target", m.Label)
	}
	return runT(timeout, "ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=5", "--", m.Target, cmdline)
}

// MachineStatus reports whether a machine's sessions made it into the list.
type MachineStatus struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Error string `json:"error,omitempty"`
}

// --- JSON shapes emitted by herdr (only the fields we use) ---

type agentListResp struct {
	Result struct {
		Agents []struct {
			Agent         string `json:"agent"`
			AgentStatus   string `json:"agent_status"`
			Cwd           string `json:"cwd"`
			ForegroundCwd string `json:"foreground_cwd"`
			Focused       bool   `json:"focused"`
			Name          string `json:"name"`
			PaneID        string `json:"pane_id"`
			WorkspaceID   string `json:"workspace_id"`
			TitleStripped string `json:"terminal_title_stripped"`
			StateSeq      int64  `json:"state_change_seq"`
		} `json:"agents"`
	} `json:"result"`
}

type workspaceListResp struct {
	Result struct {
		Workspaces []struct {
			WorkspaceID string `json:"workspace_id"`
			Label       string `json:"label"`
			Number      int    `json:"number"`
			AgentStatus string `json:"agent_status"`
			Focused     bool   `json:"focused"`
		} `json:"workspaces"`
	} `json:"result"`
}

type readResp struct {
	Result struct {
		Read struct {
			Text   string `json:"text"`
			PaneID string `json:"pane_id"`
		} `json:"read"`
	} `json:"result"`
}

// ListSessions gathers agent sessions from both backends: herdr classic on this box and
// every enabled saved machine, and herdr-core (which lists its connected machines
// itself). One backend failing only adds a status line, so a stopped herdr classic
// server never blanks the herdr-core sessions or the other way round. Only both failing
// is an error.
func ListSessions() ([]Session, []MachineStatus, error) {
	var (
		hcSess    []Session
		hcStat    []MachineStatus
		hcErr     error
		wg        sync.WaitGroup
		hcRunning = hcEnabled()
	)
	if hcRunning {
		wg.Add(1)
		go func() {
			defer wg.Done()
			hcSess, hcStat, hcErr = ListHCSessions(remoteListTimeout)
		}()
	}
	out, statuses, err := ListClassicSessions()
	wg.Wait()
	if err != nil {
		if !hcRunning || hcErr != nil {
			return nil, nil, err
		}
		statuses = append(statuses, MachineStatus{ID: "herdr", Label: "herdr classic", Error: err.Error()})
	}
	if hcRunning {
		if hcErr != nil {
			statuses = append(statuses, MachineStatus{ID: "hc", Label: "herdr-core", Error: hcErr.Error()})
		} else {
			out = append(out, hcSess...)
			statuses = append(statuses, hcStat...)
		}
	}
	sortSessions(out)
	return out, statuses, nil
}

// sortSessions orders the list: blocked first (needs attention), then working, idle and
// done; within a status herdr classic before herdr-core, this box before remote
// machines, then by nav number.
func sortSessions(out []Session) {
	rank := func(st string) int {
		switch st {
		case "blocked", "error":
			return 0
		case "working":
			return 1
		case "idle":
			return 2
		case "done":
			return 3
		default:
			return 4
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		ri, rj := rank(out[i].Status), rank(out[j].Status)
		if ri != rj {
			return ri < rj
		}
		if out[i].Backend != out[j].Backend {
			return out[i].Backend != "hc" // herdr classic first
		}
		if out[i].Machine != out[j].Machine {
			return out[i].Machine < out[j].Machine // "" (local) sorts first
		}
		return out[i].Number < out[j].Number
	})
}

// ListClassicSessions gathers herdr classic sessions from this box and every enabled
// saved machine. A local failure is an error (herdr itself is down); a remote failure
// only drops that machine's sessions and is reported in the returned statuses, so an
// offline Shop PC never blanks the phone's list.
func ListClassicSessions() ([]Session, []MachineStatus, error) {
	machines := Machines()
	type res struct {
		sessions []Session
		err      error
	}
	results := make([]res, len(machines))
	var wg sync.WaitGroup
	for i, m := range machines {
		wg.Add(1)
		go func(i int, m Machine) {
			defer wg.Done()
			ss, err := listOn(m, remoteListTimeout)
			results[i] = res{ss, err}
		}(i, m)
	}
	out, err := listOn(Machine{}, cliTimout)
	wg.Wait()
	if err != nil {
		return nil, nil, err
	}
	statuses := make([]MachineStatus, 0, len(machines))
	for i, m := range machines {
		st := MachineStatus{ID: m.ID, Label: m.Label}
		if results[i].err != nil {
			st.Error = results[i].err.Error()
		} else {
			out = append(out, results[i].sessions...)
		}
		statuses = append(statuses, st)
	}
	sortSessions(out)
	return out, statuses, nil
}

// listOn merges `herdr agent list` (agent-bearing panes) with `herdr workspace list`
// (nav labels + numbers) for one machine, keyed by workspace_id.
func listOn(m Machine, timeout time.Duration) ([]Session, error) {
	aOut, err := herdrOnT(timeout, m.ID, "agent", "list")
	if err != nil {
		return nil, err
	}
	var al agentListResp
	if err := json.Unmarshal(aOut, &al); err != nil {
		return nil, fmt.Errorf("parse agent list: %w", err)
	}
	if m.ID != "" {
		cacheAgents(m.ID, al)
	}

	// Workspace labels/numbers (best-effort; UI still works without them).
	labels := map[string]string{}
	numbers := map[string]int{}
	if wOut, err := herdrOnT(timeout, m.ID, "workspace", "list"); err == nil {
		var wl workspaceListResp
		if json.Unmarshal(wOut, &wl) == nil {
			for _, w := range wl.Result.Workspaces {
				labels[w.WorkspaceID] = w.Label
				numbers[w.WorkspaceID] = w.Number
			}
		}
	}

	out := make([]Session, 0, len(al.Result.Agents))
	for _, a := range al.Result.Agents {
		cwd := a.ForegroundCwd
		if cwd == "" {
			cwd = a.Cwd
		}
		s := Session{
			Backend:      "herdr",
			Machine:      m.ID,
			MachineLabel: m.Label,
			WorkspaceID:  a.WorkspaceID,
			PaneID:       a.PaneID,
			Label:        labels[a.WorkspaceID],
			Name:         a.Name,
			Agent:        a.Agent,
			Status:       a.AgentStatus,
			Cwd:          cwd,
			Number:       numbers[a.WorkspaceID],
			Focused:      a.Focused,
			Title:        agentTitle(a.Agent, a.TitleStripped, cwd),
			StateSeq:     a.StateSeq,
		}
		if s.Label == "" {
			s.Label = a.Name
		}
		if s.Label == "" {
			s.Label = filepath.Base(cwd)
		}
		out = append(out, s)
	}
	return out, nil
}

// agentTitle turns a pane's terminal title (herdr already strips the spinner glyph)
// into the agent's session name. Only Codex needs parsing: it joins its title items
// with " | " and one of them is the project name ("jchurch | Fix the login bug", or
// "Fix it | compliance" with another config). A Codex part that is just a folder on
// the cwd repeats the folder line, so it is dropped; at least one part survives.
// Other agents' titles are their session names as they stand, " | " included.
func agentTitle(agent, title, cwd string) string {
	title = strings.TrimSpace(title)
	if agent != "codex" {
		return title
	}
	parts := strings.Split(title, " | ")
	if len(parts) < 2 || cwd == "" {
		return title
	}
	dirs := map[string]bool{}
	for _, d := range strings.Split(filepath.ToSlash(cwd), "/") {
		if d != "" {
			dirs[d] = true
		}
	}
	kept := make([]string, 0, len(parts))
	for _, p := range parts {
		// "[ . ] Action Required" is Codex's status item, not part of the name.
		if p = strings.TrimSpace(p); p != "" && !dirs[p] && !strings.HasPrefix(p, "[") {
			kept = append(kept, p)
		}
	}
	if len(kept) == 0 {
		return title
	}
	return strings.Join(kept, " | ")
}

// ReadPane returns the visible screen text for a pane.
func ReadPane(machine, pane string, lines int) (string, error) {
	if lines <= 0 {
		lines = 40
	}
	// --source recent pulls scrollback history (not just the visible screen), so the
	// phone can scroll well past the current viewport; --format ansi keeps SGR colors.
	out, err := herdrOn(machine, "agent", "read", pane, "--source", "recent", "--lines", fmt.Sprint(lines), "--format", "ansi")
	if err != nil {
		return "", err
	}
	// herdr 0.9 prints the pane text raw; older servers wrapped it in a JSON envelope.
	if !bytes.HasPrefix(bytes.TrimSpace(out), []byte(`{"id"`)) {
		return string(out), nil
	}
	var r readResp
	if err := json.Unmarshal(out, &r); err != nil {
		return "", fmt.Errorf("parse read: %w", err)
	}
	return r.Result.Read.Text, nil
}

// SendPrompt types text into a pane and submits it (the submit primitive).
//
// claude/codex take `herdr pane run`, which writes the text and the Enter in one go.
// Hermes' input reads that as a paste: the trailing Enter becomes a literal newline and
// the prompt just sits in the composer unsent. For hermes, write the text and then send
// Enter as its own key event - that is what actually submits.
//
// Muse (1.4.14) submits on the one-write `pane run` like claude/codex (checked in a live
// pane: the prompt ran and the composer cleared), so it takes the default path.
func SendPrompt(machine, pane, text string) error {
	if paneAgent(machine, pane) == "hermes" {
		if _, err := herdrOn(machine, "pane", "send-text", pane, text); err != nil {
			return err
		}
		time.Sleep(400 * time.Millisecond) // let the composer settle before the submit key
		_, err := herdrOn(machine, "pane", "send-keys", pane, "Enter")
		return err
	}
	_, err := herdrOn(machine, "pane", "run", pane, text)
	return err
}

// paneAgent resolves which agent owns a pane, so SendPrompt can pick the right submit
// shape. Best-effort: "" when herdr is unreachable or the pane has no agent, which lands
// on the claude/codex path (what every pane used before hermes existed).
//
// Cached briefly because a pane's agent doesn't change under a live session, and this
// sits in front of every prompt send - one `agent list` per prompt would otherwise stack
// on top of the two the list view already makes.
//
// Keyed per machine, since pane ids repeat across herdr servers.
type agentCache struct {
	at   time.Time
	byID map[string]string
}

var paneAgentCache = struct {
	sync.Mutex
	m map[string]agentCache
}{m: map[string]agentCache{}}

const paneAgentTTL = 30 * time.Second

func paneAgent(machine, pane string) string {
	paneAgentCache.Lock()
	c, ok := paneAgentCache.m[machine]
	paneAgentCache.Unlock()
	if ok && time.Since(c.at) < paneAgentTTL {
		return c.byID[pane]
	}
	out, err := herdrOn(machine, "agent", "list")
	if err != nil {
		return ""
	}
	var al agentListResp
	if json.Unmarshal(out, &al) != nil {
		return ""
	}
	return cacheAgents(machine, al)[pane]
}

// cacheAgents records a machine's pane -> agent map from an agent list we already have.
func cacheAgents(machine string, al agentListResp) map[string]string {
	byID := make(map[string]string, len(al.Result.Agents))
	for _, a := range al.Result.Agents {
		byID[a.PaneID] = a.Agent
	}
	paneAgentCache.Lock()
	paneAgentCache.m[machine] = agentCache{at: time.Now(), byID: byID}
	paneAgentCache.Unlock()
	return byID
}

// SendKey sends a single verified control key to a pane.
// Allowed set is enforced here so the HTTP layer can't inject arbitrary tokens.
var allowedKeys = map[string]bool{
	"Enter": true, "Escape": true, "C-c": true,
	"Up": true, "Down": true, "Left": true, "Right": true,
	// No "Shift+Tab": herdr accepts the name but sends a plain \t, so it never cycles
	// the permission mode. Sending Escape,[,Z by hand doesn't work either - herdr writes
	// each key separately, so the agent sees ESC then a literal "[Z" rather than CSI Z.
	"Tab": true, "Backspace": true, "Space": true,
	"y": true, "n": true, "1": true, "2": true, "3": true, "4": true, "5": true,
	// Codex 0.166 keys (each verified against herdr 0.9 send-keys): F2 opens the warnings
	// panel, Ctrl+t the transcript pager, and q closes that pager. herdr spells control
	// keys "Ctrl+t" here - "C-t" is rejected, unlike the legacy "C-c" above.
	"F2": true, "Ctrl+t": true, "q": true,
}

func SendKey(machine, pane, key string) error {
	if !allowedKeys[key] {
		return fmt.Errorf("key not allowed: %q", key)
	}
	_, err := herdrOn(machine, "pane", "send-keys", pane, key)
	return err
}

// Rename updates every place herdr shows a name for a session: the workspace
// label (left-nav), the agent label, and the pane label (both shown on pane
// borders / the agents panel). It touches herdr only; RenameSession also renames
// the agent's own session, and namesync.go keeps herdr following later renames.
func Rename(machine, workspaceID, paneID, label string) error {
	label = strings.TrimSpace(label)
	if err := validateLabel(label); err != nil {
		return err
	}
	// Workspace label is the authoritative nav name; fail if it errors.
	if _, err := herdrOn(machine, "workspace", "rename", workspaceID, label); err != nil {
		return err
	}
	// Agent + pane labels are best-effort (a pane may have no live agent).
	if paneID != "" {
		_, _ = herdrOn(machine, "agent", "rename", paneID, herdrAgentName(label))
		_, _ = herdrOn(machine, "pane", "rename", paneID, label)
	}
	return nil
}

// herdrAgentName turns a label into a name `herdr agent rename` accepts: herdr 0.9 wants
// 1-32 of lowercase letters, digits, '-' and '_', starting with a letter. The workspace
// and pane keep the readable label; only the agent label is slugged.
func herdrAgentName(label string) string {
	s := hcName(label)
	if s == "" || s[0] < 'a' || s[0] > 'z' {
		s = "a-" + s
		if len(s) > 32 {
			s = s[:32]
		}
		s = strings.TrimRight(s, "-_")
	}
	return s
}

// CloseWorkspace tears down a workspace (kills the session).
func CloseWorkspace(machine, workspaceID string) error {
	_, err := herdrOn(machine, "workspace", "close", workspaceID)
	return err
}

// spawnAgents is every agent herd-spawn's -a accepts. Checked before the name becomes argv.
var spawnAgents = map[string]bool{"claude": true, "codex": true, "hermes": true, "muse": true}

// validSpawnAgent normalizes and checks an agent name from the phone ("" = claude).
func validSpawnAgent(agent string) (string, error) {
	if agent == "" {
		agent = "claude"
	}
	if !spawnAgents[agent] {
		return "", fmt.Errorf("unknown agent: %q", agent)
	}
	return agent, nil
}

// codexEfforts is the allowlist for the reasoning-effort passthrough, so the
// HTTP layer can only hand herd-spawn a known-good value (it becomes a shell token).
// It is the union of every level codex's model list has offered; the per-model subset
// comes from CodexModels, so this only needs a new entry when codex invents a level.
// Muse shares it: herd-spawn validates -e as low..ultra for every agent, so Muse's own
// extra levels (none, minimal) are dropped rather than offered and then rejected.
var codexEfforts = map[string]bool{"low": true, "medium": true, "high": true, "xhigh": true, "max": true, "ultra": true}

// CodexModel is one entry in the phone's Codex model dropdown.
type CodexModel struct {
	Slug          string   `json:"slug"`
	Name          string   `json:"name"`
	Efforts       []string `json:"efforts"`
	DefaultEffort string   `json:"default_effort"`
}

// codexFallbackModels is used only when codex's own cache is missing or unreadable.
var codexFallbackModels = []CodexModel{
	{Slug: "gpt-6.1-sol", Name: "GPT-6.1-Sol", Efforts: []string{"low", "medium", "high", "xhigh", "max"}, DefaultEffort: "medium"},
	{Slug: "gpt-6-luna", Name: "GPT-6-Luna", Efforts: []string{"low", "medium", "high", "xhigh", "max"}, DefaultEffort: "medium"},
}

// CodexModels lists the models codex itself would show in its /model picker. Codex
// refreshes ~/.codex/models_cache.json from OpenAI on its own, so reading it keeps the
// dropdown current with no herd-remote release. Hidden models are skipped; order is
// codex's own priority. Efforts are filtered through codexEfforts so the UI never
// offers a level the spawn path would reject.
func CodexModels() []CodexModel {
	home, err := os.UserHomeDir()
	if err != nil {
		return codexFallbackModels
	}
	raw, err := os.ReadFile(filepath.Join(home, ".codex", "models_cache.json"))
	if err != nil {
		return codexFallbackModels
	}
	var cache struct {
		Models []struct {
			Slug        string `json:"slug"`
			DisplayName string `json:"display_name"`
			Visibility  string `json:"visibility"`
			Priority    int    `json:"priority"`
			Default     string `json:"default_reasoning_level"`
			Levels      []struct {
				Effort string `json:"effort"`
			} `json:"supported_reasoning_levels"`
		} `json:"models"`
	}
	if json.Unmarshal(raw, &cache) != nil {
		return codexFallbackModels
	}
	sort.SliceStable(cache.Models, func(i, j int) bool { return cache.Models[i].Priority < cache.Models[j].Priority })
	var out []CodexModel
	for _, m := range cache.Models {
		if m.Visibility != "list" || !reModelSlug.MatchString(m.Slug) {
			continue
		}
		cm := CodexModel{Slug: m.Slug, Name: m.DisplayName, DefaultEffort: m.Default}
		for _, l := range m.Levels {
			if codexEfforts[l.Effort] {
				cm.Efforts = append(cm.Efforts, l.Effort)
			}
		}
		if cm.Name == "" {
			cm.Name = m.Slug
		}
		out = append(out, cm)
	}
	if len(out) == 0 {
		return codexFallbackModels
	}
	return out
}

// reModelSlug guards a model id before it becomes a herd-spawn -m shell token.
var reModelSlug = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// reSessionID guards a resume target before it becomes a herd-spawn -r shell token.
// Claude and muse ids are UUIDs and codex thread ids are UUID-ish (hex + dashes); hermes
// ids are timestamp-stamped like 20260824_155337_c0c98b, hence the underscore.
var reSessionID = regexp.MustCompile(`^[A-Za-z0-9_-]{8,64}$`)

// Spawn creates a new workspace in dir and launches the chosen agent, optionally
// seeded. agent is "claude" (default), "codex", "hermes" or "muse". name, when set, becomes the
// workspace label (herdr nav + this app's list) via herd-spawn's -l. effort is a
// codex-only reasoning-effort override (ignored for claude). resumeID, when set,
// resumes that existing session instead of starting fresh (model/effort are then the
// session's own, so they aren't re-sent).
//
// On a saved machine it runs that machine's own herd-spawn over ssh: herdr forwards API
// calls but not helper scripts, and herd-spawn has to check the folder and resolve the
// launcher on the box the agent will run on.
func Spawn(m Machine, dir, prompt, model, effort, agent, name, resumeID string, background bool) (string, error) {
	agent, err := validSpawnAgent(agent)
	if err != nil {
		return "", err
	}
	if resumeID != "" && !reSessionID.MatchString(resumeID) {
		return "", fmt.Errorf("bad resume id")
	}
	// A blank codex model is deliberate: codex then uses ~/.codex/config.toml's default,
	// same as a terminal launch.
	if model != "" && !reModelSlug.MatchString(model) {
		return "", fmt.Errorf("bad model: %q", model)
	}
	if effort != "" && !codexEfforts[effort] {
		return "", fmt.Errorf("unknown effort: %q", effort)
	}
	args := []string{"--classic", "-a", agent}
	if background {
		args = append(args, "-b")
	}
	if resumeID != "" {
		args = append(args, "-r", resumeID)
	} else {
		if model != "" {
			args = append(args, "-m", model)
		}
		// effort maps to codex's model_reasoning_effort, hermes' --reasoning and muse's
		// --reasoning-effort; claude has no launch-time equivalent, so never send it there.
		if effort != "" && agent != "claude" {
			args = append(args, "-e", effort)
		}
	}
	if name = strings.TrimSpace(name); name != "" {
		args = append(args, "-l", name)
	}
	// `--` stops flag parsing so a dir like "--list" is treated as a path, not an option.
	args = append(args, "--", dir)
	if prompt != "" {
		args = append(args, prompt)
	}
	if m.ID == "" {
		out, err := run(spawnBin, args...)
		return strings.TrimSpace(string(out)), err
	}
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = shellQuote(a)
	}
	// ssh's non-interactive shell skips ~/.profile, so name the binary by path.
	out, err := sshRun(m, cliTimout, "~/.local/bin/herd-spawn "+strings.Join(quoted, " "))
	return strings.TrimSpace(string(out)), err
}

// Folders lists candidate spawn targets: immediate + one-level-deep dirs under
// $HOME (skipping dotdirs and junk), so the phone UI can present a picker.
func Folders() ([]string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	skip := map[string]bool{
		"node_modules": true, ".git": true, "vendor": true,
		"AppData": true, "Android": true, "Downloads": true, "downloads": true,
	}
	var dirs []string
	add := func(p string) { dirs = append(dirs, p) }

	top, err := os.ReadDir(home)
	if err != nil {
		return nil, err
	}
	for _, e := range top {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") || skip[e.Name()] {
			continue
		}
		p := filepath.Join(home, e.Name())
		add(p)
		// one level deeper, so worktree/monorepo subdirs are reachable
		if sub, err := os.ReadDir(p); err == nil {
			for _, se := range sub {
				if !se.IsDir() || strings.HasPrefix(se.Name(), ".") || skip[se.Name()] {
					continue
				}
				add(filepath.Join(p, se.Name()))
			}
		}
	}
	sort.Strings(dirs)
	return dirs, nil
}

// remoteFoldersSh prints the remote $HOME, then the same two-level folder listing Folders
// builds locally (dotdirs pruned; the junk-name skip happens in Go), then one
// "agent:<name>" line per agent CLI found, so the spawn form can flag a missing one.
const remoteFoldersSh = `echo "$HOME"
find "$HOME" -mindepth 1 -maxdepth 2 -name '.*' -prune -o -mindepth 1 -maxdepth 2 -type d -print 2>/dev/null
for a in claude codex hermes muse; do
  if [ -x "$HOME/.local/bin/$a" ] || command -v "$a" >/dev/null 2>&1; then echo "agent:$a"; fi
done`

// RemoteFolders lists spawn targets on a saved machine, plus its home dir (for ~ display)
// and which agent CLIs it has.
func RemoteFolders(m Machine) (dirs []string, home string, agents []string, err error) {
	out, err := sshRun(m, 10*time.Second, remoteFoldersSh)
	if err != nil {
		return nil, "", nil, err
	}
	return parseRemoteFolders(m.Label, out)
}

// parseRemoteFolders reads remoteFoldersSh's output: home, folders, then agent lines.
func parseRemoteFolders(where string, out []byte) (dirs []string, home string, agents []string, err error) {
	skip := map[string]bool{
		"node_modules": true, "vendor": true,
		"AppData": true, "Android": true, "Downloads": true, "downloads": true,
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) == 0 || !strings.HasPrefix(lines[0], "/") {
		return nil, "", nil, fmt.Errorf("unexpected folder listing from %s", where)
	}
	home = lines[0]
	for _, l := range lines[1:] {
		switch {
		case strings.HasPrefix(l, "agent:"):
			agents = append(agents, strings.TrimPrefix(l, "agent:"))
		case strings.HasPrefix(l, home+"/"):
			rel := strings.Split(strings.TrimPrefix(l, home+"/"), "/")
			bad := false
			for _, part := range rel {
				if skip[part] {
					bad = true
				}
			}
			if !bad {
				dirs = append(dirs, l)
			}
		}
	}
	sort.Strings(dirs)
	return dirs, home, agents, nil
}

// --- session history (resume) ---
//
// Both agents persist every session to disk, so we can list resumable past sessions
// without touching either TUI:
//   claude: ~/.claude/projects/<encoded-cwd>/<uuid>.jsonl - the uuid IS the resume id;
//           name = last "custom-title" (/rename), else last "ai-title"; cwd = from the
//           transcript. (herdr's
//           agent_session.value for a live claude pane equals this uuid.)
//   codex:  ~/.codex/session_index.jsonl - a prebuilt {id, thread_name, updated_at}
//           index of named (interactive) threads. cwd isn't in it, so it comes from
//           the first line (session_meta) of the thread's rollout file.
//   hermes: ~/.hermes/state.db - a SQLite session store (id, title, cwd, last_activity_at).
//           Read through a python3 one-liner rather than a Go SQLite driver: this binary
//           has no module dependencies and the store is WAL-mode, so a hand-rolled reader
//           would miss anything still sitting in the -wal file.
//   muse:   ~/.local/share/muse/session-index.db - Muse's own SQLite session index
//           (session_id, title, workspace_root, last activity in microseconds). Read the
//           same way as hermes, for the same reasons.

// HistoryEntry is one resumable past session from an agent's on-disk store.
type HistoryEntry struct {
	Agent    string `json:"agent"`    // claude | codex | hermes | muse
	ID       string `json:"id"`       // resume target
	Name     string `json:"name"`     // custom-title or ai-title (claude) / thread_name (codex) / title (hermes)
	Prompt   string `json:"prompt"`   // claude's last prompt, so an untitled session still reads and searches
	Cwd      string `json:"cwd"`      // folder the session ran in; "" if unknown
	Modified int64  `json:"modified"` // unix seconds, for recency sort
}

// historyScanCap bounds how many of the most-recent claude transcripts we open to
// extract titles per request (each open is a file scan, so we cap the cost).
const historyScanCap = 80

// HistorySessions returns resumable past sessions from every agent, most-recent first.
// filter, when set (case-insensitive), matches on cwd, name, prompt or id. limit caps the
// returned list.
func HistorySessions(filter string, limit int) []HistoryEntry {
	if limit <= 0 {
		limit = 60
	}
	all := append(claudeHistory(), codexHistory()...)
	all = append(all, hermesHistory()...)
	all = append(all, museHistory()...)
	if filter = strings.ToLower(strings.TrimSpace(filter)); filter != "" {
		kept := all[:0]
		for _, e := range all {
			if strings.Contains(strings.ToLower(e.Cwd+" "+e.Name+" "+e.Prompt+" "+e.ID), filter) {
				kept = append(kept, e)
			}
		}
		all = kept
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].Modified > all[j].Modified })
	if len(all) > limit {
		all = all[:limit]
	}
	return all
}

// claudeHistory scans the most-recent transcripts under ~/.claude/projects.
func claudeHistory() []HistoryEntry {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	root := filepath.Join(home, ".claude", "projects")
	proj, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	type ref struct {
		path  string
		mtime time.Time
	}
	var refs []ref
	for _, pd := range proj {
		if !pd.IsDir() {
			continue
		}
		dir := filepath.Join(root, pd.Name())
		ents, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range ents {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
				continue
			}
			info, err := e.Info()
			if err != nil {
				continue
			}
			refs = append(refs, ref{filepath.Join(dir, e.Name()), info.ModTime()})
		}
	}
	// newest first, then only open the top N (title extraction is a per-file scan)
	sort.Slice(refs, func(i, j int) bool { return refs[i].mtime.After(refs[j].mtime) })
	if len(refs) > historyScanCap {
		refs = refs[:historyScanCap]
	}
	out := make([]HistoryEntry, 0, len(refs))
	for _, r := range refs {
		out = append(out, claudeEntry(r.path, r.mtime))
	}
	return out
}

func claudeEntry(path string, mtime time.Time) HistoryEntry {
	t := readClaudeTranscript(path)
	return HistoryEntry{
		Agent:    "claude",
		ID:       strings.TrimSuffix(filepath.Base(path), ".jsonl"),
		Name:     t.title(),
		Prompt:   t.lastPrompt,
		Cwd:      t.cwd,
		Modified: mtime.Unix(),
	}
}

// claudeTranscript is what the resume list needs from one claude transcript.
type claudeTranscript struct {
	customTitle string // last /rename; the user's own name wins over the generated one
	aiTitle     string // last generated title
	lastPrompt  string // most recent prompt, shown and searched when there is no title
	cwd         string // first recorded cwd
}

func (t claudeTranscript) title() string {
	if t.customTitle != "" {
		return t.customTitle
	}
	return t.aiTitle
}

// readClaudeTranscript scans a transcript line by line so a multi-MB file isn't held
// fully parsed in memory. Only lines that carry one of the wanted record types (or a cwd,
// until one is found) are decoded.
func readClaudeTranscript(path string) claudeTranscript {
	var t claudeTranscript
	f, err := os.Open(path)
	if err != nil {
		return t
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024) // attachment lines can be large
	for sc.Scan() {
		line := sc.Bytes()
		meta := bytes.Contains(line, []byte(`"custom-title"`)) ||
			bytes.Contains(line, []byte(`"ai-title"`)) ||
			bytes.Contains(line, []byte(`"last-prompt"`))
		if !meta && (t.cwd != "" || !bytes.Contains(line, []byte(`"cwd":`))) {
			continue
		}
		var rec struct {
			Type        string `json:"type"`
			CustomTitle string `json:"customTitle"`
			AiTitle     string `json:"aiTitle"`
			LastPrompt  string `json:"lastPrompt"`
			Cwd         string `json:"cwd"`
		}
		if json.Unmarshal(line, &rec) != nil {
			continue
		}
		switch {
		case rec.Type == "custom-title" && rec.CustomTitle != "":
			t.customTitle = rec.CustomTitle
		case rec.Type == "ai-title" && rec.AiTitle != "":
			t.aiTitle = rec.AiTitle
		case rec.Type == "last-prompt" && rec.LastPrompt != "":
			t.lastPrompt = clipPrompt(rec.LastPrompt)
		}
		if t.cwd == "" && rec.Cwd != "" {
			t.cwd = rec.Cwd
		}
	}
	return t
}

// clipPrompt collapses whitespace and trims a prompt to a list-row length.
func clipPrompt(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > 120 {
		s = strings.TrimSpace(string(r[:119])) + "..."
	}
	return s
}

// historyLookupCap bounds an id lookup; a short prefix can match many sessions.
const historyLookupCap = 50

// HistoryLookup finds past sessions whose id starts with id (a full id or a prefix of at
// least 8 characters), across every agent and with no recency cap, so a session older
// than the resume list's window can still be found by pasting its id.
func HistoryLookup(id string) []HistoryEntry {
	if !reSessionID.MatchString(id) {
		return nil
	}
	all := append(claudeLookup(id), codexLookup(id)...)
	all = append(all, hermesHistoryWith(id)...)
	all = append(all, museHistoryWith(id)...)
	sort.SliceStable(all, func(i, j int) bool { return all[i].Modified > all[j].Modified })
	if len(all) > historyLookupCap {
		all = all[:historyLookupCap]
	}
	return all
}

// claudeLookup globs every project folder for <prefix>*.jsonl. id has already passed
// reSessionID, so it holds no glob metacharacters.
func claudeLookup(id string) []HistoryEntry {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	matches, _ := filepath.Glob(filepath.Join(home, ".claude", "projects", "*", id+"*.jsonl"))
	if len(matches) > historyLookupCap {
		matches = matches[:historyLookupCap]
	}
	var out []HistoryEntry
	for _, p := range matches {
		info, err := os.Stat(p)
		if err != nil || info.IsDir() {
			continue
		}
		out = append(out, claudeEntry(p, info.ModTime()))
	}
	return out
}

// codexLookup matches named threads from the index plus unnamed ones that only have a
// rollout file.
func codexLookup(id string) []HistoryEntry {
	var out []HistoryEntry
	seen := map[string]bool{}
	for _, e := range codexHistory() {
		if strings.HasPrefix(e.ID, id) {
			out = append(out, e)
			seen[e.ID] = true
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return out
	}
	for tid, p := range codexRolloutPaths(filepath.Join(home, ".codex", "sessions")) {
		if seen[tid] || !strings.HasPrefix(tid, id) {
			continue
		}
		e := HistoryEntry{Agent: "codex", ID: tid, Cwd: codexCwd(tid, p)}
		if info, err := os.Stat(p); err == nil {
			e.Modified = info.ModTime().Unix()
		}
		out = append(out, e)
	}
	return out
}

// codexHistory reads the prebuilt ~/.codex/session_index.jsonl index.
func codexHistory() []HistoryEntry {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	f, err := os.Open(filepath.Join(home, ".codex", "session_index.jsonl"))
	if err != nil {
		return nil
	}
	defer f.Close()
	// The index is append-only: a thread renamed or touched later gets a second line, so
	// keep the last record per id.
	byID := map[string]int{}
	var out []HistoryEntry
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1*1024*1024)
	for sc.Scan() {
		var rec struct {
			ID         string `json:"id"`
			ThreadName string `json:"thread_name"`
			UpdatedAt  string `json:"updated_at"`
		}
		if json.Unmarshal(sc.Bytes(), &rec) != nil || rec.ID == "" {
			continue
		}
		var mod int64
		if t, err := time.Parse(time.RFC3339, rec.UpdatedAt); err == nil {
			mod = t.Unix()
		}
		e := HistoryEntry{Agent: "codex", ID: rec.ID, Name: rec.ThreadName, Modified: mod}
		if i, ok := byID[rec.ID]; ok {
			out[i] = e
			continue
		}
		byID[rec.ID] = len(out)
		out = append(out, e)
	}
	paths := codexRolloutPaths(filepath.Join(home, ".codex", "sessions"))
	for i := range out {
		p := paths[out[i].ID]
		out[i].Cwd = codexCwd(out[i].ID, p)
		// The index's updated_at is when the thread was named, not when it last ran, so a
		// session that worked for a day after naming sorted as stale and fell off the list.
		// The rollout file is appended every turn; its mtime is the real last activity.
		if info, err := os.Stat(p); p != "" && err == nil && info.ModTime().Unix() > out[i].Modified {
			out[i].Modified = info.ModTime().Unix()
		}
	}
	return out
}

// codexRolloutPaths maps thread id -> rollout file under ~/.codex/sessions/YYYY/MM/DD/.
// File names end in -<id>.jsonl, so this is a directory walk with no file reads.
func codexRolloutPaths(root string) map[string]string {
	paths := map[string]string{}
	matches, _ := filepath.Glob(filepath.Join(root, "*", "*", "*", "rollout-*.jsonl"))
	for _, p := range matches {
		base := strings.TrimSuffix(filepath.Base(p), ".jsonl")
		// rollout-2026-10-31T10-16-02-<uuid>: the id is the trailing 5 dash-groups.
		parts := strings.Split(base, "-")
		if len(parts) < 5 {
			continue
		}
		paths[strings.Join(parts[len(parts)-5:], "-")] = p
	}
	return paths
}

// codexCwdCache holds each thread's starting folder. A thread's cwd never changes, so an
// entry is good for the life of the process and each rollout header is read once.
var codexCwdCache = struct {
	sync.Mutex
	m map[string]string
}{m: map[string]string{}}

// codexCwd reads the cwd from a rollout's first line (the session_meta record). That
// line carries the full base instructions, so it can run to tens of KB.
func codexCwd(id, path string) string {
	codexCwdCache.Lock()
	cwd, ok := codexCwdCache.m[id]
	codexCwdCache.Unlock()
	if ok || path == "" {
		return cwd
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 64*1024)
	line, err := r.ReadBytes('\n')
	if err != nil && len(line) == 0 {
		return ""
	}
	var meta struct {
		Type    string `json:"type"`
		Payload struct {
			Cwd string `json:"cwd"`
		} `json:"payload"`
	}
	if json.Unmarshal(line, &meta) == nil && meta.Type == "session_meta" {
		cwd = meta.Payload.Cwd
	}
	codexCwdCache.Lock()
	codexCwdCache.m[id] = cwd
	codexCwdCache.Unlock()
	return cwd
}

// hermesStatePy dumps ~/.hermes/state.db's resumable sessions as JSON lines. An optional
// argv[1] keeps only ids starting with it (an id lookup).
//
// Archived/hidden rows and empty shells are skipped, as is source "tool" (hermes' own
// `sessions list` hides those too - they're subagent scratch, not something to resume).
// Source "cron" is skipped too: scheduled jobs start ~100 sessions a day, which pushed
// every Claude and Codex session out of the phone's 200-entry list.
// The read is read-only; the temp-copy fallback covers the case where SQLite refuses a
// read-only open because the WAL needs recovery and no hermes process is live to do it.
const hermesStatePy = `
import json, os, shutil, sqlite3, sys, tempfile

db = os.path.expanduser("~/.hermes/state.db")
if not os.path.exists(db):
    sys.exit(0)

prefix = sys.argv[1] if len(sys.argv) > 1 else ""

Q = ("select id, coalesce(title, ''), coalesce(cwd, ''), "
     "coalesce(last_activity_at, started_at, 0) from sessions "
     "where coalesce(archived, 0) = 0 and coalesce(hidden, 0) = 0 "
     "and coalesce(message_count, 0) > 0 and coalesce(source, '') not in ('tool', 'cron') "
     "and substr(id, 1, ?) = ? "
     "order by 4 desc limit 200")

def rows(path, readonly=True):
    uri = "file:%s%s" % (path, "?mode=ro" if readonly else "")
    con = sqlite3.connect(uri, uri=True, timeout=2)
    try:
        return con.execute(Q, (len(prefix), prefix)).fetchall()
    finally:
        con.close()

try:
    found = rows(db)
except Exception:
    tmp = tempfile.mkdtemp()
    try:
        for ext in ("", "-wal", "-shm"):
            if os.path.exists(db + ext):
                shutil.copy2(db + ext, os.path.join(tmp, "state.db" + ext))
        found = rows(os.path.join(tmp, "state.db"), readonly=False)
    finally:
        shutil.rmtree(tmp, ignore_errors=True)

for sid, title, cwd, ts in found:
    print(json.dumps({"id": sid, "title": title, "cwd": cwd, "modified": int(ts or 0)}))
`

// hermesHistory lists resumable hermes sessions. Best-effort: any failure (no hermes
// installed, no python3, unreadable store) yields no hermes entries rather than an error,
// same as the other two readers.
func hermesHistory() []HistoryEntry { return hermesHistoryWith("") }

// hermesHistoryWith is hermesHistory limited to ids starting with prefix ("" for all).
func hermesHistoryWith(prefix string) []HistoryEntry {
	out, err := run("python3", "-c", hermesStatePy, prefix)
	if err != nil {
		return nil
	}
	return parseHistoryLines("hermes", out)
}

// parseHistoryLines turns the JSON lines a history helper script prints
// ({"id","title","cwd","modified"}) into entries for one agent. Lines without an id,
// or that don't parse, are skipped.
func parseHistoryLines(agent string, out []byte) []HistoryEntry {
	var entries []HistoryEntry
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 0, 64*1024), 1*1024*1024)
	for sc.Scan() {
		var rec struct {
			ID       string `json:"id"`
			Title    string `json:"title"`
			Cwd      string `json:"cwd"`
			Modified int64  `json:"modified"`
		}
		if json.Unmarshal(sc.Bytes(), &rec) != nil || rec.ID == "" {
			continue
		}
		entries = append(entries, HistoryEntry{
			Agent: agent, ID: rec.ID, Name: rec.Title, Cwd: rec.Cwd, Modified: rec.Modified,
		})
	}
	return entries
}

// museIndexPy dumps Muse's session index as the same JSON lines hermesStatePy prints.
// argv[1] is the database path; an optional argv[2] keeps only ids starting with it.
//
// Muse names every session (session_name, or the logged name like "lemon-photon") and
// titles it with a generated description or, until one exists, the first prompt. The
// list shows "name: title" so two sessions that started with the same prompt still read
// apart. Rows with no prompts are empty shells, and forks or subagent sessions
// (msp_kind other than root, or spawned by a parent) are not something to resume from the
// phone. Columns are checked first, so an older or newer index that lacks one of the
// optional columns still lists. Times are microseconds. Read-only, with the same temp-copy
// fallback as hermes for a WAL that needs recovery.
const museIndexPy = `
import json, os, shutil, sqlite3, sys, tempfile

db = sys.argv[1]
prefix = sys.argv[2] if len(sys.argv) > 2 else ""
if not os.path.exists(db):
    sys.exit(0)

def query(cols):
    def first(*names):
        have = [n for n in names if n in cols]
        if not have:
            return "''"
        return "coalesce(" + ", ".join("nullif(%s, '')" % n for n in have) + ", '')"
    def num(*names):
        have = [n for n in names if n in cols]
        return "coalesce(" + ", ".join(have + ["0"]) + ")"
    where = ["substr(session_id, 1, ?) = ?"]
    if "prompt_count" in cols:
        where.append("coalesce(prompt_count, 0) > 0")
    if "msp_kind" in cols:
        where.append("coalesce(msp_kind, 'root') = 'root'")
    if "msp_spawned_by_parent_session_id" in cols:
        where.append("msp_spawned_by_parent_session_id is null")
    return ("select session_id, %s, %s, %s, %s from sessions where %s order by 5 desc limit 200" % (
        first("session_name", "logged_session_name"),
        first("effective_long_title", "title", "first_user_prompt"),
        first("workspace_root"),
        num("msp_last_activity_at_us", "updated_at_us", "created_at_us"),
        " and ".join(where)))

def rows(path, readonly=True):
    uri = "file:%s%s" % (path, "?mode=ro" if readonly else "")
    con = sqlite3.connect(uri, uri=True, timeout=2)
    try:
        cols = {r[1] for r in con.execute("pragma table_info(sessions)")}
        if "session_id" not in cols:
            return []
        return con.execute(query(cols), (len(prefix), prefix)).fetchall()
    finally:
        con.close()

try:
    found = rows(db)
except Exception:
    tmp = tempfile.mkdtemp()
    try:
        for ext in ("", "-wal", "-shm"):
            if os.path.exists(db + ext):
                shutil.copy2(db + ext, os.path.join(tmp, "index.db" + ext))
        found = rows(os.path.join(tmp, "index.db"), readonly=False)
    finally:
        shutil.rmtree(tmp, ignore_errors=True)

for sid, name, title, cwd, ts in found:
    title = " ".join(title.split())
    if len(title) > 90:
        title = title[:89].rstrip() + "..."
    label = "%s: %s" % (name, title) if name and title else (name or title)
    print(json.dumps({"id": sid, "title": label, "cwd": cwd, "modified": int(ts or 0) // 1000000}))
`

// museDataDir is where Muse keeps its index and model catalog: $XDG_DATA_HOME/muse,
// else ~/.local/share/muse.
func museDataDir() string {
	if d := os.Getenv("XDG_DATA_HOME"); d != "" {
		return filepath.Join(d, "muse")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".local", "share", "muse")
}

// museHistory lists resumable Muse sessions. Best-effort like hermesHistory: no Muse, no
// python3 or an unreadable index yields no entries. Resume runs `herd-spawn -a muse -r
// <uuid>`, which becomes `muse resume <uuid>`.
func museHistory() []HistoryEntry { return museHistoryWith("") }

// museHistoryWith is museHistory limited to ids starting with prefix ("" for all).
func museHistoryWith(prefix string) []HistoryEntry {
	dir := museDataDir()
	if dir == "" {
		return nil
	}
	return museHistoryAtWith(filepath.Join(dir, "session-index.db"), prefix)
}

func museHistoryAt(db string) []HistoryEntry { return museHistoryAtWith(db, "") }

func museHistoryAtWith(db, prefix string) []HistoryEntry {
	if _, err := os.Stat(db); err != nil {
		return nil
	}
	out, err := run("python3", "-c", museIndexPy, db, prefix)
	if err != nil {
		return nil
	}
	entries := parseHistoryLines("muse", out)
	kept := entries[:0]
	for _, e := range entries {
		if reSessionID.MatchString(e.ID) { // never offer a row the spawn path would refuse
			kept = append(kept, e)
		}
	}
	return kept
}

// MuseModel is one entry in the phone's Muse model dropdown. Same shape as CodexModel.
type MuseModel = CodexModel

// museFallbackModels is used only when Muse's model catalog is missing or unreadable.
var museFallbackModels = []MuseModel{
	{Slug: "muse-spark-1.3", Name: "muse-spark-1.3", Efforts: []string{"low", "medium", "high", "xhigh", "max"}},
	{Slug: "muse-wonder-1.0", Name: "muse-wonder-1.0", Efforts: []string{"low", "medium", "high", "xhigh", "max"}},
}

// effortOrder sorts effort levels the way a picker should show them; Muse's catalog
// lists them alphabetically.
var effortOrder = map[string]int{"low": 1, "medium": 2, "high": 3, "xhigh": 4, "max": 5, "ultra": 6}

// MuseModels lists the visible models in Muse's own model catalog
// (<muse data>/model-catalog/*.json, refreshed by Muse itself), so new Muse models show up
// without a herd-remote release. Efforts are filtered through codexEfforts so the phone
// never offers a level herd-spawn would reject.
func MuseModels() []MuseModel {
	dir := museDataDir()
	if dir == "" {
		return museFallbackModels
	}
	files, _ := filepath.Glob(filepath.Join(dir, "model-catalog", "*.json"))
	sort.Strings(files)
	var raws [][]byte
	for _, f := range files {
		if b, err := os.ReadFile(f); err == nil {
			raws = append(raws, b)
		}
	}
	if out := parseMuseCatalogs(raws); len(out) > 0 {
		return out
	}
	return museFallbackModels
}

// parseMuseCatalogs merges catalog files: visible rows only, first occurrence of a model
// id wins, the catalog's default model first.
func parseMuseCatalogs(raws [][]byte) []MuseModel {
	type row struct {
		ModelID    string `json:"model_id"`
		Label      string `json:"display_label"`
		Visibility string `json:"visibility"`
		IsDefault  bool   `json:"is_default"`
		Variants   []struct {
			Tier string `json:"tier"`
		} `json:"reasoning_effort_variants"`
	}
	seen := map[string]bool{}
	var out []MuseModel
	defaultIdx := -1
	for _, raw := range raws {
		var cat struct {
			Rows []row `json:"rows"`
		}
		if json.Unmarshal(raw, &cat) != nil {
			continue
		}
		for _, r := range cat.Rows {
			if r.Visibility != "visible" || seen[r.ModelID] || !reModelSlug.MatchString(r.ModelID) {
				continue
			}
			seen[r.ModelID] = true
			m := MuseModel{Slug: r.ModelID, Name: r.Label}
			if m.Name == "" {
				m.Name = r.ModelID
			}
			for _, v := range r.Variants {
				if codexEfforts[v.Tier] {
					m.Efforts = append(m.Efforts, v.Tier)
				}
			}
			sort.SliceStable(m.Efforts, func(i, j int) bool { return effortOrder[m.Efforts[i]] < effortOrder[m.Efforts[j]] })
			if r.IsDefault && defaultIdx < 0 {
				defaultIdx = len(out)
			}
			out = append(out, m)
		}
	}
	if defaultIdx > 0 {
		d := out[defaultIdx]
		out = append(out[:defaultIdx], out[defaultIdx+1:]...)
		out = append([]MuseModel{d}, out...)
	}
	return out
}
