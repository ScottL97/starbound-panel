package supervisor

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWorldTrackerTracksCelestialLifecycle(t *testing.T) {
	var snapshots [][]World
	tr := newWorldTracker(func(ws []World) { snapshots = append(snapshots, ws) })

	tr.Feed("[Info] UniverseServer: Loading celestial world -103564293:793176548:-34805763:11")
	worlds := tr.Snapshot()
	if len(worlds) != 1 {
		t.Fatalf("expected 1 world, got %d", len(worlds))
	}
	w := worlds[0]
	if w.ID != "CelestialWorld:-103564293:793176548:-34805763:11" {
		t.Fatalf("unexpected id: %q", w.ID)
	}
	if w.Kind != "celestial" || !w.Loaded || w.Coord != "-103564293:793176548:-34805763:11" {
		t.Fatalf("unexpected world: %+v", w)
	}

	tr.Feed("[Info] UniverseServer: Stopping idle world CelestialWorld:-103564293:793176548:-34805763:11")
	worlds = tr.Snapshot()
	if len(worlds) != 1 || worlds[0].Loaded {
		t.Fatalf("world should be unloaded: %+v", worlds)
	}
	if len(snapshots) < 2 {
		t.Fatalf("expected change callbacks, got %d", len(snapshots))
	}
}

func TestWorldTrackerTracksShipWorldsByOwner(t *testing.T) {
	tr := newWorldTracker(nil)
	uuid := "4919cae0796724cbc00913a588b06266"

	tr.Feed("[Info] UniverseServer: Creating new client ship world ClientShipWorld:" + uuid)
	w := tr.Snapshot()[0]
	if w.Kind != "ship" || w.Owner != uuid {
		t.Fatalf("unexpected ship world: %+v", w)
	}
}

func TestWorldTrackerAssignsPlayersAndKeepsSpawnSuffix(t *testing.T) {
	tr := newWorldTracker(nil)
	uuid := "4919cae0796724cbc00913a588b06266"

	tr.Feed("[Info] UniverseServer: Client 'Romeo' <3> (10.0.0.9) connected")
	tr.Feed("[Info] UniverseServer: Warping player 3 to ClientShipWorld:" + uuid + "=995.25.957")

	worlds := tr.Snapshot()
	if len(worlds) != 1 {
		t.Fatalf("expected 1 world, got %d", len(worlds))
	}
	w := worlds[0]
	if w.ID != "ClientShipWorld:"+uuid {
		t.Fatalf("spawn suffix was not stripped: %q", w.ID)
	}
	// A warp line alone does not prove the world is loaded: a refused warp
	// logs the same line.
	if w.Loaded {
		t.Fatalf("a warp alone must not mark the world loaded")
	}
	if len(w.Players) != 1 || w.Players[0] != "Romeo" {
		t.Fatalf("unexpected players: %+v", w.Players)
	}

	// A failed warp removes the membership again.
	tr.Feed("[Info] UniverseServer: Warping player 3 failed, invalid world '" + w.ID + "' or world failed to load")
	if got := tr.Snapshot()[0].Players; len(got) != 0 {
		t.Fatalf("failed warp left the player inside: %+v", got)
	}

	// Re-assign, then verify a disconnect removes the membership.
	tr.Feed("[Info] UniverseServer: Warping player 3 to ClientShipWorld:" + uuid + "=995.25.957")
	if got := tr.Snapshot()[0].Players; len(got) != 1 {
		t.Fatalf("warp assignment lost: %+v", got)
	}

	// A disconnect removes the membership.
	tr.Feed("[Info] UniverseServer: Client 'Romeo' <3> (10.0.0.9) disconnected for reason: Client left")
	if got := tr.Snapshot()[0].Players; len(got) != 0 {
		t.Fatalf("membership not cleared: %+v", got)
	}
}

func TestWorldTrackerSystemWorld(t *testing.T) {
	tr := newWorldTracker(nil)
	tr.Feed("[Info] UniverseServer: Loading system world (824585749, 776026749, 76307464) from disk storage")
	w := tr.Snapshot()[0]
	if w.Kind != "system" || w.Coord != "824585749:776026749:76307464" {
		t.Fatalf("unexpected system world: %+v", w)
	}
}

