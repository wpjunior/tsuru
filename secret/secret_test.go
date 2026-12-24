// Copyright 2026 tsuru authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package secret

import (
	"testing"

	"github.com/tsuru/config"
)

func TestSecretServiceUnknownStorage(t *testing.T) {
	config.Set("secrets:storage", "other")
	defer config.Unset("secrets:storage")
	if _, err := SecretService(); err == nil {
		t.Error("expected an error for an unknown storage")
	}
}
