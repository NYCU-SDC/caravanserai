package v1

import (
	"maps"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCheckProjectGroupIdentity(t *testing.T) {
	for _, scenario := range []string{"same", "change group", "remove group", "add group", "change environment", "remove environment", "change variant", "remove variant", "missing to empty", "ungrouped labels", "other labels"} {
		t.Run(scenario, func(t *testing.T) {
			current := &Project{Spec: ProjectSpec{GroupRef: "core"}, ObjectMeta: ObjectMeta{Labels: map[string]string{LabelEnvironment: "snapshot", LabelVariant: "pr-45"}}}
			next := *current
			next.Labels = maps.Clone(current.Labels)
			valid := false
			switch scenario {
			case "same":
				valid = true
			case "change group":
				next.Spec.GroupRef = "other"
			case "remove group":
				next.Spec.GroupRef = ""
			case "add group":
				current.Spec.GroupRef = ""
			case "change environment":
				next.Labels[LabelEnvironment] = "production"
			case "remove environment":
				delete(next.Labels, LabelEnvironment)
			case "change variant":
				next.Labels[LabelVariant] = "pr-46"
			case "remove variant":
				delete(next.Labels, LabelVariant)
			case "missing to empty":
				delete(current.Labels, LabelEnvironment)
				next.Labels[LabelEnvironment] = ""
			case "ungrouped labels":
				current.Spec.GroupRef = ""
				next.Spec.GroupRef = ""
				next.Labels[LabelEnvironment] = "other"
				next.Labels[LabelVariant] = "other"
				valid = true
			case "other labels":
				next.Labels["owner"] = "team"
				valid = true
			}
			err := CheckProjectGroupIdentity(current, &next)
			if valid {
				require.NoError(t, err)
			} else {
				assert.ErrorIs(t, err, ErrInvalidProjectGroup)
			}
		})
	}
}
