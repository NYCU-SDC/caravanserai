package config

import (
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Each setting names its environment variable in a tag that nothing reads, and
// a loader that has to be extended by hand. AGENT_DATA_ROOT and
// AGENT_MIN_FREE_BYTES had the tag only: setting them did nothing, silently.
func TestEveryDeclaredEnvVarIsRead(t *testing.T) {
	t.Run("agent", func(t *testing.T) {
		requireEnvVarsRead(t, func() (any, error) { return AgentFromEnv(&AgentConfig{}, NewConfigLogger()) })
	})
	t.Run("server", func(t *testing.T) {
		requireEnvVarsRead(t, func() (any, error) { return FromEnv(&Config{}, NewConfigLogger()) })
	})
}

func requireEnvVarsRead(t *testing.T, load func() (any, error)) {
	t.Helper()
	cfg, err := load()
	require.NoError(t, err)
	typ := reflect.TypeOf(cfg).Elem()
	checked := 0
	for i := range typ.NumField() {
		field := typ.Field(i)
		name := field.Tag.Get("envconfig")
		if name == "" {
			continue
		}
		checked++
		t.Run(name, func(t *testing.T) {
			raw, want := "set", any("set")
			switch {
			case field.Type == reflect.TypeFor[time.Duration]():
				raw, want = "7s", 7*time.Second
			case field.Type.Kind() == reflect.Bool:
				raw, want = "true", true
			case field.Type.Kind() == reflect.Uint64:
				raw, want = "7", uint64(7)
			}
			t.Setenv(name, raw)
			cfg, err := load()
			require.NoError(t, err)
			assert.Equal(t, want, reflect.ValueOf(cfg).Elem().Field(i).Interface())
		})
	}
	require.Positive(t, checked)
}

func TestAgentMinFreeBytesFromEnv(t *testing.T) {
	for raw, want := range map[string]uint64{"0": 0, "5": 5, "2GiB": 9, "": 9} {
		t.Run(raw, func(t *testing.T) {
			t.Setenv("AGENT_MIN_FREE_BYTES", raw)
			cfg, err := AgentFromEnv(&AgentConfig{MinFreeBytes: 9}, NewConfigLogger())
			require.NoError(t, err)
			assert.Equal(t, want, cfg.MinFreeBytes)
		})
	}
}
