// Copyright 2027 tsuru authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package kubernetes

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tsuru/tsuru/event"
	"github.com/tsuru/tsuru/permission"
	"github.com/tsuru/tsuru/provision"
	appTypes "github.com/tsuru/tsuru/types/app"
	eventTypes "github.com/tsuru/tsuru/types/event"
	check "gopkg.in/check.v1"
	extensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/rest"
	ktesting "k8s.io/client-go/testing"
)

func TestRolloutStateUnits(t *testing.T) {
	tests := []struct {
		stable, canary         int
		replicas, weight       int
		readStable, readCanary int
	}{
		{stable: 3, canary: 1, replicas: 4, weight: 25, readStable: 3, readCanary: 1},
		{stable: 4, canary: 0, replicas: 4, weight: 0, readStable: 4, readCanary: 0},
		{stable: 0, canary: 2, replicas: 2, weight: 100, readStable: 0, readCanary: 2},
		{stable: 10, canary: 3, replicas: 13, weight: 23, readStable: 10, readCanary: 3},
		// Above 100 pods the canary is approximate (decision 12 of the study).
		{stable: 150, canary: 1, replicas: 151, weight: 1, readStable: 149, readCanary: 2},
	}
	for _, tt := range tests {
		var st rolloutState
		st.setUnits(tt.stable, tt.canary)
		require.Equal(t, tt.replicas, st.replicas)
		require.Equal(t, tt.weight, st.weight)
		stable, canary := st.units()
		require.Equal(t, tt.readStable, stable)
		require.Equal(t, tt.readCanary, canary)
	}
}

func TestRolloutStatePatch(t *testing.T) {
	st := rolloutState{stable: 3, canary: 4, replicas: 5, weight: 20, stableRoutable: true, stoppedReplicas: 2}
	data, err := json.Marshal(st.patch())
	require.NoError(t, err)
	var ro rollout
	require.NoError(t, json.Unmarshal(data, &ro))
	require.Equal(t, st, stateFromRollout(&ro))

	// Without a canary, both versions are routable and there are no steps.
	st = rolloutState{stable: 3, replicas: 2}
	patch := st.patch()
	canary := patch["spec"].(map[string]any)["strategy"].(map[string]any)["canary"].(map[string]any)
	require.Equal(t, []any{}, canary["steps"])
	require.Equal(t, map[string]any{"labels": map[string]any{labelIsRoutable: "true"}}, canary["canaryMetadata"])
	require.Nil(t, patch["metadata"].(map[string]any)["annotations"].(map[string]any)[annotationCanaryVersion])
}

// fakeRollouts replaces the dynamic client. No Argo Rollouts controller runs
// in the tests, so a read of a Rollout shows its last change as done.
func (s *S) fakeRollouts(c *check.C) func() {
	s.clusterClient.CustomData[argoRolloutsKey] = "true"
	_, err := s.client.ApiextensionsV1().CustomResourceDefinitions().Create(context.TODO(), &extensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: rolloutCRDName},
	}, metav1.CreateOptions{})
	c.Assert(err, check.IsNil)
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{rolloutGVR: "RolloutList"})
	dyn.PrependReactor("get", "rollouts", func(action ktesting.Action) (bool, runtime.Object, error) {
		get := action.(ktesting.GetAction)
		obj, err := dyn.Tracker().Get(rolloutGVR, get.GetNamespace(), get.GetName())
		if err != nil {
			return true, nil, err
		}
		u := obj.(*unstructured.Unstructured).DeepCopy()
		steps, _, _ := unstructured.NestedSlice(u.Object, "spec", "strategy", "canary", "steps")
		status := map[string]any{"phase": "Healthy", "observedGeneration": "0", "workloadObservedGeneration": "1000000"}
		if len(steps) > 0 {
			status["phase"] = "Paused"
		}
		if restartAt, _, _ := unstructured.NestedString(u.Object, "spec", "restartAt"); restartAt != "" {
			status["restartedAt"] = restartAt
		}
		u.Object["status"] = status
		return true, u, nil
	})
	old := DynamicClientForConfig
	DynamicClientForConfig = func(*rest.Config) (dynamic.Interface, error) { return dyn, nil }
	return func() { DynamicClientForConfig = old }
}

