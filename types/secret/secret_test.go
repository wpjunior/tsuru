// Copyright 2026 tsuru authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package secret

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNoopStorage(t *testing.T) {
	ctx := context.Background()
	s := NoopStorage{}
	require.False(t, s.Enabled())
	_, err := s.Get(ctx, "apps/myapp")
	require.ErrorIs(t, err, ErrNotEnabled)
	require.ErrorIs(t, s.Put(ctx, "apps/myapp", Values{"A": "1"}), ErrNotEnabled)
	require.ErrorIs(t, s.Delete(ctx, "apps/myapp"), ErrNotEnabled)
}

func TestMockSecretStorage(t *testing.T) {
	ctx := context.Background()
	s := &MockSecretStorage{}
	require.True(t, s.Enabled())

	got, err := s.Get(ctx, "apps/myapp")
	require.NoError(t, err)
	require.Empty(t, got)

	values := Values{"A": "1", "B": "2"}
	require.NoError(t, s.Put(ctx, "apps/myapp", values))
	values["A"] = "changed by the caller"

	got, err = s.Get(ctx, "apps/myapp")
	require.NoError(t, err)
	require.Equal(t, Values{"A": "1", "B": "2"}, got)
	got["B"] = "changed by the caller"

	// Put replaces the whole content of path
	require.NoError(t, s.Put(ctx, "apps/myapp", Values{"B": "2"}))
	got, err = s.Get(ctx, "apps/myapp")
	require.NoError(t, err)
	require.Equal(t, Values{"B": "2"}, got)

	require.NoError(t, s.Delete(ctx, "apps/myapp"))
	got, err = s.Get(ctx, "apps/myapp")
	require.NoError(t, err)
	require.Empty(t, got)

	require.False(t, (&MockSecretStorage{Disabled: true}).Enabled())
}

func TestFromStorage(t *testing.T) {
	enabled := &MockSecretStorage{}
	tests := []struct {
		name    string
		storage SecretStorage
		marker  *Marker
		want    bool
		wantErr bool
	}{
		{"noop, no marker", NoopStorage{}, nil, false, false},
		{"noop, not pruned", NoopStorage{}, &Marker{Backend: "vault"}, false, false},
		{"noop, pruned", NoopStorage{}, &Marker{Backend: "vault", Pruned: true}, false, true},
		{"enabled, no marker", enabled, nil, false, false},
		{"enabled, not pruned", enabled, &Marker{Backend: "vault"}, true, false},
		{"enabled, pruned", enabled, &Marker{Backend: "vault", Pruned: true}, true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := FromStorage(tt.storage, tt.marker)
			require.Equal(t, tt.wantErr, err != nil)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestPaths(t *testing.T) {
	require.Equal(t, "apps/myapp", Path("apps", "myapp"))
	require.Equal(t, "apps/myapp/services/mysql/db1", ServicePath("apps", "myapp", "mysql", "db1"))
}
