// Copyright 2026 tsuru authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package secret

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	vaultapi "github.com/hashicorp/vault/api"
	"github.com/hashicorp/vault/api/auth/kubernetes"
	"github.com/tsuru/config"
	"github.com/tsuru/tsuru/log"
	"github.com/tsuru/tsuru/types/secret"
)

var _ secret.SecretStorage = &vaultStorage{}

// vaultStorage keeps the values in a KV v2 secrets engine of Vault. Each path
// of tsuru is one secret, and each variable is one key of it.
type vaultStorage struct {
	kv     *vaultapi.KVv2
	prefix string
}

// newVaultStorage reads secrets:vault and logs in to Vault.
func newVaultStorage(ctx context.Context) (*vaultStorage, error) {
	// DefaultConfig reads VAULT_ADDR and the other VAULT_ variables
	cfg := vaultapi.DefaultConfig()
	if cfg.Error != nil {
		return nil, fmt.Errorf("unable to read the vault configuration: %w", cfg.Error)
	}
	if address, _ := config.GetString("secrets:vault:address"); address != "" {
		cfg.Address = address
	}
	// NewClient reads VAULT_TOKEN
	client, err := vaultapi.NewClient(cfg)
	if err != nil {
		return nil, fmt.Errorf("unable to create the vault client: %w", err)
	}
	method, _ := config.GetString("secrets:vault:auth:method")
	switch method {
	case "token":
		if client.Token() == "" {
			return nil, errors.New("secrets:vault:auth:method is token, but VAULT_TOKEN is not set")
		}
	case "kubernetes":
		role, _ := config.GetString("secrets:vault:auth:role")
		auth, err := kubernetes.NewKubernetesAuth(role)
		if err != nil {
			return nil, fmt.Errorf("unable to read the kubernetes service account token: %w", err)
		}
		err = keepLoggedIn(ctx, client, auth)
		if err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("unknown vault auth method %q in secrets:vault:auth:method, the options are: kubernetes, token", method)
	}
	mount, _ := config.GetString("secrets:vault:mount")
	if mount == "" {
		mount = "secret"
	}
	prefix, _ := config.GetString("secrets:vault:path-prefix")
	return &vaultStorage{kv: client.KVv2(mount), prefix: strings.Trim(prefix, "/")}, nil
}

// keepLoggedIn logs in, then renews the token in the background while Vault
// allows it, and logs in again when the token reaches its maximum TTL.
func keepLoggedIn(ctx context.Context, client *vaultapi.Client, auth vaultapi.AuthMethod) error {
	// Login also sets the token of the client
	token, err := client.Auth().Login(ctx, auth)
	if err != nil {
		return fmt.Errorf("unable to log in to vault: %w", err)
	}
	go func() {
		for {
			watchToken(client, token)
			for {
				token, err = client.Auth().Login(ctx, auth)
				if err == nil {
					break
				}
				log.Errorf("[secret-storage] unable to log in to vault: %s", err)
				time.Sleep(10 * time.Second)
			}
		}
	}()
	return nil
}

// watchToken renews the token and returns when Vault does not renew it again.
func watchToken(client *vaultapi.Client, token *vaultapi.Secret) {
	watcher, err := client.NewLifetimeWatcher(&vaultapi.LifetimeWatcherInput{Secret: token})
	if err != nil {
		log.Errorf("[secret-storage] unable to renew the vault token: %s", err)
		return
	}
	go watcher.Start()
	defer watcher.Stop()
	for {
		select {
		case err := <-watcher.DoneCh():
			if err != nil {
				log.Errorf("[secret-storage] unable to renew the vault token: %s", err)
			}
			return
		case <-watcher.RenewCh():
		}
	}
}

func (s *vaultStorage) Enabled() bool { return true }

func (s *vaultStorage) path(path string) string {
	if s.prefix == "" {
		return path
	}
	return s.prefix + "/" + path
}

func (s *vaultStorage) Get(ctx context.Context, path string) (secret.Values, error) {
	kvSecret, err := s.kv.Get(ctx, s.path(path))
	if errors.Is(err, vaultapi.ErrSecretNotFound) {
		return secret.Values{}, nil
	}
	if err != nil {
		return nil, err
	}
	values := secret.Values{}
	// Data is nil when the latest version is deleted
	for name, value := range kvSecret.Data {
		str, ok := value.(string)
		if !ok {
			return nil, fmt.Errorf("the value of %q at %s in vault is not a string", name, path)
		}
		values[name] = str
	}
	return values, nil
}

func (s *vaultStorage) Put(ctx context.Context, path string, values secret.Values) error {
	data := make(map[string]any, len(values))
	for name, value := range values {
		data[name] = value
	}
	_, err := s.kv.Put(ctx, s.path(path), data)
	return err
}

// Delete removes the metadata of the path, which removes all of its versions.
func (s *vaultStorage) Delete(ctx context.Context, path string) error {
	return s.kv.DeleteMetadata(ctx, s.path(path))
}
