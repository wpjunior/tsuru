// Copyright 2026 tsuru authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Package google keeps the private environment variables of tsuru in Google
// Secret Manager.
package google

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"regexp"
	"strconv"

	secretmanager "cloud.google.com/go/secretmanager/apiv1"
	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"github.com/tsuru/config"
	"github.com/tsuru/tsuru/log"
	"github.com/tsuru/tsuru/types/secret"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// a secret ID is at most 255 characters, and the hash takes 65 of them
var validPrefix = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,190}$`)

// googleStorage keeps each path of tsuru in one secret of Secret Manager. The
// latest version of the secret holds the values of the path as JSON.
type googleStorage struct {
	client  *secretmanager.Client
	project string
	prefix  string
}

// New reads secrets:google and creates the client. It authenticates with the
// Application Default Credentials, such as Workload Identity on GKE. opts are
// for tests.
func New(ctx context.Context, opts ...option.ClientOption) (secret.SecretStorage, error) {
	project, _ := config.GetString("secrets:google:project")
	if project == "" {
		return nil, errors.New("secrets:storage is google, but secrets:google:project is not set")
	}
	prefix, _ := config.GetString("secrets:google:prefix")
	if prefix == "" {
		prefix = "tsuru"
	}
	if !validPrefix.MatchString(prefix) {
		return nil, fmt.Errorf("invalid secrets:google:prefix %q: use 1 to 190 letters, digits, - or _", prefix)
	}
	client, err := secretmanager.NewClient(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("unable to create the google secret manager client: %w", err)
	}
	return &googleStorage{client: client, project: project, prefix: prefix}, nil
}

func (s *googleStorage) Enabled() bool { return true }

// secretID returns the ID of the secret of a path. A secret ID cannot have a
// "/", so the ID has a hash of the path. The secret keeps the path in an
// annotation.
func (s *googleStorage) secretID(p string) string {
	hash := sha256.Sum256([]byte(p))
	return s.prefix + "-" + hex.EncodeToString(hash[:])
}

func (s *googleStorage) secretName(p string) string {
	return "projects/" + s.project + "/secrets/" + s.secretID(p)
}

func (s *googleStorage) Get(ctx context.Context, p string) (secret.Values, error) {
	resp, err := s.client.AccessSecretVersion(ctx, &secretmanagerpb.AccessSecretVersionRequest{
		Name: s.secretName(p) + "/versions/latest",
	})
	if status.Code(err) == codes.NotFound {
		return secret.Values{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("unable to read %s from google secret manager: %w", p, err)
	}
	values := secret.Values{}
	err = json.Unmarshal(resp.GetPayload().GetData(), &values)
	if err != nil {
		return nil, fmt.Errorf("unable to decode %s from google secret manager: %w", p, err)
	}
	return values, nil
}

// Put adds a version with the values, creating the secret on the first Put.
// Then it destroys the older versions, so that a removed value does not stay
// in the history.
func (s *googleStorage) Put(ctx context.Context, p string, values secret.Values) error {
	data, err := json.Marshal(values)
	if err != nil {
		return err
	}
	add := func() (*secretmanagerpb.SecretVersion, error) {
		return s.client.AddSecretVersion(ctx, &secretmanagerpb.AddSecretVersionRequest{
			Parent:  s.secretName(p),
			Payload: &secretmanagerpb.SecretPayload{Data: data},
		})
	}
	version, err := add()
	if status.Code(err) == codes.NotFound {
		_, err = s.client.CreateSecret(ctx, &secretmanagerpb.CreateSecretRequest{
			Parent:   "projects/" + s.project,
			SecretId: s.secretID(p),
			Secret: &secretmanagerpb.Secret{
				Replication: &secretmanagerpb.Replication{
					Replication: &secretmanagerpb.Replication_Automatic_{Automatic: &secretmanagerpb.Replication_Automatic{}},
				},
				Labels:      map[string]string{"managed-by": "tsuru"},
				Annotations: map[string]string{"tsuru-path": p},
			},
		})
		// another tsurud can create it at the same time
		if err != nil && status.Code(err) != codes.AlreadyExists {
			return fmt.Errorf("unable to create the secret of %s in google secret manager: %w", p, err)
		}
		version, err = add()
	}
	if err != nil {
		return fmt.Errorf("unable to write %s to google secret manager: %w", p, err)
	}
	// The values are saved. An old version does no harm, and the next Put
	// destroys it, so this error does not fail the Put.
	if err = s.destroyOlderVersions(ctx, p, version.GetName()); err != nil {
		log.Errorf("[secret-storage] unable to destroy the old versions of %s in google secret manager: %s", p, err)
	}
	return nil
}

// destroyOlderVersions destroys the enabled versions with a lower number than
// newest. It never destroys a newer version, which a concurrent Put can add.
func (s *googleStorage) destroyOlderVersions(ctx context.Context, p, newest string) error {
	newestNumber, err := strconv.Atoi(path.Base(newest))
	if err != nil {
		return fmt.Errorf("unexpected version name %q", newest)
	}
	it := s.client.ListSecretVersions(ctx, &secretmanagerpb.ListSecretVersionsRequest{
		Parent: s.secretName(p),
		Filter: "state:ENABLED",
	})
	for {
		version, err := it.Next()
		if errors.Is(err, iterator.Done) {
			return nil
		}
		if err != nil {
			return err
		}
		number, err := strconv.Atoi(path.Base(version.GetName()))
		if err != nil || number >= newestNumber {
			continue
		}
		_, err = s.client.DestroySecretVersion(ctx, &secretmanagerpb.DestroySecretVersionRequest{Name: version.GetName()})
		if err != nil {
			return err
		}
	}
}

// Delete deletes the secret of the path with all of its versions.
func (s *googleStorage) Delete(ctx context.Context, p string) error {
	err := s.client.DeleteSecret(ctx, &secretmanagerpb.DeleteSecretRequest{Name: s.secretName(p)})
	if status.Code(err) == codes.NotFound {
		return nil
	}
	if err != nil {
		return fmt.Errorf("unable to delete %s from google secret manager: %w", p, err)
	}
	return nil
}