func TestShipHomesFromLoginSequence(t *testing.T) {
	tr := newWorldTracker(nil)
	uuid := "14ead5b52cc803d2148aa751af306038"

	// The server loads the system that holds the ship, then revives the player
	// in that ship: the pair identifies where the ship sits.
	tr.Feed("[Info] UniverseServer: Loading system world (-361667470, -492592503, -180778032) from disk storage")
	tr.Feed("[Info] UniverseServer: Reviving player at ClientShipWorld:" + uuid)
	tr.Feed("[Info] UniverseServer: Client 'AFKBot' <1> (127.0.0.1) connected")
	tr.Feed("[Info] UniverseServer: Warping player 1 to ClientShipWorld:" + uuid)

	homes := tr.ShipHomes()
	home, ok := homes[uuid]
	if !ok {
		t.Fatalf("ship home not recorded: %+v", homes)
	}
	if home.System != "-361667470:-492592503:-180778032" {
		t.Fatalf("unexpected system: %q", home.System)
	}
}

// A bot that keeps retrying a ship whose owner is offline must not lose the
// mapping from its own ship to its own system.
func TestShipHomesSurviveRefusedWarp(t *testing.T) {
	botUUID := "14ead5b52cc803d2148aa751af306038"
	other := "4919cae0796724cbc00913a588b06266"
	sys := "-361667470:-492592503:-180778032"

	tr := newWorldTracker(nil)
	for _, line := range []string{
		"[Info] UniverseServer: Loading system world (-361667470, -492592503, -180778032) from disk storage",
		"[Info] UniverseServer: Reviving player at ClientShipWorld:" + botUUID,
		"[Info] UniverseServer: Warping player 1 to ClientShipWorld:" + botUUID,
		"[Info] UniverseServer: Warping player 1 to ClientShipWorld:" + other + "=500",
		"[Info] UniverseServer: Warping player 1 failed, invalid world 'ClientShipWorld:" + other + "' or world failed to load",
	} {
		tr.Feed(line)
	}

	homes := tr.ShipHomes()
	if home, ok := homes[botUUID]; !ok || home.System != sys {
		t.Fatalf("bot ship lost its system after a refused warp: %+v", homes)
	}
	if _, ok := homes[other]; ok {
		t.Fatalf("refused warp must not claim a ship home: %+v", homes)
	}
}

func TestMarkBotHomesEndToEnd(t *testing.T) {
	botUUID := "14ead5b52cc803d2148aa751af306038"
	assigned := "ClientShipWorld:4919cae0796724cbc00913a588b06266"

	dir := t.TempDir()
	stateDir := filepath.Join(dir, "bots")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, BotID(assigned)+".uuid"), []byte(botUUID), 0o644); err != nil {
		t.Fatal(err)
	}

	m := NewBotManager(BotConfig{StateDir: stateDir}, nil, nil)
	m.mu.Lock()
	m.bots[BotID(assigned)] = &botInstance{id: BotID(assigned), world: assigned, name: "AFKBot"}
	m.mu.Unlock()

	tr := newWorldTracker(nil)
	for _, line := range []string{
		"[Info] UniverseServer: Loading system world (-361667470, -492592503, -180778032) from disk storage",
		"[Info] UniverseServer: Reviving player at ClientShipWorld:" + botUUID,
		"[Info] UniverseServer: Client 'AFKBot' <1> (127.0.0.1) connected",
		"[Info] UniverseServer: Warping player 1 to ClientShipWorld:" + botUUID,
	} {
		tr.Feed(line)
	}

	uuids := m.ClientUUIDs()
	if len(uuids) != 1 {
		t.Fatalf("client uuids not read: %+v", uuids)
	}
	homes := tr.ShipHomes()
	if home, ok := homes[botUUID]; !ok || home.System != "-361667470:-492592503:-180778032" {
		t.Fatalf("ship home wrong: %+v", homes)
	}

	worlds := tr.Snapshot()
	MarkBotHomes(worlds, uuids, homes)
	for _, w := range worlds {
		if w.Kind == "system" && !w.Home {
			t.Fatalf("bot system world not marked home: %+v", w)
		}
	}
}

func TestMarkBotHomes(t *testing.T) {
	botUUID := "14ead5b52cc803d2148aa751af306038"
	coord := "-705534385:-110626048:-98246576:7:3"
	owner := "4919cae0796724cbc00913a588b06266"

	worlds := []World{
		{ID: "ClientShipWorld:" + botUUID, Kind: "ship", Loaded: true, Players: []string{"AFKBot"}},
		{ID: "CelestialWorld:" + coord, Kind: "celestial"},
		{ID: "SystemWorld:-705534385:-110626048:-98246576", Kind: "system"},
		{ID: "ClientShipWorld:" + owner, Kind: "ship", Players: []string{"AFKBot"}},
		{ID: "CelestialWorld:1:2:3:4", Kind: "celestial", Players: []string{"Romeo"}},
	}
	MarkBotHomes(worlds, map[string]string{botUUID: "AFKBot"}, map[string]ShipHome{botUUID: {Coord: coord, System: "-705534385:-110626048:-98246576"}})

	want := map[string]bool{
		"ClientShipWorld:" + botUUID:                  true,
		"CelestialWorld:" + coord:                     true,
		"SystemWorld:-705534385:-110626048:-98246576": true,
		"ClientShipWorld:" + owner:                    false, // a player's ship is never hidden
		"CelestialWorld:1:2:3:4":                      false, // a human is inside
	}
	for _, w := range worlds {
		if w.Home != want[w.ID] {
			t.Fatalf("%s: home=%v want %v", w.ID, w.Home, want[w.ID])
		}
	}
}

