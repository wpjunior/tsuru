// Copyright 2026 tsuru authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package google

import (
	"context"
	"fmt"
	"maps"
	"net"
	"strings"
	"sync"
	"testing"

	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"github.com/tsuru/config"
	"github.com/tsuru/tsuru/types/secret"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

// fakeServer keeps secrets in memory and serves the calls that the storage
// makes. versions[secret][i] is version i+1, and nil is a destroyed version.
type fakeServer struct {
	secretmanagerpb.UnimplementedSecretManagerServiceServer
	mu          sync.Mutex
	annotations map[string]map[string]string
	versions    map[string][][]byte
}

func (f *fakeServer) CreateSecret(_ context.Context, req *secretmanagerpb.CreateSecretRequest) (*secretmanagerpb.Secret, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	name := req.Parent + "/secrets/" + req.SecretId
	if _, ok := f.versions[name]; ok {
		return nil, status.Error(codes.AlreadyExists, name)
	}
	f.versions[name] = [][]byte{}
	f.annotations[name] = req.Secret.Annotations
	return &secretmanagerpb.Secret{Name: name}, nil
}

func (f *fakeServer) AddSecretVersion(_ context.Context, req *secretmanagerpb.AddSecretVersionRequest) (*secretmanagerpb.SecretVersion, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	versions, ok := f.versions[req.Parent]
	if !ok {
		return nil, status.Error(codes.NotFound, req.Parent)
	}
	f.versions[req.Parent] = append(versions, req.Payload.Data)
	return &secretmanagerpb.SecretVersion{Name: fmt.Sprintf("%s/versions/%d", req.Parent, len(versions)+1)}, nil
}

func (f *fakeServer) AccessSecretVersion(_ context.Context, req *secretmanagerpb.AccessSecretVersionRequest) (*secretmanagerpb.AccessSecretVersionResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	versions := f.versions[strings.TrimSuffix(req.Name, "/versions/latest")]
	if len(versions) == 0 {
		return nil, status.Error(codes.NotFound, req.Name)
	}
	return &secretmanagerpb.AccessSecretVersionResponse{Payload: &secretmanagerpb.SecretPayload{Data: versions[len(versions)-1]}}, nil
}

func (f *fakeServer) ListSecretVersions(_ context.Context, req *secretmanagerpb.ListSecretVersionsRequest) (*secretmanagerpb.ListSecretVersionsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	resp := &secretmanagerpb.ListSecretVersionsResponse{}
	for i, data := range f.versions[req.Parent] {
		if data != nil {
			resp.Versions = append(resp.Versions, &secretmanagerpb.SecretVersion{Name: fmt.Sprintf("%s/versions/%d", req.Parent, i+1)})
		}
	}
	return resp, nil
}

func (f *fakeServer) DestroySecretVersion(_ context.Context, req *secretmanagerpb.DestroySecretVersionRequest) (*secretmanagerpb.SecretVersion, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	name, number, _ := strings.Cut(req.Name, "/versions/")
	var i int
	fmt.Sscan(number, &i)
	f.versions[name][i-1] = nil
	return &secretmanagerpb.SecretVersion{Name: req.Name}, nil
}

func (f *fakeServer) DeleteSecret(_ context.Context, req *secretmanagerpb.DeleteSecretRequest) (*emptypb.Empty, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.versions[req.Name]; !ok {
		return nil, status.Error(codes.NotFound, req.Name)
	}
	delete(f.versions, req.Name)
	return &emptypb.Empty{}, nil
}

func (f *fakeServer) enabledVersions(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, data := range f.versions[name] {
		if data != nil {
			n++
		}
	}
	return n
}

func newTestStorage(t *testing.T) (*googleStorage, *fakeServer) {
	fake := &fakeServer{annotations: map[string]map[string]string{}, versions: map[string][][]byte{}}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	secretmanagerpb.RegisterSecretManagerServiceServer(server, fake)
	go server.Serve(listener)
	t.Cleanup(server.Stop)

	config.Set("secrets:google:project", "myproject")
	t.Cleanup(func() { config.Unset("secrets:google:project") })
	s, err := New(context.Background(),
		option.WithEndpoint(listener.Addr().String()),
		option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())),
	)
	if err != nil {
		t.Fatal(err)
	}
	return s.(*googleStorage), fake
}

func TestNewConfigErrors(t *testing.T) {
	if _, err := New(context.Background()); err == nil {
		t.Error("expected an error with no project")
	}
	config.Set("secrets:google:project", "myproject")
	config.Set("secrets:google:prefix", "tsuru/apps")
	defer config.Unset("secrets:google:project")
	defer config.Unset("secrets:google:prefix")
	if _, err := New(context.Background()); err == nil {
		t.Error("expected an error with an invalid prefix")
	}
}

func TestGoogleStorage(t *testing.T) {
	s, fake := newTestStorage(t)
	ctx := context.Background()
	path := secret.ServicePath("apps", "myapp", "service", "instance")
	name := s.secretName(path)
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
	assertValues(secret.Values{})

	if err := s.Put(ctx, path, secret.Values{"A": "1", "B": "2"}); err != nil {
		t.Fatal(err)
	}
	assertValues(secret.Values{"A": "1", "B": "2"})
	if got := fake.annotations[name]["tsuru-path"]; got != path {
		t.Errorf("got the annotation %q, want %q", got, path)
	}

	// Put replaces the whole content and destroys the older version
	if err := s.Put(ctx, path, secret.Values{"A": "3"}); err != nil {
		t.Fatal(err)
	}
	assertValues(secret.Values{"A": "3"})
	if n := fake.enabledVersions(name); n != 1 {
		t.Errorf("got %d enabled versions, want 1", n)
	}

	if err := s.Delete(ctx, path); err != nil {
		t.Fatal(err)
	}
	assertValues(secret.Values{})
	if err := s.Delete(ctx, path); err != nil {
		t.Fatal(err)
	}

	// another path never reads these values
	if s.secretID("apps/a") == s.secretID("apps/b") {
		t.Error("two paths got the same secret ID")
	}
}
