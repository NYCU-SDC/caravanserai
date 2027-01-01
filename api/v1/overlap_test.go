package v1

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The overlap setting is read from and written to spec.overlap.
func TestProjectOverlapJSONWireContract(t *testing.T) {
	t.Run("decode public overlap field", func(t *testing.T) {
		var project Project
		err := json.Unmarshal([]byte(`{"spec":{"services":[{"name":"worker","image":"worker:1"}],"overlap":"Forbid"}}`), &project)
		require.NoError(t, err)

		assert.Equal(t, OverlapForbid, project.Spec.Overlap)
		assert.True(t, project.Spec.ForbidsOverlap(), "a JSON request forbidding overlap must retain that restriction")
	})

	t.Run("encode public overlap field", func(t *testing.T) {
		project := Project{Spec: ProjectSpec{
			Services: []ServiceDef{{Name: "worker", Image: "worker:1"}},
			Overlap:  OverlapForbid,
		}}
		data, err := json.Marshal(project)
		require.NoError(t, err)

		// Decode independently of ProjectSpec so a renamed field cannot pass
		// simply because both sides of a round trip use the same Go type.
		var wire struct {
			Spec map[string]json.RawMessage `json:"spec"`
		}
		require.NoError(t, json.Unmarshal(data, &wire))
		require.Contains(t, wire.Spec, "overlap", "JSON consumers expect spec.overlap")
		assert.JSONEq(t, `"Forbid"`, string(wire.Spec["overlap"]))
	})
}
