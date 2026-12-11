package config

import "testing"

func TestBoardEnabledAtStartup(t *testing.T) {
	for _, test := range []struct {
		name  string
		field string
		want  bool
	}{
		{name: "omitted"},
		{name: "disabled", field: `,"board_enabled":false`},
		{name: "enabled", field: `,"board_enabled":true`, want: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			data := `{"node_id":"n1","state_dir":"/tmp/state","repos":[]` + test.field + `}`
			cfg, err := Parse([]byte(data))
			if err != nil || cfg.BoardEnabled != test.want {
				t.Fatalf("BoardEnabled = %t, err = %v, want %t", cfg.BoardEnabled, err, test.want)
			}
		})
	}
}

func TestBoardSettingIsIgnoredByHotReload(t *testing.T) {
	path := writeTempConfig(t, `{"node_id":"n1","state_dir":"/tmp/state","repos":[],"max_concurrent_tasks":6,"board_enabled":"invalid"}`)
	got, err := ReloadSettings(path)
	if err != nil || got.Capacity != 6 {
		t.Fatalf("ReloadSettings capacity = %d, err = %v", got.Capacity, err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("startup config accepted invalid board_enabled")
	}
}
