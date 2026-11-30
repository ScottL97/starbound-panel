package supervisor

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ScottL97/starbound-panel/internal/logbuf"
)

// Bots run the headless Starbound client (the "AFK bot") that keeps a world
// loaded while nobody is in it. The panel owns them exactly like it owns the
// game server: they are children of the panel process, their console output
// goes to the same stream, and they die with the pod. That is intentional -
// restarting the pod restarts the server too, so every world unloads anyway.
var (
	// ErrBotExists means a bot is already running for that world.
	ErrBotExists = errors.New("a bot is already running for this world")
	// ErrNoSuchBot means the requested bot id is unknown.
	ErrNoSuchBot = errors.New("no such bot")
	// ErrBotsUnavailable means the bot runtime is not installed.
	ErrBotsUnavailable = errors.New("bot runtime is not available")
)

// BotConfig tells the manager how to launch the bot client.
type BotConfig struct {
	// Python is the interpreter, e.g. "python3".
	Python string
	// Script is the bot entry point, e.g. "/opt/afkbot/sbbot.py".
	Script string
	// Dir is the working directory of the bot process.
	Dir string
	// StateDir keeps the per-bot uuid files so a restarted bot logs in with the
	// same identity instead of creating a new ship world every time.
	StateDir string
	// StateFile persists the list of desired bots so they come back after a
	// panel restart, the same way the server's own saves do.
	StateFile string

	// Server connection settings handed to every bot.
	Host     string
	Port     int
	Account  string
	Password string
	Species  string

	// SpawnX is the x coordinate used for the warp landing spot.
	SpawnX float64

	RestartDelay time.Duration
	StopTimeout  time.Duration
}

// BotExit is how the last bot process ended.
type BotExit struct {
	Code int       `json:"code"`
	At   time.Time `json:"at"`
}

// BotStatus is the externally visible state of one bot.
type BotStatus struct {
	ID        string     `json:"id"`
	World     string     `json:"world"`
	Name      string     `json:"name"`
	Running   bool       `json:"running"`
	PID       int        `json:"pid"`
	StartedAt *time.Time `json:"startedAt,omitempty"`
	UptimeSec int64      `json:"uptimeSec"`
	Phase     string     `json:"phase"`
	Restarts  int        `json:"restarts"`
	LastExit  *BotExit   `json:"lastExit,omitempty"`
	Error     string     `json:"error,omitempty"`
}

type botInstance struct {
	id     string
	world  string
	name   string
	cmd    *exec.Cmd
	done   chan struct{}
	status BotStatus

	stopping bool
	failures int
}

// BotManager supervises every bot process.
type BotManager struct {
	cfg BotConfig
	bus *logbuf.Bus
	log *slog.Logger

	mu   sync.Mutex
	bots map[string]*botInstance
	// shuttingDown keeps StopAll from erasing the persisted bot list.
	shuttingDown bool
}

// NewBotManager creates a manager. No process is started until Start is called.
func NewBotManager(cfg BotConfig, bus *logbuf.Bus, logger *slog.Logger) *BotManager {
	if logger == nil {
		logger = slog.Default()
	}
	if cfg.Python == "" {
		cfg.Python = "python3"
	}
	if cfg.RestartDelay <= 0 {
		cfg.RestartDelay = 10 * time.Second
	}
	if cfg.StopTimeout <= 0 {
		cfg.StopTimeout = 10 * time.Second
	}
	if cfg.SpawnX == 0 {
		cfg.SpawnX = 500
	}
	return &BotManager{cfg: cfg, bus: bus, log: logger, bots: map[string]*botInstance{}}
}

// Available reports whether the bot interpreter and script are present.
func (m *BotManager) Available() bool {
	if _, err := exec.LookPath(m.cfg.Python); err != nil {
		return false
	}
	fi, err := os.Stat(m.cfg.Script)
	return err == nil && !fi.IsDir()
}

