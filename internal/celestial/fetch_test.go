package celestial

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseSystemRealResponse(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("testdata", "system.bin"))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	bodies := ParseSystem(b)
	if len(bodies) < 10 {
		t.Fatalf("expected the whole system, got %d bodies: %+v", len(bodies), bodies)
	}
	terrestrial, moons := 0, 0
	for _, body := range bodies {
		if !strings.Contains(body.Name, "Melpomene 2-22T") {
			t.Fatalf("unexpected name %q", body.Name)
		}
		if body.Type == "" {
			t.Fatalf("no world type for %+v", body)
		}
		if body.Moon {
			moons++
		}
		if body.Type == "Terrestrial" {
			terrestrial++
			if body.Size == "" || body.Biome == "" {
				t.Fatalf("terrestrial without size/biome: %+v", body)
			}
		}
	}
	if terrestrial < 5 {
		t.Fatalf("expected terrestrial worlds, got %d: %+v", terrestrial, bodies)
	}
	if moons == 0 {
		t.Fatalf("no moons detected: %+v", bodies)
	}
}

func TestStripColors(t *testing.T) {
	if got := StripColors("Melpomene 2-22T ^green;I^white;"); got != "Melpomene 2-22T I" {
		t.Fatalf("strip failed: %q", got)
	}
}

func TestParseSystemGarbage(t *testing.T) {
	if got := ParseSystem([]byte("nothing here")); len(got) != 0 {
		t.Fatalf("unexpected: %+v", got)
	}
}
