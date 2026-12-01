package supervisor

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ScottL97/starbound-panel/internal/celestial"
)

// World is one world the dedicated server knows about.
//
// Starbound has no query interface, so everything here is reconstructed from
// the console: the server logs when it creates, loads and stops a world, and
// when it warps a player somewhere. Worlds that exist on disk but are not
// loaded are listed too, which is what makes "which worlds exist" answerable.
type World struct {
	// ID is the engine's world id, e.g. "CelestialWorld:1:2:3:4" or
	// "ClientShipWorld:<uuid>".
	ID string `json:"id"`
	// Kind is "celestial", "ship" or "system".
	Kind string `json:"kind"`
	// Coord is the celestial coordinate ("x:y:z:planet[:satellite]") or the
	// system location ("x:y:z").
	Coord string `json:"coord,omitempty"`
	// Owner is the player uuid that owns a ship world.
	Owner string `json:"owner,omitempty"`
	// Loaded reports whether the server currently has this world in memory.
	Loaded bool `json:"loaded"`
	// Players are the names of the clients currently inside this world.
	Players []string `json:"players"`
	// Since is when the panel first saw this world.
	Since time.Time `json:"since"`
	// Source is "log" for worlds seen in the console and "disk" for worlds
	// that only exist as a save file.
	Source string `json:"source"`
	// Home marks the worlds a bot drags along with it: its own ship world, the
	// planet that ship orbits and that system. They exist because the bot is
	// connected, so the UI hides them unless asked.
	Home bool `json:"home,omitempty"`
	// HasSave reports whether a save file backs this world.
	HasSave bool `json:"hasSave,omitempty"`
	// Size is the size of that save file in bytes.
	Size int64 `json:"size,omitempty"`
	// Updated is when the save file last changed, i.e. the last activity.
	Updated *time.Time `json:"updated,omitempty"`
	// Visits counts how many times a client was warped into this world since the
	// panel started counting. It is what "most used" sorting is based on.
	Visits int `json:"visits,omitempty"`
	// DisplayName is the human name of this world when known (a planet's name
	// from a celestial query). Empty means the coordinate is all we have.
	DisplayName string `json:"displayName,omitempty"`
	// BodyType / BodySize / BodyBiome describe a planet or moon, filled in by
	// the panel from a celestial query.
	BodyType  string `json:"bodyType,omitempty"`
	BodySize  string `json:"bodySize,omitempty"`
	BodyBiome string `json:"bodyBiome,omitempty"`
	// Planets are the visitable bodies of a system, filled in by the panel from
	// a celestial query (the save file does not contain planet names).
	Planets []celestial.Body `json:"planets,omitempty"`
	// Objects are the placed celestial objects of a system (space stations,
	// anomalies, ships) read from its save file.
	Objects []celestial.SystemObject `json:"objects,omitempty"`
	// Planet and Satellite are the celestial indices, when applicable.
	Planet    int  `json:"planet,omitempty"`
	Satellite int  `json:"satellite,omitempty"`
	HasOrbit  bool `json:"hasOrbit,omitempty"`
}

var (
	reCreateCelestial = regexp.MustCompile(`UniverseServer: (?:Creating|Loading) celestial world (\S+)`)
	reShipWorld       = regexp.MustCompile(`UniverseServer: (?:Creating new|Loading) client ship world ClientShipWorld:([0-9a-fA-F]+)`)
	reSystemWorld     = regexp.MustCompile(`UniverseServer: (?:Creating new|Loading) system world (?:at location )?\(([-\d]+),\s*([-\d]+),\s*([-\d]+)\)`)
	reStoppedWorld    = regexp.MustCompile(`UniverseServer: Stopping idle world (\S+)`)
	reWarpTo          = regexp.MustCompile(`UniverseServer: Warping player (\d+) to (\S+)`)
	reWarpFailed      = regexp.MustCompile(`UniverseServer: Warping player (\d+) failed`)
	reArrivingShip    = regexp.MustCompile(`UniverseServer: Arriving ship for player (\d+) at (\S+)`)
	reRevivingShip    = regexp.MustCompile(`UniverseServer: Reviving player at ClientShipWorld:([0-9a-fA-F]+)`)
)

