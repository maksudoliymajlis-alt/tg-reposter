package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestStore_EnsureAdminAndDynamicChannels(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.json")
	store, err := LoadOrCreate(p, 0)
	if err != nil {
		t.Fatal(err)
	}

	ok, newly, err := store.EnsureAdmin(111)
	if err != nil || !ok || !newly {
		t.Fatalf("expected first user 111 to bind as admin, got ok=%v newly=%v err=%v", ok, newly, err)
	}
	ok2, newly2, _ := store.EnsureAdmin(222)
	if ok2 || newly2 {
		t.Fatalf("expected stranger 222 to be denied")
	}
	if !store.IsOwner(111) || store.IsOwner(222) {
		t.Fatalf("expected 111 to be owner")
	}

	// Owner adds second admin; cannot remove owner; can remove second admin.
	if added, err := store.AddAdmin(222, "Ali (@ali)"); err != nil || !added {
		t.Fatalf("AddAdmin(222) failed: added=%v err=%v", added, err)
	}
	if !store.IsAdmin(222) || store.IsOwner(222) {
		t.Fatalf("expected 222 to be non-owner admin")
	}
	if removed, err := store.RemoveAdmin(111); err == nil || removed {
		t.Fatalf("expected removing owner 111 to fail, got removed=%v err=%v", removed, err)
	}
	if removed, err := store.RemoveAdmin(222); err != nil || !removed || store.IsAdmin(222) {
		t.Fatalf("expected removing admin 222 to succeed, got removed=%v err=%v", removed, err)
	}

	err = store.Update(func(c *Config) {
		c.SourceChannels = []SourceChannel{
			{
				ID: -1001, Title: "Src1", Username: "source_one", Enabled: true,
				Targets: []TargetChannel{
					{ID: -1002, Title: "Dup1", Username: "dup_one", Enabled: true},
				},
			},
			{
				ID: -1009, Title: "Src2", Username: "source_two", Enabled: false,
				Targets: []TargetChannel{
					{ID: -1010, Title: "Dup2", Username: "dup_two", Enabled: true},
				},
			},
		}
	})
	if err != nil {
		t.Fatal(err)
	}

	reloaded, err := LoadOrCreate(p, 0)
	if err != nil {
		t.Fatal(err)
	}
	snap := reloaded.Snapshot()
	if len(snap.SourceChannels) != 2 || snap.SourceChannels[0].Username != "source_one" {
		t.Fatalf("source channels not persisted: %+v", snap.SourceChannels)
	}
	if snap.Userbot.Mode != UserbotModeAuto || snap.Userbot.Phone != "" || snap.Userbot.AutoCleanDMHours != 12 {
		t.Fatalf("unexpected userbot defaults: %+v", snap.Userbot)
	}
	if !snap.LogDisabled || !snap.Filter.Enabled || snap.Filter.Strictness != FilterStrictnessBalanced {
		t.Fatalf("unexpected filter/log defaults: logDisabled=%v filter=%+v", snap.LogDisabled, snap.Filter)
	}
	if err := reloaded.SetLastSeenChannelMsg(-1001, 42); err != nil {
		t.Fatal(err)
	}
	if got := reloaded.LastSeenChannelMsg(-1001); got != 42 {
		t.Fatalf("expected last msg 42, got %d", got)
	}
	if err := reloaded.SetLastSeenChannelMsg(-1001, 10); err != nil {
		t.Fatal(err)
	}
	if got := reloaded.LastSeenChannelMsg(-1001); got != 42 {
		t.Fatalf("expected last msg to stay 42, got %d", got)
	}
}

func TestLoadOrCreate_MigratesLegacySingleSource(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.json")
	legacy := `{"admin_ids":[111],"enabled":true,"source_channel":{"id":-100123,"title":"Legacy","username":"legacy"},"target_channels":[{"id":-100456,"title":"Dup","username":"dup","enabled":true}]}`
	if err := os.WriteFile(p, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := LoadOrCreate(p, 0)
	if err != nil {
		t.Fatal(err)
	}
	snap := store.Snapshot()
	if snap.SourceChannel != nil || len(snap.TargetChannels) != 0 || len(snap.SourceChannels) != 1 || snap.SourceChannels[0].ID != -100123 || len(snap.SourceChannels[0].Targets) != 1 {
		t.Fatalf("legacy source+targets migration failed: %+v", snap)
	}
}
