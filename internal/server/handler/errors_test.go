package handler

import (
	"fmt"
	"testing"

	"NYCU-SDC/caravanserai/internal/store"

	"github.com/stretchr/testify/assert"
)

func TestHostnameConflictProblem(t *testing.T) {
	err := fmt.Errorf("%w: %q", store.ErrHostnameConflict, "web.example.com")
	p := NewProblemMapping()(err)
	assert.Equal(t, 409, p.Status)
	assert.Equal(t, "Conflict", p.Title)
	assert.Contains(t, p.Detail, "web.example.com")
	assert.NotErrorIs(t, err, store.ErrAlreadyExists)
}
