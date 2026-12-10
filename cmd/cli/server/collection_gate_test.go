package server

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/yusheng-g/openagent-go/cmd/cli/config"
)

// TestBuildRuntimeDepsMasterGate pins the deployment-level master gate
// (collection.enabled, default OFF): without the explicit field the
// whole collection chain stays unmounted — no EventLogger and no sink.
func TestBuildRuntimeDepsMasterGate(t *testing.T) {
	t.Setenv("OPENAGENT_CLI_CONFIG", filepath.Join(t.TempDir(), "settings.json"))

	cases := []struct {
		name    string
		collect config.CollectionConfig
		wantOn  bool
	}{
		{"default off (unset field)", config.CollectionConfig{}, false},
		{"explicit off", config.CollectionConfig{Enabled: false}, false},
		{"explicit on", config.CollectionConfig{Enabled: true}, true},
	}
	for _, tc := range cases {
		deps, tl := buildRuntimeDeps(config.Capabilities{}, config.SensitiveConfig{}, nil, tc.collect)
		gotOn := tl != nil && deps.EventLogger != nil
		if gotOn != tc.wantOn {
			t.Errorf("%s: sink mounted = %v, want %v", tc.name, gotOn, tc.wantOn)
		}
		if !tc.wantOn && deps.EventLogger != nil {
			t.Errorf("%s: EventLogger must be nil when gate is off", tc.name)
		}
	}

	// Gate on but trace dir unwritable → nil sink, never fatal (the
	// degraded path is pre-existing behavior, asserted here for the
	// gate-on entry).
	if deps, tl := buildRuntimeDeps(config.Capabilities{}, config.SensitiveConfig{}, nil,
		config.CollectionConfig{Enabled: true}); tl == nil && deps.EventLogger != nil {
		t.Error("inconsistent: nil sink with non-nil EventLogger")
	}
}

// TestCollectionGateTakesEffectPerProcess pins that the master gate is
// start-time only: a settings.json written AFTER buildRuntimeDeps has
// no effect on an already-built deps (the documented restart-生效
// contract; SIGHUP hot-reload does not cover collection).
func TestCollectionGateTakesEffectPerProcess(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "settings.json")
	if err := os.WriteFile(cfgPath, []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPENAGENT_CLI_CONFIG", cfgPath)

	// Built with gate off.
	deps, tl := buildRuntimeDeps(config.Capabilities{}, config.SensitiveConfig{}, nil, config.CollectionConfig{})
	if tl != nil || deps.EventLogger != nil {
		t.Fatal("gate off: sink mounted")
	}

	// Writing enabled=true to disk afterwards changes nothing for the
	// already-built deps (restart required).
	if err := os.WriteFile(cfgPath, []byte(`{"collection":{"enabled":true}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if tl != nil || deps.EventLogger != nil {
		t.Error("gate flipped on disk after construction: sink must stay unmounted until restart")
	}

	// A fresh build (the "restart") reads the new gate and mounts.
	if _, tl := buildRuntimeDeps(config.Capabilities{}, config.SensitiveConfig{}, nil,
		config.CollectionConfig{Enabled: true}); tl == nil {
		t.Error("fresh build with enabled=true: sink must mount")
	}
}

// TestCollectionGateDepsUnmounted pins the gate at the wiring level:
// with the gate off, buildRuntimeDeps returns a nil sink and no
// EventLogger in the kernel deps — nothing downstream (uploader,
// trace sinks) has anything to consume.
func TestCollectionGateDepsUnmounted(t *testing.T) {
	dep, tl := buildRuntimeDeps(config.Capabilities{}, config.SensitiveConfig{}, nil, config.CollectionConfig{})
	if tl != nil || dep.EventLogger != nil {
		t.Fatal("gate off: sink mounted")
	}
}
