package profile

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A profile that only holds a local camera is saved, and the camera's
// password survives a restart without ever showing in the public JSON.
func TestLocalCameras_RoundTripAndRedaction(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "p.enc")
	key := []byte("01234567890123456789012345678901")
	pm := NewManager(path, key)
	added := time.Date(2026, 12, 18, 0, 30, 0, 0, time.UTC)
	if _, err := pm.Update(ctx, func(p *Profile) error {
		p.LocalCameras = map[string]LocalCamera{"local-0000000001": {
			ID: "local-0000000001", Name: "Garden", Host: "192.168.0.146", RTSPPort: 554, Path: "/stream1",
			Username: "viewer", Password: "s3cret-pass", ONVIFPort: 2020, StreamName: "garden", AddedAt: added,
		}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	loaded, err := NewManager(path, key).Load(ctx)
	if err != nil {
		t.Fatalf("a profile with only a local camera was not saved: %v", err)
	}
	got, ok := loaded.LocalCameras["local-0000000001"]
	if !ok {
		t.Fatalf("local camera lost on reload: %+v", loaded.LocalCameras)
	}
	want := LocalCamera{ID: "local-0000000001", Name: "Garden", Host: "192.168.0.146", RTSPPort: 554, Path: "/stream1",
		Username: "viewer", Password: "s3cret-pass", ONVIFPort: 2020, StreamName: "garden", AddedAt: added}
	if got != want {
		t.Fatalf("reloaded camera = %#v", got.View())
	}
	if len(loaded.Cameras) != 0 {
		t.Fatalf("a local camera must not appear among the Osaio cameras: %v", loaded.Cameras)
	}

	public, err := json.Marshal(loaded)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(public), "s3cret-pass") {
		t.Fatalf("public JSON carries the password: %s", public)
	}
	if !strings.Contains(string(public), `"has_password":true`) || !strings.Contains(string(public), `"host":"192.168.0.146"`) {
		t.Fatalf("public JSON misses the local camera: %s", public)
	}

	// a clone is independent
	cp := loaded.Clone()
	delete(cp.LocalCameras, "local-0000000001")
	if len(loaded.LocalCameras) != 1 {
		t.Fatal("Clone shares the LocalCameras map")
	}
}