// BotID derives the stable id used for a world.
func BotID(world string) string {
	r := strings.NewReplacer(":", "-", "/", "-", " ", "", ".", "-")
	id := r.Replace(strings.TrimSpace(world))
	if id == "" {
		id = "bot"
	}
	if len(id) > 96 {
		id = id[:96]
	}
	return id
}

// botAssignment is one persisted entry of the desired bot list.
type botAssignment struct {
	World string `json:"world"`
	Name  string `json:"name"`
}

// Restore starts every bot that was running before the panel restarted. Bots
// whose world cannot be entered yet (a ship whose owner is offline) keep
// retrying on their own, so this is safe to call unconditionally.
func (m *BotManager) Restore() {
	assignments := m.loadAssignments()
	if len(assignments) == 0 {
		return
	}
	m.bus.Printf("panel", "restoring %d bot(s)", len(assignments))
	for _, a := range assignments {
		if _, err := m.Start(a.World, a.Name); err != nil && !errors.Is(err, ErrBotExists) {
			m.log.Warn("restore bot", "world", a.World, "err", err)
			m.bus.Printf("panel", "could not restore bot for %s: %v", a.World, err)
		}
	}
}

func (m *BotManager) loadAssignments() []botAssignment {
	if m.cfg.StateFile == "" {
		return nil
	}
	raw, err := os.ReadFile(m.cfg.StateFile)
	if err != nil {
		return nil
	}
	var out []botAssignment
	if err := json.Unmarshal(raw, &out); err != nil {
		m.log.Warn("load bot state", "err", err)
		return nil
	}
	return out
}

// saveAssignmentsLocked writes the desired bot list. Caller must hold m.mu.
func (m *BotManager) saveAssignmentsLocked() {
	if m.cfg.StateFile == "" || m.shuttingDown {
		return
	}
	out := make([]botAssignment, 0, len(m.bots))
	for _, b := range m.bots {
		out = append(out, botAssignment{World: b.world, Name: b.name})
	}
	raw, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		m.log.Warn("encode bot state", "err", err)
		return
	}
	if err := os.MkdirAll(filepath.Dir(m.cfg.StateFile), 0o755); err != nil {
		m.log.Warn("create bot state dir", "err", err)
		return
	}
	tmp := m.cfg.StateFile + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		m.log.Warn("write bot state", "err", err)
		return
	}
	if err := os.Rename(tmp, m.cfg.StateFile); err != nil {
		m.log.Warn("replace bot state", "err", err)
	}
}

// ClientUUIDs returns the client identity of every known bot as
// uuid -> in-game name. The uuid file is how the bot keeps a stable ship world
// across restarts, so it also identifies the ship world a bot owns.
func (m *BotManager) ClientUUIDs() map[string]string {
	m.mu.Lock()
	type pair struct{ id, name string }
	bots := make([]pair, 0, len(m.bots))
	for _, b := range m.bots {
		bots = append(bots, pair{id: b.id, name: b.name})
	}
	dir := m.cfg.StateDir
	m.mu.Unlock()

	out := map[string]string{}
	if dir == "" {
		return out
	}
	for _, b := range bots {
		raw, err := os.ReadFile(filepath.Join(dir, b.id+".uuid"))
		if err != nil {
			continue
		}
		uuid := strings.ToLower(strings.TrimSpace(string(raw)))
		if len(uuid) == 32 {
			out[uuid] = b.name
		}
	}
	return out
}

// List returns every bot, sorted by id.
func (m *BotManager) List() []BotStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]BotStatus, 0, len(m.bots))
	for _, b := range m.bots {
		out = append(out, m.statusLocked(b))
	}
	// Stable order for the UI.
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j].ID < out[j-1].ID; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

func (m *BotManager) statusLocked(b *botInstance) BotStatus {
	st := b.status
	if st.Running && st.StartedAt != nil {
		st.UptimeSec = int64(time.Since(*st.StartedAt).Seconds())
	}
	return st
}

