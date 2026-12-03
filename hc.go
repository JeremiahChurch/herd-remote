package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// hc.go is the herdr-core backend: the `hc` CLI (0.1.22) that the Herdr desktop app
// runs on. Both backends run side by side; every session carries Backend "herdr"
// (herdr classic, herdr.go) or "hc" (this file).
//
// hc addresses a terminal as `t7` on this machine and `machine/t7` on a connected
// machine, so the address alone routes a call: hc sessions never use ?machine=.
//
// Facts checked against hc 0.1.22 that shape this file:
//   - `hc ls --json` is a short summary without titles; the full Terminal objects come
//     from the JSON-RPC `terminal.list` over `hc connect`.
//   - Errors print {"error":{"kind","message"}} on stdout with a non-zero exit.
//   - `hc read` is plain text (no ANSI). Reading history of a full-screen app scrolls it
//     and restores its view, so reads here take the screen only and never scroll the
//     program under someone typing in the desktop app.
//   - A terminal started with `hc run` stays hidden in the desktop app unless it carries
//     a `herdr.space=<id>` label; a fresh id makes the app open a new space for it.
//   - `hc keys` encodes keys for the program's keyboard mode, so shift+tab arrives as a
//     real back-tab (herdr classic sends a plain tab).

const hcBin = "hc"

// hcEnabled is false when HERD_REMOTE_HC=0: the herdr-core backend is then left out.
func hcEnabled() bool { return os.Getenv("HERD_REMOTE_HC") != "0" }

var (
	// reHcAddr guards an hc terminal address before it becomes argv: `t7`, `t1b`, or
	// `machine/t7`. It can never start with '-'.
	reHcAddr = regexp.MustCompile(`^(?:[A-Za-z0-9][A-Za-z0-9._-]{0,63}/)?t[0-9][0-9a-z]{0,15}$`)
	// reHcMachine guards an hc machine name (`jc-devbox`, `shop`).
	reHcMachine = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
)

// hcError is an error hc reported in its JSON envelope.
type hcError struct {
	Kind    string
	Message string
}

func (e *hcError) Error() string { return "hc: " + e.Message }

// hcRun runs an hc command and returns its stdout. A failure carries hc's own message.
func hcRun(timeout time.Duration, args ...string) ([]byte, error) {
	return hcRunIn(timeout, nil, args...)
}

