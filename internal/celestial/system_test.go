package celestial

import (
	"os"
	"path/filepath"
	"testing"
)

func TestExtractObjectsFromRealSaves(t *testing.T) {
	cases := map[string][]string{
		"sample.system":   {"outlawmine"},
		"stations.system": {"spacestation_electronics", "fcultistship", "anomaly", "GGK-576"},
		"botship.system":  nil,
	}
	for name, want := range cases {
		b, err := os.ReadFile(filepath.Join("testdata", name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		objs := ExtractObjects(b)
		if len(objs) == 0 {
			t.Fatalf("%s: no objects", name)
		}
		found := map[string]bool{}
		for _, o := range objs {
			if o.Name != "" {
				found[o.Name] = true
			}
			if o.Display != "" {
				found[o.Display] = true
			}
		}
		for _, w := range want {
			if !found[w] {
				t.Fatalf("%s: missing %q in %+v", name, w, objs)
			}
		}
		// Every decoded name must look like an asset name, never random bytes.
		for _, o := range objs {
			if o.Name != "" && !nameRE.MatchString(o.Name) {
				t.Fatalf("%s: suspicious name %q", name, o.Name)
			}
		}
	}
}

func TestExtractObjectsIgnoresGarbage(t *testing.T) {
	if got := ExtractObjects([]byte("not a save file")); len(got) != 0 {
		t.Fatalf("unexpected objects: %+v", got)
	}
	if got := ExtractObjects(nil); len(got) != 0 {
		t.Fatalf("unexpected objects: %+v", got)
	}
}

func TestReadSystemObjectsCaches(t *testing.T) {
	path := filepath.Join("testdata", "stations.system")
	a, err := ReadSystemObjects(path)
	if err != nil {
		t.Fatalf("first read: %v", err)
	}
	b, err := ReadSystemObjects(path)
	if err != nil {
		t.Fatalf("second read: %v", err)
	}
	if len(a) != len(b) {
		t.Fatalf("cache changed the result: %d vs %d", len(a), len(b))
	}
	if _, err := ReadSystemObjects(filepath.Join("testdata", "nope.system")); err == nil {
		t.Fatal("expected an error for a missing file")
	}
}
