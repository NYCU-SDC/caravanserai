package postgres

import (
	"testing"

	v1 "NYCU-SDC/caravanserai/api/v1"

	"github.com/stretchr/testify/assert"
)

func TestProjectHosts(t *testing.T) {
	project := &v1.Project{ObjectMeta: v1.ObjectMeta{Name: "app"}}
	assert.NotNil(t, projectHosts(project), "an empty set must encode as a SQL array, not NULL")
	project.Spec.Ingress = []v1.IngressDef{
		{Host: "z.example.com"}, {Host: "web"}, {Host: "a.example.com"},
		{Host: "web"}, {Host: "web.app.local"}, {Host: ""},
	}
	assert.Equal(t, []string{".app.local", "a.example.com", "web.app.local", "z.example.com"}, projectHosts(project))
	assert.Equal(t, "z.example.com", project.Spec.Ingress[0].Host, "sorting claims must not change ingress order")
}