// worldTracker reconstructs the world list from console lines.
type worldTracker struct {
	mu     sync.Mutex
	worlds map[string]*World
	order  []string
	// connWorld maps a connection id to the world id it was last warped to.
	connWorld map[string]string
	// connPrev remembers the world before the last warp so a refused warp can
	// put the player back where it actually still is.
	connPrev map[string]string
	// connShip maps a connection id to the ship world it was warped into, and
	// connShipCoord to the celestial coordinate that ship orbits. Together they
	// identify the worlds a bot brings with it.
	connShip      map[string]string
	connShipCoord map[string]string
	// lastSystem is the system world named by the most recent load line; the
	// revive line that follows it belongs to that system.
	lastSystem string
	// shipSystem maps a ship owner uuid to its system location.
	shipSystem map[string]string
	// visits counts warps per world id, used for "most used" ordering.
	visits map[string]int
	// connName maps a connection id to the client name.
	connName map[string]string
	onChange func([]World)
}

func newWorldTracker(onChange func([]World)) *worldTracker {
	return &worldTracker{
		worlds:        map[string]*World{},
		connWorld:     map[string]string{},
		connPrev:      map[string]string{},
		connShip:      map[string]string{},
		connShipCoord: map[string]string{},
		shipSystem:    map[string]string{},
		visits:        map[string]int{},
		connName:      map[string]string{},
		onChange:      onChange,
	}
}

// Usage returns a copy of the per-world visit counts.
func (t *worldTracker) Usage() map[string]int {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make(map[string]int, len(t.visits))
	for k, v := range t.visits {
		out[k] = v
	}
	return out
}

// SeedUsage merges previously persisted visit counts, keeping the larger value.
func (t *worldTracker) SeedUsage(m map[string]int) {
	if len(m) == 0 {
		return
	}
	t.mu.Lock()
	for k, v := range m {
		if v > t.visits[k] {
			t.visits[k] = v
		}
	}
	t.mu.Unlock()
}

// Snapshot returns the worlds in first-seen order.
func (t *worldTracker) Snapshot() []World {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.snapshotLocked()
}

// ShipHome is where a player's ship currently sits.
type ShipHome struct {
	// Coord is the celestial coordinate ("x:y:z:planet[:satellite]") the ship
	// orbits, when the server logged an arrival.
	Coord string
	// System is the system location ("x:y:z") that coordinate belongs to.
	System string
}

// ShipHomes maps a ship owner uuid to where that ship sits, which is how the
// panel recognises the ship/planet/system a bot carries with it.
func (t *worldTracker) ShipHomes() map[string]ShipHome {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := map[string]ShipHome{}
	// The revive line names the ship and follows the system load, so it is the
	// reliable pairing. The last warp target is not: a refused warp into
	// another player's ship would otherwise steal the mapping.
	for uuid, sys := range t.shipSystem {
		if sys != "" {
			out[uuid] = ShipHome{System: sys}
		}
	}
	for conn, uuid := range t.connShip {
		coord, ok := t.connShipCoord[conn]
		if !ok || coord == "" {
			continue
		}
		home := out[uuid]
		home.Coord = coord
		out[uuid] = home
	}
	return out
}

// Reset clears everything, e.g. when the server process restarts.
func (t *worldTracker) Reset() {
	t.mu.Lock()
	t.worlds = map[string]*World{}
	t.order = nil
	t.connWorld = map[string]string{}
	t.connPrev = map[string]string{}
	t.connShip = map[string]string{}
	t.connShipCoord = map[string]string{}
	t.shipSystem = map[string]string{}
	t.lastSystem = ""
	t.connName = map[string]string{}
	t.mu.Unlock()
}

// Feed inspects one console line.
func (t *worldTracker) Feed(text string) {
	t.mu.Lock()
	changed := t.feedLocked(text)
	snap := t.snapshotLocked()
	t.mu.Unlock()

	if changed && t.onChange != nil {
		t.onChange(snap)
	}
}

