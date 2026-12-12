package v1

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	"github.com/invopop/jsonschema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidateProjectGroupSpec(t *testing.T) {
	for _, tc := range []struct {
		name, domain, scope, ttl string
		valid                    bool
	}{
		{"minimal", "example.com", "", "", true},
		{"defaults", "core-system.sdc.nycu.club", "Internal", "168h", true},
		{"fractional TTL", "a", "Internal", "1.5h", true},
		{"compound TTL", "example.com", "", "1h30m", true},
		{"positive fractional second", "example.com", "", "0.1s", true},
		{"maximum label", strings.Repeat("a", 63) + ".com", "", "", true},
		{"maximum domain", strings.Repeat("a", 63) + "." + strings.Repeat("b", 63) + "." + strings.Repeat("c", 63) + "." + strings.Repeat("d", 61), "", "", true},
		{"missing domain", "", "", "", false},
		{"wildcard", "*.example.com", "", "", false},
		{"URL", "https://example.com", "", "", false},
		{"uppercase", "EXAMPLE.com", "", "", false},
		{"empty label", "a..com", "", "", false},
		{"leading hyphen", "-a.com", "", "", false},
		{"trailing hyphen", "a-.com", "", "", false},
		{"trailing dot", "a.com.", "", "", false},
		{"underscore", "a_b.com", "", "", false},
		{"long label", strings.Repeat("a", 64) + ".com", "", "", false},
		{"long domain", strings.Repeat("a.", 127) + "a", "", "", false},
		{"unknown scope", "example.com", "Unknown", "", false},
		{"public unsupported", "example.com", "Public", "", false},
		{"zero TTL", "example.com", "", "0s", false},
		{"negative TTL", "example.com", "", "-1h", false},
		{"invalid TTL", "example.com", "", "7d", false},
		{"overflow TTL", "example.com", "", "999999999999h", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := ProjectGroupSpec{BaseDomain: tc.domain, Defaults: ProjectGroupDefaults{IngressScope: IngressScope(tc.scope)}}
			if tc.ttl != "" {
				spec.Lifecycle.TTLByEnvironment = map[string]string{"snapshot": tc.ttl}
			}
			if tc.valid {
				require.NoError(t, ValidateProjectGroupSpec(spec))
			} else {
				require.Error(t, ValidateProjectGroupSpec(spec))
			}
		})
	}
	for _, ttl := range []string{"", "0", "0.0h"} {
		require.Error(t, ValidateProjectGroupSpec(ProjectGroupSpec{BaseDomain: "example.com", Lifecycle: ProjectGroupLifecycle{TTLByEnvironment: map[string]string{"snapshot": ttl}}}))
	}
}

func TestProjectGroupRefSerialization(t *testing.T) {
	for _, ref := range []string{"", "missing-group"} {
		raw, err := json.Marshal(ProjectSpec{GroupRef: ref})
		require.NoError(t, err)
		var decoded ProjectSpec
		require.NoError(t, json.Unmarshal(raw, &decoded))
		assert.Equal(t, ref, decoded.GroupRef)
		if ref == "" {
			assert.NotContains(t, string(raw), "groupRef")
		}
	}
}

func TestProjectGroupDomainSchema(t *testing.T) {
	reflector := &jsonschema.Reflector{DoNotReference: true}
	schema := reflector.Reflect(&ProjectGroupSpec{})
	domain, ok := schema.Properties.Get("baseDomain")
	require.True(t, ok)
	pattern, err := regexp.Compile(domain.Pattern)
	require.NoError(t, err, "schema patterns must survive generation intact")
	assert.Equal(t, uint64(1), *domain.MinLength)
	assert.Equal(t, uint64(253), *domain.MaxLength)
	assert.True(t, pattern.MatchString("core-system.example.com"))
	assert.False(t, pattern.MatchString("*.example.com"))
	assert.False(t, pattern.MatchString("a..com"))
	assert.False(t, pattern.MatchString(strings.Repeat("a", 64)+".com"))
}
