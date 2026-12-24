// Copyright 2026 tsuru authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package secret

import (
	"context"
	"maps"
	"os"
	"testing"

	"github.com/tsuru/config"
	"github.com/tsuru/tsuru/types/secret"
)

func setConfig(t *testing.T, values map[string]any) {
	for key, value := range values {
		config.Set(key, value)
		t.Cleanup(func() { config.Unset(key) })
	}
}

func TestSecretServiceConfigErrors(t *testing.T) {
	setConfig(t, map[string]any{"secrets:storage": "other"})
	if _, err := SecretService(); err == nil {
		t.Error("expected an error for an unknown storage")
	}
	setConfig(t, map[string]any{"secrets:storage": "vault", "secrets:vault:auth:method": "other"})
	if _, err := SecretService(); err == nil {
		t.Error("expected an error for an unknown auth method")
	}
}

// TestVaultStorage runs against a real Vault, for example:
//
//	vault server -dev -dev-root-token-id=root
//	VAULT_ADDR=http://127.0.0.1:8200 VAULT_TOKEN=root go test ./secret/
func TestVaultStorage(t *testing.T) {
	if os.Getenv("VAULT_ADDR") == "" || os.Getenv("VAULT_TOKEN") == "" {
		t.Skip("set VAULT_ADDR and VAULT_TOKEN to run the tests against a vault server")
	}
	setConfig(t, map[string]any{
		"secrets:storage":           "vault",
		"secrets:vault:auth:method": "token",
		"secrets:vault:path-prefix": "tsuru-test",
	})
	s, err := SecretService()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	path := secret.ServicePath("apps", "myapp", "service", "instance")
	assertValues := func(want secret.Values) {
		t.Helper()
		got, err := s.Get(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		if !maps.Equal(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
	if err = s.Delete(ctx, path); err != nil {
		t.Fatal(err)
	}
	assertValues(secret.Values{})

	if err = s.Put(ctx, path, secret.Values{"A": "1", "B": "2"}); err != nil {
		t.Fatal(err)
	}
	assertValues(secret.Values{"A": "1", "B": "2"})

	// Put replaces the whole content
	if err = s.Put(ctx, path, secret.Values{"A": "3"}); err != nil {
		t.Fatal(err)
	}
	assertValues(secret.Values{"A": "3"})

	if err = s.Delete(ctx, path); err != nil {
		t.Fatal(err)
	}
	assertValues(secret.Values{})
}