func (t *worldTracker) feedLocked(text string) bool {
	changed := false

	switch {
	case reCreateCelestial.MatchString(text):
		coord := reCreateCelestial.FindStringSubmatch(text)[1]
		changed = t.upsertLocked("CelestialWorld:"+coord, "celestial", coord, "")

	case reShipWorld.MatchString(text):
		uuid := strings.ToLower(reShipWorld.FindStringSubmatch(text)[1])
		changed = t.upsertLocked("ClientShipWorld:"+uuid, "ship", "", uuid)

	case reSystemWorld.MatchString(text):
		m := reSystemWorld.FindStringSubmatch(text)
		coord := m[1] + ":" + m[2] + ":" + m[3]
		t.lastSystem = coord
		changed = t.upsertLocked("SystemWorld:"+coord, "system", coord, "")

	case reStoppedWorld.MatchString(text):
		id := reStoppedWorld.FindStringSubmatch(text)[1]
		changed = t.setLoadedLocked(id, false)

	case reWarpTo.MatchString(text):
		m := reWarpTo.FindStringSubmatch(text)
		changed = t.assignLocked(m[1], m[2])

	case reWarpFailed.MatchString(text):
		// A refused warp (typically a ship whose owner is offline) must not
		// leave the player listed inside that world: put it back where it was.
		conn := reWarpFailed.FindStringSubmatch(text)[1]
		// A refused warp is not a visit: the line above already counted it.
		if id := t.connWorld[conn]; id != "" && t.visits[id] > 0 {
			t.visits[id]--
		}
		changed = t.revertMembershipLocked(conn)
		if prev, ok := t.connWorld[conn]; ok {
			if owner := ownerOfWorldID(prev); owner != "" {
				t.connShip[conn] = owner
			}
		}

	case reRevivingShip.MatchString(text):
		uuid := strings.ToLower(reRevivingShip.FindStringSubmatch(text)[1])
		if t.lastSystem != "" && t.shipSystem[uuid] != t.lastSystem {
			t.shipSystem[uuid] = t.lastSystem
			changed = true
		}

	case reArrivingShip.MatchString(text):
		m := reArrivingShip.FindStringSubmatch(text)
		if t.connShipCoord[m[1]] != m[2] {
			t.connShipCoord[m[1]] = m[2]
			changed = true
		}
	}

	// Client connect/disconnect lines give us names and clear stale memberships.
	switch {
	case reConnected.MatchString(text):
		name, id, _ := splitClient(reConnected.FindStringSubmatch(text)[1])
		if id != "" {
			if name != "" {
				t.connName[id] = name
			}
			if _, ok := t.connWorld[id]; !ok {
				changed = true
			}
		}
	case reDisconnected.MatchString(text):
		name, id, _ := splitClient(reDisconnected.FindStringSubmatch(text)[1])
		changed = t.forgetConnLocked(id, name) || changed
	case reLost.MatchString(text):
		name, id, _ := splitClient(reLost.FindStringSubmatch(text)[1])
		changed = t.forgetConnLocked(id, name) || changed
	case reKick.MatchString(text):
		name, id, _ := splitClient(reKick.FindStringSubmatch(text)[1])
		changed = t.forgetConnLocked(id, name) || changed
	}

	return changed
}

func (t *worldTracker) upsertLocked(id, kind, coord, owner string) bool {
	if w, ok := t.worlds[id]; ok {
		changed := false
		if !w.Loaded {
			w.Loaded = true
			changed = true
		}
		if w.Source != "log" {
			w.Source = "log"
			changed = true
		}
		return changed
	}
	w := &World{
		ID:      id,
		Kind:    kind,
		Coord:   coord,
		Owner:   owner,
		Loaded:  true,
		Players: []string{},
		Since:   time.Now(),
		Source:  "log",
	}
	t.worlds[id] = w
	t.order = append(t.order, id)
	return true
}

func (t *worldTracker) setLoadedLocked(id string, loaded bool) bool {
	w, ok := t.worlds[id]
	if !ok {
		// A world we never saw created/loaded: still record it so the UI shows
		// it consistently.
		w = &World{ID: id, Kind: kindOfWorldID(id), Coord: coordOfWorldID(id), Loaded: loaded, Players: []string{}, Since: time.Now(), Source: "log"}
		t.worlds[id] = w
		t.order = append(t.order, id)
		if !loaded {
			for conn, wid := range t.connWorld {
				if wid == id {
					delete(t.connWorld, conn)
					delete(t.connPrev, conn)
				}
			}
		}
		return true
	}
	changed := false
	if w.Loaded != loaded {
		w.Loaded = loaded
		changed = true
	}
	if !loaded {
		for conn, wid := range t.connWorld {
			if wid == id {
				delete(t.connWorld, conn)
				delete(t.connPrev, conn)
				changed = true
			}
		}
	}
	return changed
}

