package v1

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestResolveIngressHost(t *testing.T) {
	for _, tc := range []struct{ host, project, want string }{
		{"web", "app", "web.app.local"},
		{"web", "other", "web.other.local"},
		{"", "app", ".app.local"},
		{"api.example.com", "app", "api.example.com"},
		{"api.internal", "app", "api.internal"},
		{"API.example.com", "app", "API.example.com"},
	} {
		assert.Equal(t, tc.want, ResolveIngressHost(tc.host, tc.project))
	}
}