// Start launches a bot for the given world. Calling it twice for the same
// world is an error; stop the existing bot first.
func (m *BotManager) Start(world, name string) (BotStatus, error) {
	world = strings.TrimSpace(world)
	if world == "" {
		return BotStatus{}, errors.New("world is required")
	}
	if !m.Available() {
		return BotStatus{}, ErrBotsUnavailable
	}
	id := BotID(world)
	if name == "" {
		name = "AFK-" + shortHash(world)
	}

	m.mu.Lock()
	if b, ok := m.bots[id]; ok && b.cmd != nil {
		st := m.statusLocked(b)
		m.mu.Unlock()
		return st, ErrBotExists
	}
	b := &botInstance{
		id:    id,
		world: world,
		name:  name,
		done:  make(chan struct{}),
	}
	b.status = BotStatus{ID: id, World: world, Name: name, Phase: "starting"}
	m.bots[id] = b
	m.saveAssignmentsLocked()
	m.mu.Unlock()

	if err := m.spawn(b); err != nil {
		m.mu.Lock()
		b.status.Running = false
		b.status.Phase = "failed"
		b.status.Error = err.Error()
		m.mu.Unlock()
		return m.getStatus(id)
	}
	return m.getStatus(id)
}

func (m *BotManager) getStatus(id string) (BotStatus, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.bots[id]
	if !ok {
		return BotStatus{}, ErrNoSuchBot
	}
	return m.statusLocked(b), nil
}

func (m *BotManager) spawn(b *botInstance) error {
	stateDir := m.cfg.StateDir
	if stateDir != "" {
		if err := os.MkdirAll(stateDir, 0o755); err != nil {
			return fmt.Errorf("create state dir: %w", err)
		}
	}
	uuidFile := filepath.Join(stateDir, b.id+".uuid")

	args := []string{"-u", m.cfg.Script}
	cmd := exec.Command(m.cfg.Python, args...)
	if m.cfg.Dir != "" {
		cmd.Dir = m.cfg.Dir
	}
	env := append(os.Environ(),
		"PYTHONUNBUFFERED=1",
		"SB_HOST="+m.cfg.Host,
		"SB_PORT="+strconv.Itoa(m.cfg.Port),
		"SB_NAME="+b.name,
		"SB_SPECIES="+nonEmpty(m.cfg.Species, "human"),
		"SB_ACCOUNT="+m.cfg.Account,
		"SB_PASSWORD="+m.cfg.Password,
		"SB_TARGET_UUID=none",
		"SB_TARGET_WORLD="+b.world,
		"SB_WARP_MODE=ship",
		"SB_HB=step+ping",
		"SB_WARP_ON_START=1",
		"SB_WARP_COOLDOWN=30",
		"SB_SPAWN_X="+strconv.FormatFloat(m.cfg.SpawnX, 'f', -1, 64),
		"SB_UUID_FILE="+uuidFile,
	)
	cmd.Env = env

	pr, pw := io.Pipe()
	cmd.Stdout = pw
	cmd.Stderr = pw
	configureProcess(cmd)
	if err := cmd.Start(); err != nil {
		_ = pw.Close()
		_ = pr.Close()
		return err
	}

	now := time.Now()
	m.mu.Lock()
	b.cmd = cmd
	b.done = make(chan struct{})
	b.status.Running = true
	b.status.PID = cmd.Process.Pid
	b.status.StartedAt = &now
	b.status.Phase = "running"
	b.status.Error = ""
	m.mu.Unlock()

	m.bus.Printf("panel", "bot %s started (pid %d) for %s", b.name, cmd.Process.Pid, b.world)
	go m.pump(b, pr, pw)
	go m.wait(b, cmd)
	return nil
}

func (m *BotManager) pump(b *botInstance, pr *io.PipeReader, pw *io.PipeWriter) {
	defer pr.Close()
	sc := bufio.NewScanner(pr)
	sc.Buffer(make([]byte, 32*1024), 512*1024)
	for sc.Scan() {
		m.bus.Append(logbuf.Line{Source: "bot", Text: sc.Text()})
	}
	_ = pw
}