// clearMembershipLocked removes only the world assignment, keeping the name so
// later lines (chat, disconnect) still resolve.
func (t *worldTracker) clearMembershipLocked(connId string) bool {
	delete(t.connPrev, connId)
	if _, ok := t.connWorld[connId]; ok {
		delete(t.connWorld, connId)
		return true
	}
	return false
}

// revertMembershipLocked undoes the last warp assignment after the server
// refused it, so the player stays listed in the world it never left.
func (t *worldTracker) revertMembershipLocked(connId string) bool {
	if prev, ok := t.connPrev[connId]; ok {
		delete(t.connPrev, connId)
		if prev != "" && t.connWorld[connId] != prev {
			t.connWorld[connId] = prev
			return true
		}
		if prev == "" {
			delete(t.connWorld, connId)
			return true
		}
		return false
	}
	return t.clearMembershipLocked(connId)
}

// assignLocked records that connection connId was warped to rawID (which may
// carry a "=x.y" spawn suffix). It does not mark the world loaded: only the
// create/load lines prove that, and a refused warp logs a "Warping player ...
// to ..." line too.
func (t *worldTracker) assignLocked(connId, rawID string) bool {
	id := rawID
	if i := strings.IndexByte(id, '='); i >= 0 {
		id = id[:i]
	}
	if id == "" {
		return false
	}
	changed := false
	if prev, ok := t.connWorld[connId]; !ok || prev != id {
		if ok {
			t.connPrev[connId] = prev
		} else {
			t.connPrev[connId] = ""
		}
		t.connWorld[connId] = id
		changed = true
	}
	if owner := ownerOfWorldID(id); owner != "" {
		t.connShip[connId] = owner
	}
	t.visits[id]++
	// Make sure the world is listed even if its load line predates the panel
	// (or was never logged), without claiming it is loaded.
	if _, ok := t.worlds[id]; !ok {
		t.worlds[id] = &World{
			ID:      id,
			Kind:    kindOfWorldID(id),
			Coord:   coordOfWorldID(id),
			Owner:   ownerOfWorldID(id),
			Players: []string{},
			Since:   time.Now(),
			Source:  "log",
		}
		t.order = append(t.order, id)
		changed = true
	}
	return changed
}

func (t *worldTracker) forgetConnLocked(id, name string) bool {
	changed := false
	if id != "" {
		if _, ok := t.connWorld[id]; ok {
			delete(t.connWorld, id)
			delete(t.connPrev, id)
			changed = true
		}
		if n, ok := t.connName[id]; ok {
			delete(t.connName, id)
			if name == "" {
				name = n
			}
		}
	}
	// Best effort when the log only gave us a name.
	if id == "" && name != "" {
		for conn, n := range t.connName {
			if n == name {
				delete(t.connName, conn)
				if _, ok := t.connWorld[conn]; ok {
					delete(t.connWorld, conn)
					delete(t.connPrev, conn)
					changed = true
				}
			}
		}
	}
	return changed
}

func (t *worldTracker) snapshotLocked() []World {
	members := map[string][]string{}
	for conn, wid := range t.connWorld {
		name := t.connName[conn]
		if name == "" {
			name = conn
		}
		members[wid] = append(members[wid], name)
	}

	out := make([]World, 0, len(t.order))
	for _, id := range t.order {
		w, ok := t.worlds[id]
		if !ok {
			continue
		}
		cp := *w
		cp.Visits = t.visits[id]
		names := members[id]
		sort.Strings(names)
		if names == nil {
			names = []string{}
		}
		cp.Players = names
		out = append(out, cp)
	}
	return out
}

func kindOfWorldID(id string) string {
	switch {
	case strings.HasPrefix(id, "CelestialWorld:"):
		return "celestial"
	case strings.HasPrefix(id, "ClientShipWorld:"):
		return "ship"
	case strings.HasPrefix(id, "SystemWorld:"):
		return "system"
	case strings.HasPrefix(id, "InstanceWorld:"):
		return "instance"
	}
	return "other"
}

func coordOfWorldID(id string) string {
	for _, prefix := range []string{"CelestialWorld:", "SystemWorld:"} {
		if strings.HasPrefix(id, prefix) {
			return strings.TrimPrefix(id, prefix)
		}
	}
	return ""
}