func hcRunIn(timeout time.Duration, stdin []byte, args ...string) ([]byte, error) {
	ctx, cancel := contextWithTimeout(timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, hcBin, args...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	out := stdout.Bytes()
	if err == nil {
		return out, nil
	}
	var env struct {
		Error *struct {
			Kind    string `json:"kind"`
			Message string `json:"message"`
		} `json:"error"`
	}
	// Most commands print the error envelope on stdout; `run` prints it on stderr.
	for _, b := range [][]byte{out, stderr.Bytes()} {
		env.Error = nil
		if json.Unmarshal(bytes.TrimSpace(b), &env) == nil && env.Error != nil {
			return out, &hcError{Kind: env.Error.Kind, Message: env.Error.Message}
		}
	}
	if ctx.Err() != nil {
		return out, fmt.Errorf("hc %s: timed out", args[0])
	}
	msg := strings.TrimSpace(stderr.String())
	if msg == "" {
		msg = err.Error()
	}
	return out, fmt.Errorf("hc %s: %s", args[0], msg)
}

// hcErrKind reports the kind of an hc error ("" for any other error).
func hcErrKind(err error) string {
	var he *hcError
	if errors.As(err, &he) {
		return he.Kind
	}
	return ""
}

// hcRPC makes one JSON-RPC call over `hc connect` and decodes its result into v.
func hcRPC(timeout time.Duration, method string, params interface{}, v interface{}) error {
	req, err := json.Marshal(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		return err
	}
	out, err := hcRunIn(timeout, append(req, '\n'), "connect")
	if err != nil && len(out) == 0 {
		return err
	}
	for _, line := range bytes.Split(out, []byte("\n")) {
		var resp struct {
			ID     json.RawMessage `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(line, &resp) != nil || string(resp.ID) != "1" {
			continue
		}
		if resp.Error != nil {
			return fmt.Errorf("hc %s: %s", method, resp.Error.Message)
		}
		return json.Unmarshal(resp.Result, v)
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("hc %s: no answer", method)
}

// hcStatus is a program's own word for what it is doing (OSC 7501).
type hcStatus struct {
	App   string `json:"app"`
	State string `json:"state"` // idle, working, done, blocked or error
	Msg   string `json:"msg"`
	Kind  string `json:"kind"`
}

// hcTerminal is the part of hc's Terminal object this app uses.
type hcTerminal struct {
	Address    string            `json:"address"`
	Cwd        string            `json:"cwd"`
	Name       *string           `json:"name"`
	State      string            `json:"state"` // live or finished
	Status     *hcStatus         `json:"status"`
	StatusMs   *int64            `json:"status_ms"`
	Title      string            `json:"title"`
	Turn       int64             `json:"turn"`
	Labels     map[string]string `json:"labels"`
	Foreground *struct {
		Name string `json:"name"`
		Cwd  string `json:"cwd"`
	} `json:"foreground"`
}

type hcMachineView struct {
	Name  string `json:"name"`
	Host  string `json:"host"`
	State string `json:"state"` // connecting, connected, needs_login or unreachable
}

// hcShells are foreground programs that mean "no agent here": the agent exited and the
// terminal fell back to its shell.
var hcShells = map[string]bool{"bash": true, "sh": true, "zsh": true, "fish": true, "dash": true, "ksh": true, "nu": true, "pwsh": true}

// hcKnownAgents are agent programs recognised by name when they never sent a status.
var hcKnownAgents = map[string]bool{"claude": true, "codex": true, "hermes": true, "muse": true, "pi": true}

// hcAgent names the agent running in a terminal, or "" when none is: the program's own
// status app (Claude reports "claude-code"), else a known agent's process name. A
// terminal whose foreground went back to its shell has no agent, whatever its last
// status said.
func hcAgent(t hcTerminal) string {
	if t.State != "live" || t.Foreground == nil || hcShells[t.Foreground.Name] {
		return ""
	}
	if t.Status != nil && t.Status.App != "" {
		a := strings.ToLower(t.Status.App)
		if a == "claude-code" {
			return "claude"
		}
		return a
	}
	if hcKnownAgents[t.Foreground.Name] {
		return t.Foreground.Name
	}
	return ""
}

// hcLabelName is the label the phone's rename and spawn set, so the list can show the
// chosen name before the agent's own title catches up.
const hcLabelName = "herd.name"

// hcSession turns a terminal into the phone's session view. ok is false for a terminal
// with no agent in it.
func hcSession(t hcTerminal) (Session, bool) {
	agent := hcAgent(t)
	if agent == "" || !reHcAddr.MatchString(t.Address) {
		return Session{}, false
	}
	machine, _ := hcSplit(t.Address)
	cwd := t.Cwd
	if t.Foreground != nil && t.Foreground.Cwd != "" {
		cwd = t.Foreground.Cwd
	}
	status := "unknown"
	if t.Status != nil && t.Status.State != "" {
		status = t.Status.State
	}
	name := ""
	if t.Name != nil {
		name = *t.Name
	}
	s := Session{
		Backend:      "hc",
		Machine:      machine,
		MachineLabel: machine,
		WorkspaceID:  t.Address,
		PaneID:       t.Address,
		Name:         name,
		Agent:        agent,
		Status:       status,
		Cwd:          cwd,
		Number:       hcNumber(t.Address),
		Title:        agentTitle(agent, t.Title, cwd),
	}
	if t.StatusMs != nil {
		s.StateSeq = *t.StatusMs
	}
	if t.Status != nil {
		s.StatusMsg = t.Status.Msg
	}
	// The agent's own session name (its terminal title) wins, as it tracks a /rename
	// made inside the agent; then the phone's chosen name, the hc name, the desktop
	// app's place for it ("compliance / 1") and the folder.
	for _, cand := range []string{syncName(s), t.Labels[hcLabelName], name, t.Labels["where"], filepath.Base(cwd)} {
		if cand != "" {
			s.Label = cand
			break
		}
	}
	return s, true
}

// hcSplit splits an address into its machine ("" = this machine) and terminal id.
func hcSplit(addr string) (machine, id string) {
	if i := strings.LastIndex(addr, "/"); i >= 0 {
		return addr[:i], addr[i+1:]
	}
	return "", addr
}

func hcMachineOf(addr string) string {
	m, _ := hcSplit(addr)
	return m
}

// hcNumber is the terminal's number (t12 -> 12), a stable creation order for sorting.
func hcNumber(addr string) int {
	_, id := hcSplit(addr)
	digits := strings.TrimPrefix(id, "t")
	end := 0
	for end < len(digits) && digits[end] >= '0' && digits[end] <= '9' {
		end++
	}
	n, _ := strconv.Atoi(digits[:end])
	return n
}

// hcList returns every terminal here and on connected machines, plus the machines.
func hcList(timeout time.Duration) ([]hcTerminal, []hcMachineView, error) {
	var res struct {
		Terminals []hcTerminal    `json:"terminals"`
		Machines  []hcMachineView `json:"machines"`
	}
	if err := hcRPC(timeout, "terminal.list", map[string]interface{}{}, &res); err != nil {
		return nil, nil, err
	}
	return res.Terminals, res.Machines, nil
}

// ListHCSessions lists the agent terminals on herdr-core. Machines that are not
// connected come back as statuses with an error, like an unreachable herdr machine.
func ListHCSessions(timeout time.Duration) ([]Session, []MachineStatus, error) {
	terms, machines, err := hcList(timeout)
	if err != nil {
		return nil, nil, err
	}
	hcMachinesCache.store(machines)
	out := make([]Session, 0, len(terms))
	for _, t := range terms {
		if s, ok := hcSession(t); ok {
			out = append(out, s)
		}
	}
	var statuses []MachineStatus
	for _, m := range machines {
		st := MachineStatus{ID: "hc:" + m.Name, Label: m.Name + " (herdr-core)"}
		if m.State != "connected" {
			st.Error = m.State
		}
		statuses = append(statuses, st)
	}
	return out, statuses, nil
}

// --- machines (spawn targets) ---

// HCMachine is a connected herdr-core machine the phone can spawn on.
type HCMachine struct {
	Name  string `json:"name"`
	Host  string `json:"host"`
	State string `json:"state"`
}

var hcMachinesCache = &hcMachineCache{}

type hcMachineCache struct {
	sync.Mutex
	at   time.Time
	list []HCMachine
}

func (c *hcMachineCache) store(ms []hcMachineView) {
	list := make([]HCMachine, 0, len(ms))
	for _, m := range ms {
		if reHcMachine.MatchString(m.Name) {
			list = append(list, HCMachine{Name: m.Name, Host: m.Host, State: m.State})
		}
	}
	c.Lock()
	c.at, c.list = time.Now(), list
	c.Unlock()
}

// HCMachines lists herdr-core's added machines. Cached briefly, since it sits in front
// of folder listing and spawn for name validation.
func HCMachines() []HCMachine {
	c := hcMachinesCache
	c.Lock()
	if c.list != nil && time.Since(c.at) < 30*time.Second {
		l := c.list
		c.Unlock()
		return l
	}
	c.Unlock()
	if !hcEnabled() {
		return []HCMachine{}
	}
	out, err := hcRun(cliTimout, "machine", "ls", "--json")
	var res struct {
		Machines []hcMachineView `json:"machines"`
	}
	if err != nil || json.Unmarshal(out, &res) != nil {
		return []HCMachine{}
	}
	c.store(res.Machines)
	c.Lock()
	defer c.Unlock()
	return c.list
}

// lookupHCMachine checks a machine name from the phone ("" = this machine).
func lookupHCMachine(name string) error {
	if name == "" {
		return nil
	}
	for _, m := range HCMachines() {
		if m.Name == name {
			return nil
		}
	}
	return fmt.Errorf("unknown herdr-core machine: %q", name)
}

// HCRemoteFolders lists spawn targets on a herdr-core machine through `hc exec`, with
// the same listing script and filtering as RemoteFolders.
func HCRemoteFolders(machine string) (dirs []string, home string, agents []string, err error) {
	out, err := hcRun(10*time.Second, "exec", "--on", machine, "--", "sh", "-c", remoteFoldersSh)
	if err != nil {
		return nil, "", nil, err
	}
	return parseRemoteFolders(machine, out)
}

// --- session actions ---

// HCRead returns a terminal's screen as plain text. Screen only: see the file comment.
func HCRead(addr string) (string, error) {
	out, err := hcRun(cliTimout, "read", "--json", "--", addr)
	if err != nil {
		return "", err
	}
	var r struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(out, &r); err != nil {
		return "", fmt.Errorf("parse hc read: %w", err)
	}
	return r.Text, nil
}

// HCSendPrompt pastes text and presses Enter. --force types even when the program is
// blocked: the phone user is looking at the dialog and chose to answer it. hc itself
// still holds the text while someone has an unsent draft in the desktop app.
func HCSendPrompt(addr, text string) error {
	_, err := hcRun(cliTimout, "send", "--force", "--", addr, text)
	return err
}

// hcKeyNames maps the phone's key tokens (the herdr classic names in allowedKeys) to
// hc's key names. Each was checked against hc 0.1.22 by reading back the bytes a raw
// terminal received. Anything not in this map is refused.
var hcKeyNames = map[string]string{
	"Enter": "enter", "Escape": "esc", "C-c": "ctrl+c",
	"Up": "up", "Down": "down", "Left": "left", "Right": "right",
	"Tab": "tab", "Backspace": "backspace", "Space": "space",
	"y": "y", "n": "n", "1": "1", "2": "2", "3": "3", "4": "4", "5": "5",
	"F2": "f2", "Ctrl+t": "ctrl+t", "q": "q",
	// hc sends ESC [ Z in one write, so this cycles Claude's permission mode. herdr
	// classic cannot (see allowedKeys), so this key is hc only.
	"Shift+Tab": "shift+tab",
}

func HCSendKey(addr, key string) error {
	name, ok := hcKeyNames[key]
	if !ok {
		return fmt.Errorf("key not allowed: %q", key)
	}
	_, err := hcRun(cliTimout, "keys", "--", addr, name)
	return err
}

// hcGet reads one terminal.
func hcGet(timeout time.Duration, addr string) (hcTerminal, error) {
	var t hcTerminal
	out, err := hcRun(timeout, "get", "--json", "--", addr)
	if err != nil {
		return t, err
	}
	if err := json.Unmarshal(out, &t); err != nil {
		return t, fmt.Errorf("parse hc get: %w", err)
	}
	return t, nil
}

// HCRename renames a herdr-core session: it types the agent's own rename command, like
// RenameSession does on herdr classic, so the name lives in the session and in the
// desktop app's tab (which shows the agent's title), and sets the herd.name label so
// this list shows the name at once. A busy agent is refused. Returns the agent renamed.
func HCRename(addr, label string) (string, error) {
	label = strings.TrimSpace(label)
	if err := validateLabel(label); err != nil {
		return "", err
	}
	t, err := hcGet(agentLookupTimeout, addr)
	if err != nil {
		return "", fmt.Errorf("could not read the session's agent: %w", err)
	}
	agent := hcAgent(t)
	if cmd := renameCommands[agent]; cmd != "" {
		status := ""
		if t.Status != nil {
			status = t.Status.State
		}
		if status != "idle" && status != "done" {
			return "", errBusy
		}
		mu := paneLock("hc/" + addr)
		if !lockWithin(mu, agentLookupTimeout) {
			return "", errRenameRunning
		}
		// The rename runs as a short turn; its finish is not news.
		quiet := Session{Backend: "hc", Machine: hcMachineOf(addr), PaneID: addr}
		quietNextFinish(quiet)
		// No --force: if the agent turned blocked since the check, hc refuses rather
		// than answer its dialog with the rename command.
		_, err := hcRun(cliTimout, "send", "--", addr, cmd+" "+label)
		mu.Unlock()
		if err != nil {
			unquiet(quiet)
			return "", err
		}
	}
	if _, err := hcRun(cliTimout, "label", "--", addr, hcLabelName+"="+label); err != nil {
		if agent != "" && renameCommands[agent] != "" {
			return agent, errLabelsPending{err}
		}
		return "", err
	}
	return agent, nil
}

// HCClose ends a terminal's program and removes the terminal. A terminal that already
// finished is just removed.
func HCClose(addr string) error {
	if _, err := hcRun(cliTimout, "kill", "--", addr); err != nil && hcErrKind(err) != "finished" {
		return err
	}
	var err error
	for i := 0; i < 5; i++ {
		if _, err = hcRun(cliTimout, "rm", "--", addr); err == nil || hcErrKind(err) == "not_found" {
			return nil
		}
		time.Sleep(300 * time.Millisecond) // kill escalates; give the program a moment to go
	}
	return err
}

// --- spawn ---

// hcSpawnAgents are the agents a herdr-core spawn can start. Hermes and Muse launch
// through herd-spawn on herdr classic.
var hcSpawnAgents = map[string]bool{"claude": true, "codex": true}

// hcLauncher is the desktop app's own agent launcher (copied from the argv of a tab it
// started): it runs the program in the user's login, interactive shell, so the shell's
// PATH and setup apply (the core's own PATH lacks ~/.local/bin and ~/.npm-global/bin),
// and leaves that shell open when the agent exits, like a tab opened in the app.
// Arguments pass through "$@", so nothing in them is ever shell-parsed.
const hcLauncher = `shell=${SHELL:-/bin/sh}
case "${shell##*/}" in
  fish) exec "$shell" -lic 'command $argv[2..]; exec $argv[1] -li' "$shell" "$@" ;;
  sh|bash|zsh|dash|ksh) exec "$shell" -lic '"$@"; exec "$0" -li' "$shell" "$@" ;;
  *) exec sh -c '"$@"; exec "${SHELL:-sh}" -i' sh "$@" ;;
esac`

// hcAgentArgv builds the agent's command line. Shell aliases (ccd, codexd) are not
// available to hc, so these are the explicit commands those aliases stand for.
func hcAgentArgv(agent, model, effort, name, resumeID, prompt string) ([]string, error) {
	if model != "" && !reModelSlug.MatchString(model) {
		return nil, fmt.Errorf("bad model: %q", model)
	}
	if effort != "" && !codexEfforts[effort] {
		return nil, fmt.Errorf("unknown effort: %q", effort)
	}
	if resumeID != "" && !reSessionID.MatchString(resumeID) {
		return nil, fmt.Errorf("bad resume id")
	}
	var argv []string
	switch agent {
	case "claude":
		argv = []string{"claude", "--dangerously-skip-permissions"}
		if resumeID != "" {
			argv = append(argv, "--resume", resumeID)
		} else {
			if model != "" {
				argv = append(argv, "--model", model)
			}
			if name != "" {
				argv = append(argv, "--name", name) // Claude's own session name
			}
		}
	case "codex":
		argv = []string{"codex", "--yolo", "--remote", "unix://"} // shared daemon, so herd-msg can deliver mail
		if resumeID != "" {
			argv = append(argv, "resume", resumeID)
		} else {
			if model != "" {
				argv = append(argv, "-m", model)
			}
			if effort != "" {
				argv = append(argv, "-c", "model_reasoning_effort="+effort)
			}
		}
	default:
		return nil, fmt.Errorf("herdr-core spawns claude or codex; use herdr classic for %s", agent)
	}
	if prompt != "" {
		// A prompt starting with '-' would read as a flag; "--" ends the options first.
		argv = append(argv, "--", prompt)
	}
	return argv, nil
}

// reHcNameStrip matches runs of characters hc names may not hold.
var reHcNameStrip = regexp.MustCompile(`[^a-z0-9_-]+`)

// hcName turns a phone label into an hc terminal name: 1-32 of a-z 0-9 - _.
func hcName(label string) string {
	s := strings.Trim(reHcNameStrip.ReplaceAllString(strings.ToLower(label), "-"), "-_")
	if len(s) > 32 {
		s = strings.Trim(s[:32], "-_")
	}
	return s
}

// uniqueHCName returns base, or base-2, base-3... when a live terminal on that machine
// already has the name (hc names are unique among live terminals).
func uniqueHCName(base, machine string, terms []hcTerminal) string {
	if base == "" {
		return ""
	}
	taken := map[string]bool{}
	for _, t := range terms {
		if m, _ := hcSplit(t.Address); m == machine && t.Name != nil && t.State == "live" {
			taken[*t.Name] = true
		}
	}
	name := base
	for i := 2; taken[name] && i < 100; i++ {
		suffix := "-" + strconv.Itoa(i)
		b := base
		if len(b)+len(suffix) > 32 {
			b = strings.Trim(b[:32-len(suffix)], "-_")
		}
		name = b + suffix
	}
	return name
}

// newSpaceID makes a fresh desktop-app space id. A terminal labelled with an id the app
// has not seen gets a new space of its own, named after its folder.
func newSpaceID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "sp" + hex.EncodeToString(b), nil
}

// hcHomeCache remembers each machine's home folder for ~ in a typed path.
var hcHomeCache sync.Map

func hcHome(machine string) (string, error) {
	if machine == "" {
		return os.UserHomeDir()
	}
	if h, ok := hcHomeCache.Load(machine); ok {
		return h.(string), nil
	}
	out, err := hcRun(10*time.Second, "exec", "--on", machine, "--", "sh", "-c", `echo "$HOME"`)
	if err != nil {
		return "", err
	}
	h := strings.TrimSpace(string(out))
	if !strings.HasPrefix(h, "/") {
		return "", fmt.Errorf("could not read the home folder on %s", machine)
	}
	hcHomeCache.Store(machine, h)
	return h, nil
}

// hcDir resolves a folder from the phone to an absolute path on the target machine.
func hcDir(machine, dir string) (string, error) {
	dir = strings.TrimSpace(dir)
	if dir == "~" || strings.HasPrefix(dir, "~/") {
		home, err := hcHome(machine)
		if err != nil {
			return "", err
		}
		dir = home + strings.TrimPrefix(dir, "~")
	}
	if !strings.HasPrefix(dir, "/") || strings.ContainsRune(dir, 0) {
		return "", fmt.Errorf("folder must be an absolute path or start with ~")
	}
	return filepath.Clean(dir), nil
}

// HCSpawn starts an agent in a new herdr-core terminal and returns its address. The
// terminal gets a fresh desktop-app space so it shows in the Herdr window, a name from
// the label, and the label itself for this list.
func HCSpawn(machine, dir, prompt, model, effort, agent, label, resumeID string) (string, error) {
	if agent == "" {
		agent = "claude"
	}
	if !hcSpawnAgents[agent] {
		return "", fmt.Errorf("herdr-core spawns claude or codex; pick herdr classic for %s", agent)
	}
	if err := lookupHCMachine(machine); err != nil {
		return "", err
	}
	argv, err := hcAgentArgv(agent, model, effort, label, resumeID, prompt)
	if err != nil {
		return "", err
	}
	cwd, err := hcDir(machine, dir)
	if err != nil {
		return "", err
	}
	space, err := newSpaceID()
	if err != nil {
		return "", err
	}
	args := []string{"run", "--bg", "--json", "--no-parent", "--cwd", cwd, "--label", "herdr.space=" + space}
	if machine != "" {
		args = append(args, "--on", machine)
	}
	if label != "" {
		args = append(args, "--label", hcLabelName+"="+label)
		terms, _, _ := hcList(cliTimout)
		if name := uniqueHCName(hcName(label), machine, terms); name != "" {
			args = append(args, "--name", name)
		}
	}
	args = append(args, "--", "sh", "-c", hcLauncher, "sh")
	args = append(args, argv...)
	out, err := hcRun(30*time.Second, args...)
	if err != nil {
		return "", err
	}
	var res struct {
		Address string `json:"address"`
	}
	if json.Unmarshal(out, &res) != nil || !reHcAddr.MatchString(res.Address) {
		return "", fmt.Errorf("hc run: unexpected answer")
	}
	return res.Address, nil
}

// sortedHCMachines is HCMachines by name, for a stable phone picker.
func sortedHCMachines() []HCMachine {
	ms := append([]HCMachine(nil), HCMachines()...)
	sort.Slice(ms, func(i, j int) bool { return ms[i].Name < ms[j].Name })
	return ms
}
