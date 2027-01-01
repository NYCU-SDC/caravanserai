package handler

import (
	"fmt"
	"testing"

	v1 "NYCU-SDC/caravanserai/api/v1"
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

func TestInvalidProjectGroupProblem(t *testing.T) {
	p := NewProblemMapping()(fmt.Errorf("%w: variant cannot change", v1.ErrInvalidProjectGroup))
	assert.Equal(t, 422, p.Status)
	assert.Contains(t, p.Detail, "variant cannot change")
}