func ownerOfWorldID(id string) string {
	if strings.HasPrefix(id, "ClientShipWorld:") {
		return strings.TrimPrefix(id, "ClientShipWorld:")
	}
	return ""
}

// MarkBotHomes flags the worlds a bot drags with it: its own ship world, the
// planet that ship orbits and that system. They exist only because the bot is
// connected, so the UI hides them by default - but never when a human is in
// one of them, otherwise a bot parked in a player's world would hide it.
//
// botUUIDs maps each bot's client uuid to its in-game name; homes maps a ship
// owner uuid to where that ship sits.
func MarkBotHomes(worlds []World, botUUIDs map[string]string, homes map[string]ShipHome) {
	if len(botUUIDs) == 0 {
		return
	}
	botNames := make(map[string]bool, len(botUUIDs))
	homeWorlds := make(map[string]bool, len(botUUIDs)*3)
	for uuid, name := range botUUIDs {
		botNames[name] = true
		homeWorlds["ClientShipWorld:"+uuid] = true
		home, ok := homes[uuid]
		if !ok {
			continue
		}
		if home.Coord != "" {
			homeWorlds["CelestialWorld:"+home.Coord] = true
		}
		sys := home.System
		if sys == "" {
			if parts := strings.Split(home.Coord, ":"); len(parts) >= 3 {
				sys = strings.Join(parts[:3], ":")
			}
		}
		if sys != "" {
			homeWorlds["SystemWorld:"+sys] = true
		}
	}
	for i := range worlds {
		if !homeWorlds[worlds[i].ID] {
			continue
		}
		if hasHuman(worlds[i].Players, botNames) {
			continue
		}
		worlds[i].Home = true
	}
}

func hasHuman(players []string, botNames map[string]bool) bool {
	for _, p := range players {
		if !botNames[p] {
			return true
		}
	}
	return false
}

// ScanWorldFiles lists worlds that exist as save files but may not be loaded.
// Celestial worlds are "<x>_<y>_<z>_<planet>[_<satellite>].world" and systems
// are "<x>_<y>_<z>.system" (see CelestialCoordinate::filename).
func ScanWorldFiles(storageDir string) []World {
	dir := filepath.Join(storageDir, "universe")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	out := make([]World, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		fi, err := entry.Info()
		if err != nil {
			continue
		}
		name := entry.Name()
		switch {
		case strings.HasSuffix(name, ".world"):
			parts := strings.Split(strings.TrimSuffix(name, ".world"), "_")
			if len(parts) < 4 {
				continue
			}
			for _, p := range parts {
				if _, err := strconv.ParseInt(p, 10, 64); err != nil {
					parts = nil
					break
				}
			}
			if parts == nil {
				continue
			}
			coord := strings.Join(parts, ":")
			w := World{
				ID:       "CelestialWorld:" + coord,
				Kind:     "celestial",
				Coord:    coord,
				Players:  []string{},
				Source:   "disk",
				HasSave:  true,
				HasOrbit: true,
			}
			setOrbit(&w, parts)
			setFileInfo(&w, entry, fi)
			out = append(out, w)
		case strings.HasSuffix(name, ".system"):
			parts := strings.Split(strings.TrimSuffix(name, ".system"), "_")
			if len(parts) != 3 {
				continue
			}
			w := World{
				ID:      "SystemWorld:" + strings.Join(parts, ":"),
				Kind:    "system",
				Coord:   strings.Join(parts, ":"),
				Players: []string{},
				Source:  "disk",
				HasSave: true,
			}
			setFileInfo(&w, entry, fi)
			if objs, err := celestial.ReadSystemObjects(filepath.Join(dir, name)); err == nil {
				w.Objects = objs
			}
			out = append(out, w)
		}
	}
	return out
}

// setOrbit fills the planet/satellite indices from the filename parts.
func setOrbit(w *World, parts []string) {
	if len(parts) >= 4 {
		if n, err := strconv.Atoi(parts[3]); err == nil {
			w.Planet = n
		}
	}
	if len(parts) >= 5 {
		if n, err := strconv.Atoi(parts[4]); err == nil {
			w.Satellite = n
		}
	}
}

// setFileInfo records the size and modification time of a save file.
func setFileInfo(w *World, entry os.DirEntry, fi os.FileInfo) {
	w.Size = fi.Size()
	mod := fi.ModTime()
	w.Updated = &mod
}