func (s *S) TestProvisionerNewVersionNeedsArgoRollouts(c *check.C) {
	a, wait, rollback := s.mock.DefaultReactions(c)
	defer rollback()
	s.deployVersion(c, a, false)
	wait()
	version := newCommittedVersion(c, a, map[string][]string{"web": {"run", "mycmd"}})
	_, err := s.p.Deploy(context.TODO(), provision.DeployArgs{App: a, Version: version, PreserveVersions: true})
	require.ErrorIs(s.t, err, errMultiVersion)
}

func (s *S) TestProvisionerNewVersionOnRollout(c *check.C) {
	a, wait, rollback := s.mock.DefaultReactions(c)
	defer rollback()
	defer s.fakeRollouts(c)()
	v1 := s.deployVersion(c, a, false)
	wait()
	v2 := s.deployVersion(c, a, true)
	wait()

	ns, err := s.client.AppNamespace(context.TODO(), a)
	require.NoError(s.t, err)
	ro, err := getRollout(context.TODO(), s.clusterClient, ns, "myapp-web")
	require.NoError(s.t, err)
	require.NotNil(s.t, ro)
	require.Equal(s.t, rolloutState{stable: 1, canary: 2, replicas: 2, weight: 50, stableRoutable: true}, stateFromRollout(ro))
	dep, err := s.client.AppsV1().Deployments(ns).Get(context.TODO(), "myapp-web", metav1.GetOptions{})
	require.NoError(s.t, err)
	require.Equal(s.t, int32(0), *dep.Spec.Replicas)
	require.Equal(s.t, "2", dep.Spec.Template.Labels[tsuruLabelAppVersion])
	require.NotContains(s.t, dep.Spec.Template.Labels, labelIsRoutable)
	versions, err := s.p.DeployedVersions(context.TODO(), a)
	require.NoError(s.t, err)
	require.Equal(s.t, []int{1, 2}, versions)

	require.NoError(s.t, s.p.ToggleRoutable(context.TODO(), a, v2, true))
	require.NoError(s.t, s.p.ToggleRoutable(context.TODO(), a, v1, false))
	require.ErrorContains(s.t, s.p.ToggleRoutable(context.TODO(), a, v2, false), "last routable version")
	version3 := newCommittedVersion(c, a, map[string][]string{"web": {"run", "mycmd"}})
	_, err = s.p.Deploy(context.TODO(), provision.DeployArgs{App: a, Version: version3, PreserveVersions: true})
	require.ErrorContains(s.t, err, "runs version 2 next to version 1")

	require.NoError(s.t, s.p.DestroyVersion(context.TODO(), a, v1))
	ro, err = getRollout(context.TODO(), s.clusterClient, ns, "myapp-web")
	require.NoError(s.t, err)
	require.Equal(s.t, rolloutState{stable: 2, replicas: 1, stableRoutable: true, canaryRoutable: true}, stateFromRollout(ro))
}

func (s *S) deployVersion(c *check.C, a *appTypes.App, newVersion bool) appTypes.AppVersion {
	evt, err := event.New(context.TODO(), &event.Opts{
		Target:  eventTypes.Target{Type: eventTypes.TargetTypeApp, Value: a.Name},
		Kind:    permission.PermAppDeploy,
		Owner:   s.token,
		Allowed: event.Allowed(permission.PermAppDeploy),
	})
	c.Assert(err, check.IsNil)
	version := newCommittedVersion(c, a, map[string][]string{"web": {"run", "mycmd"}})
	_, err = s.p.Deploy(context.TODO(), provision.DeployArgs{App: a, Version: version, Event: evt, PreserveVersions: newVersion})
	c.Assert(err, check.IsNil)
	c.Assert(evt.Done(context.TODO(), nil), check.IsNil)
	return version
}