func (m *BotManager) wait(b *botInstance, cmd *exec.Cmd) {
	err := cmd.Wait()
	code := exitCode(err)
	now := time.Now()

	m.mu.Lock()
	b.cmd = nil
	startedAt := b.status.StartedAt
	b.status.Running = false
	b.status.PID = 0
	b.status.StartedAt = nil
	b.status.LastExit = &BotExit{Code: code, At: now}
	stopping := b.stopping
	b.stopping = false

	restart := false
	switch {
	case stopping:
		b.status.Phase = "stopped"
	case code == 0:
		b.status.Phase = "stopped"
	default:
		b.status.Phase = "crashed"
		// A bot that dies immediately (bad interpreter, missing script, wrong
		// password) would otherwise loop forever; give up after a few tries.
		if startedAt != nil && now.Sub(*startedAt) < 5*time.Second {
			b.failures++
		} else {
			b.failures = 0
		}
		if b.failures < 5 {
			restart = true
		} else {
			b.status.Phase = "failed"
			b.status.Error = fmt.Sprintf("exited with code %d %d times in a row", code, b.failures)
		}
	}
	if b.status.Phase == "stopped" {
		b.failures = 0
	}
	if restart {
		b.status.Restarts++
	}
	m.mu.Unlock()

	m.bus.Printf("panel", "bot %s exited with code %d", b.name, code)
	close(b.done)

	if restart {
		delay := m.cfg.RestartDelay
		m.bus.Printf("panel", "bot %s restarting in %s", b.name, delay)
		time.AfterFunc(delay, func() {
			m.mu.Lock()
			if _, ok := m.bots[b.id]; !ok {
				m.mu.Unlock()
				return
			}
			b.status.Phase = "starting"
			m.mu.Unlock()
			if err := m.spawn(b); err != nil {
				m.mu.Lock()
				b.status.Phase = "failed"
				b.status.Error = err.Error()
				m.mu.Unlock()
				m.log.Warn("respawn bot", "id", b.id, "err", err)
			}
		})
	}
}

// Stop terminates one bot and removes it from the list.
func (m *BotManager) Stop(id string) error {
	m.mu.Lock()
	b, ok := m.bots[id]
	if !ok {
		m.mu.Unlock()
		return ErrNoSuchBot
	}
	cmd := b.cmd
	done := b.done
	timeout := m.cfg.StopTimeout
	if cmd == nil {
		delete(m.bots, id)
		m.saveAssignmentsLocked()
		m.mu.Unlock()
		return nil
	}
	b.stopping = true
	b.status.Phase = "stopping"
	m.mu.Unlock()

	m.bus.Printf("panel", "stopping bot %s", b.name)
	if err := interruptGroup(cmd.Process); err != nil {
		m.log.Warn("interrupt bot", "err", err)
	}

	select {
	case <-done:
	case <-time.After(timeout):
		_ = killGroup(cmd.Process)
		select {
		case <-done:
		case <-time.After(10 * time.Second):
		}
	}

	m.mu.Lock()
	delete(m.bots, id)
	m.saveAssignmentsLocked()
	m.mu.Unlock()
	return nil
}

// StopAll terminates every bot; used on panel shutdown. The persisted list is
// left untouched so Restore brings the same bots back on the next boot.
func (m *BotManager) StopAll() {
	m.mu.Lock()
	m.shuttingDown = true
	ids := make([]string, 0, len(m.bots))
	for id := range m.bots {
		ids = append(ids, id)
	}
	m.mu.Unlock()
	for _, id := range ids {
		if err := m.Stop(id); err != nil && !errors.Is(err, ErrNoSuchBot) {
			m.log.Warn("stop bot", "id", id, "err", err)
		}
	}
}

// shortHash is a stable 5-character tag used for default bot names. The engine
// limits how long a character name can be, and a full coordinate does not fit.
func shortHash(world string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(world))
	return fmt.Sprintf("%05x", h.Sum32()&0xfffff)
}

func nonEmpty(v, fallback string) string {
	if strings.TrimSpace(v) == "" {
		return fallback
	}
	return v
}
