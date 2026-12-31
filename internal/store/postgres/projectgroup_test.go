package postgres

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"NYCU-SDC/caravanserai/internal/store"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type groupRow struct {
	values []any
	err    error
}

func (r groupRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	for i, value := range r.values {
		reflect.ValueOf(dest[i]).Elem().Set(reflect.ValueOf(value))
	}
	return nil
}

func TestScanProjectGroup(t *testing.T) {
	now := time.Now().UTC()
	values := []any{"core", "default", "server-uid", int64(3), []byte(`{"baseDomain":"example.com"}`), []byte(`{}`), []byte(`{"team":"core"}`), []byte(`{"source":"git"}`), now, now}
	group, err := scanProjectGroup(groupRow{values: values})
	require.NoError(t, err)
	assert.Equal(t, "ProjectGroup", group.Kind)
	assert.Equal(t, "server-uid", group.UID)
	assert.Equal(t, int64(3), group.ResourceVersion)
	assert.Equal(t, "example.com", group.Spec.BaseDomain)
	assert.Equal(t, "core", group.Labels["team"])
	assert.Equal(t, "git", group.Annotations["source"])
	assert.Equal(t, now, group.CreatedAt)
	for _, index := range []int{4, 5, 6, 7} {
		corrupt := append([]any(nil), values...)
		corrupt[index] = []byte(`{`)
		_, err := scanProjectGroup(groupRow{values: corrupt})
		require.Error(t, err, "corrupt JSON column %d must not silently disappear", index)
	}
	_, err = scanProjectGroup(groupRow{err: pgx.ErrNoRows})
	assert.ErrorIs(t, err, store.ErrNotFound)
	dbErr := errors.New("database unavailable")
	_, err = scanProjectGroup(groupRow{err: dbErr})
	assert.ErrorIs(t, err, dbErr)
}