func TestMarkBotHomesIgnoresWorldWithHuman(t *testing.T) {
	botUUID := "14ead5b52cc803d2148aa751af306038"
	coord := "1:2:3:4"
	worlds := []World{{ID: "CelestialWorld:" + coord, Kind: "celestial", Players: []string{"AFKBot", "Romeo"}}}
	MarkBotHomes(worlds, map[string]string{botUUID: "AFKBot"}, map[string]ShipHome{botUUID: {Coord: coord}})
	if worlds[0].Home {
		t.Fatalf("a world with a human inside must stay visible")
	}
}

func TestScanWorldFiles(t *testing.T) {
	dir := t.TempDir()
	universe := filepath.Join(dir, "universe")
	if err := os.MkdirAll(universe, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{
		"824585749_776026749_76307464_2.world",
		"-103564293_793176548_-34805763_11.world",
		"824585749_776026749_76307464.system",
		"notes.txt",
	} {
		if err := os.WriteFile(filepath.Join(universe, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	worlds := ScanWorldFiles(dir)
	if len(worlds) != 3 {
		t.Fatalf("expected 3 worlds, got %d: %+v", len(worlds), worlds)
	}
	ids := map[string]string{}
	for _, w := range worlds {
		ids[w.ID] = w.Kind
	}
	if ids["CelestialWorld:824585749:776026749:76307464:2"] != "celestial" {
		t.Fatalf("celestial world missing: %+v", ids)
	}
	if ids["CelestialWorld:-103564293:793176548:-34805763:11"] != "celestial" {
		t.Fatalf("negative coordinate world missing: %+v", ids)
	}
	if ids["SystemWorld:824585749:776026749:76307464"] != "system" {
		t.Fatalf("system world missing: %+v", ids)
	}
}

func TestBotIDIsStableAndSafe(t *testing.T) {
	if got := BotID("CelestialWorld:1:2:3:4"); got != "CelestialWorld-1-2-3-4" {
		t.Fatalf("unexpected id: %q", got)
	}
	if BotID("CelestialWorld:1:2:3:4") != BotID("CelestialWorld:1:2:3:4") {
		t.Fatalf("bot id is not stable")
	}
	if got := BotID(""); got == "" {
		t.Fatalf("empty world should still yield an id")
	}
}

func TestBotAssignmentsRoundTrip(t *testing.T) {
	dir := t.TempDir()
	stateFile := filepath.Join(dir, "state", "bots.json")

	m := NewBotManager(BotConfig{StateFile: stateFile}, nil, nil)
	m.mu.Lock()
	m.bots["a"] = &botInstance{id: "a", world: "CelestialWorld:1:2:3:4", name: "AFK-a"}
	m.saveAssignmentsLocked()
	m.mu.Unlock()

	if _, err := os.Stat(stateFile); err != nil {
		t.Fatalf("state file was not written: %v", err)
	}

	got := m.loadAssignments()
	if len(got) != 1 || got[0].World != "CelestialWorld:1:2:3:4" || got[0].Name != "AFK-a" {
		t.Fatalf("unexpected assignments: %+v", got)
	}

	// A graceful shutdown must keep the list so Restore can bring it back.
	m.StopAll()
	if got := m.loadAssignments(); len(got) != 1 {
		t.Fatalf("shutdown erased the desired list: %+v", got)
	}

	// Explicitly stopping a bot does remove it.
	m2 := NewBotManager(BotConfig{StateFile: stateFile}, nil, nil)
	m2.mu.Lock()
	m2.bots["a"] = &botInstance{id: "a", world: "CelestialWorld:1:2:3:4", name: "AFK-a"}
	m2.saveAssignmentsLocked()
	m2.mu.Unlock()
	if err := m2.Stop("a"); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if got := m2.loadAssignments(); len(got) != 0 {
		t.Fatalf("stopping a bot did not persist: %+v", got)
	}
}
