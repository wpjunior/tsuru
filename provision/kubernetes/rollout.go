// Copyright 2027 tsuru authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package kubernetes

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"strconv"
	"time"

	"github.com/pkg/errors"
	tsuruErrors "github.com/tsuru/tsuru/errors"
	"github.com/tsuru/tsuru/provision"
	"github.com/tsuru/tsuru/provision/servicecommon"
	"github.com/tsuru/tsuru/servicemanager"
	"github.com/tsuru/tsuru/streamfmt"
	appTypes "github.com/tsuru/tsuru/types/app"
	appsv1 "k8s.io/api/apps/v1"
	k8sErrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

// A process that deploys with --new-version moves from its Deployment to an
// Argo Rollouts Rollout with the same name. The Rollout reads the pod template
// from the Deployment (workloadRef), and the Deployment stays at 0 replicas.
// The Rollout runs the stable version and at most one canary version. The
// routable flag of each version is ephemeral metadata, so a change of the flag
// relabels the pods without a restart. See the study in docs/rfcs.

const (
	rolloutCRDName            = "rollouts.argoproj.io"
	rolloutAPIVersion         = "argoproj.io/v1alpha1"
	rolloutKind               = "Rollout"
	labelIsRoutable           = tsuruLabelPrefix + "is-routable"
	annotationStableVersion   = tsuruLabelPrefix + "stable-version"
	annotationCanaryVersion   = tsuruLabelPrefix + "canary-version"
	annotationStoppedReplicas = tsuruLabelPrefix + "stopped-replicas"
)

var rolloutGVR = schema.GroupVersionResource{Group: "argoproj.io", Version: "v1alpha1", Resource: "rollouts"}

type rolloutPodMetadata struct {
	Labels map[string]string `json:"labels,omitempty"`
}

type rolloutStep struct {
	SetWeight *int `json:"setWeight,omitempty"`
}

// rollout holds the fields of a Rollout that tsuru reads.
type rollout struct {
	metav1.ObjectMeta `json:"metadata"`
	Spec              struct {
		Replicas  *int         `json:"replicas"`
		RestartAt *metav1.Time `json:"restartAt"`
		Strategy  struct {
			Canary struct {
				StableMetadata rolloutPodMetadata `json:"stableMetadata"`
				CanaryMetadata rolloutPodMetadata `json:"canaryMetadata"`
				Steps          []rolloutStep      `json:"steps"`
			} `json:"canary"`
		} `json:"strategy"`
	} `json:"spec"`
	Status struct {
		Phase                      string       `json:"phase"`
		Message                    string       `json:"message"`
		ObservedGeneration         string       `json:"observedGeneration"`
		WorkloadObservedGeneration string       `json:"workloadObservedGeneration"`
		RestartedAt                *metav1.Time `json:"restartedAt"`
	} `json:"status"`
}

func (ro *rollout) process() string {
	return ro.Labels[tsuruLabelAppProcess]
}

// rolloutState is what tsuru wants from the Rollout of one process. tsuru
// writes it into the Rollout and reads it back from there, never from the
// pods.
type rolloutState struct {
	stable, canary                 int // app versions, canary is 0 when the process runs one version
	replicas                       int // pods of both versions
	weight                         int // percent of the pods that run the canary
	stableRoutable, canaryRoutable bool
	stoppedReplicas                int // replicas before app stop
}

func stateFromRollout(ro *rollout) rolloutState {
	atoi := func(s string) int {
		n, _ := strconv.Atoi(s)
		return n
	}
	canary := ro.Spec.Strategy.Canary
	st := rolloutState{
		stable:          atoi(ro.Annotations[annotationStableVersion]),
		canary:          atoi(ro.Annotations[annotationCanaryVersion]),
		stoppedReplicas: atoi(ro.Annotations[annotationStoppedReplicas]),
		stableRoutable:  canary.StableMetadata.Labels[labelIsRoutable] == "true",
		canaryRoutable:  canary.CanaryMetadata.Labels[labelIsRoutable] == "true",
	}
	if ro.Spec.Replicas != nil {
		st.replicas = *ro.Spec.Replicas
	}
	for _, step := range canary.Steps {
		if step.SetWeight != nil {
			st.weight = *step.SetWeight
			break
		}
	}
	return st
}

func (st rolloutState) versions() []int {
	if st.canary == 0 {
		return []int{st.stable}
	}
	return []int{st.stable, st.canary}
}

// units returns the pods of each version. Argo Rollouts rounds the canary in
// the same way, but it can run one more stable pod (decision 12 of the study).
func (st rolloutState) units() (stable, canary int) {
	canary = int(math.Round(float64(st.replicas*st.weight) / 100))
	if canary == 0 && st.weight > 0 && st.replicas > 0 {
		canary = 1
	}
	return st.replicas - canary, canary
}

// setUnits sets the replicas and the weight that run the given pods of each
// version.
func (st *rolloutState) setUnits(stable, canary int) {
	st.replicas = stable + canary
	switch {
	case canary == 0:
		st.weight = 0
	case stable == 0:
		st.weight = 100
	default:
		st.weight = min(max(int(math.Round(100*float64(canary)/float64(stable+canary))), 1), 99)
	}
}

// patch returns the merge patch that writes the state into the Rollout.
// Without a canary, the Rollout has no steps, so a new pod template rolls out
// at once and both versions are routable. With a canary, the steps stop at the
// weight of the canary until tsuru promotes or removes it.
func (st rolloutState) patch() map[string]any {
	annotations := map[string]any{
		annotationStableVersion:   strconv.Itoa(st.stable),
		annotationCanaryVersion:   nil,
		annotationStoppedReplicas: nil,
	}
	steps := []any{}
	stableRoutable, canaryRoutable := true, true
	if st.canary != 0 {
		annotations[annotationCanaryVersion] = strconv.Itoa(st.canary)
		steps = []any{map[string]any{"setWeight": st.weight}, map[string]any{"pause": map[string]any{}}}
		stableRoutable, canaryRoutable = st.stableRoutable, st.canaryRoutable
	}
	if st.stoppedReplicas > 0 {
		annotations[annotationStoppedReplicas] = strconv.Itoa(st.stoppedReplicas)
	}
	// Both fields always have the label: if both are empty, Argo Rollouts
	// keeps the labels that it injected before.
	routable := func(v bool) map[string]any {
		return map[string]any{"labels": map[string]any{labelIsRoutable: strconv.FormatBool(v)}}
	}
	return map[string]any{
		"metadata": map[string]any{"annotations": annotations},
		"spec": map[string]any{
			"replicas": st.replicas,
			"strategy": map[string]any{"canary": map[string]any{
				"steps":          steps,
				"stableMetadata": routable(stableRoutable),
				"canaryMetadata": routable(canaryRoutable),
			}},
		},
	}
}

func rolloutClient(client *ClusterClient, ns string) (interface {
	Get(context.Context, string, metav1.GetOptions, ...string) (*unstructured.Unstructured, error)
	List(context.Context, metav1.ListOptions) (*unstructured.UnstructuredList, error)
	Create(context.Context, *unstructured.Unstructured, metav1.CreateOptions, ...string) (*unstructured.Unstructured, error)
	Patch(context.Context, string, types.PatchType, []byte, metav1.PatchOptions, ...string) (*unstructured.Unstructured, error)
	Delete(context.Context, string, metav1.DeleteOptions, ...string) error
}, error) {
	dyn, err := DynamicClientForConfig(client.restConfig)
	if err != nil {
		return nil, err
	}
	return dyn.Resource(rolloutGVR).Namespace(ns), nil
}

func rolloutFromUnstructured(u *unstructured.Unstructured) (*rollout, error) {
	data, err := json.Marshal(u.Object)
	if err != nil {
		return nil, errors.WithStack(err)
	}
	var ro rollout
	return &ro, errors.WithStack(json.Unmarshal(data, &ro))
}

// getRollout returns the Rollout of a process, or nil if the process has none.
func getRollout(ctx context.Context, client *ClusterClient, ns, name string) (*rollout, error) {
	if enabled, err := client.ArgoRolloutsEnabled(); err != nil || !enabled {
		return nil, err
	}
	cli, err := rolloutClient(client, ns)
	if err != nil {
		return nil, err
	}
	u, err := cli.Get(ctx, name, metav1.GetOptions{})
	if k8sErrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, errors.WithStack(err)
	}
	return rolloutFromUnstructured(u)
}

// rolloutsForApp returns the Rollouts of the processes of an app.
func rolloutsForApp(ctx context.Context, client *ClusterClient, a *appTypes.App) ([]*rollout, error) {
	if enabled, err := client.ArgoRolloutsEnabled(); err != nil || !enabled {
		return nil, err
	}
	ns, err := client.AppNamespace(ctx, a)
	if err != nil {
		return nil, err
	}
	cli, err := rolloutClient(client, ns)
	if err != nil {
		return nil, err
	}
	list, err := cli.List(ctx, metav1.ListOptions{LabelSelector: tsuruLabelAppName + "=" + a.Name})
	if k8sErrors.IsNotFound(err) {
		// The key is on, but Argo Rollouts is not installed.
		return nil, nil
	}
	if err != nil {
		return nil, errors.WithStack(err)
	}
	var result []*rollout
	for i := range list.Items {
		ro, err := rolloutFromUnstructured(&list.Items[i])
		if err != nil {
			return nil, err
		}
		result = append(result, ro)
	}
	return result, nil
}

func patchRollout(ctx context.Context, client *ClusterClient, ns, name string, patch map[string]any, subresources ...string) error {
	data, err := json.Marshal(patch)
	if err != nil {
		return errors.WithStack(err)
	}
	cli, err := rolloutClient(client, ns)
	if err != nil {
		return err
	}
	_, err = cli.Patch(ctx, name, types.MergePatchType, data, metav1.PatchOptions{}, subresources...)
	return errors.WithStack(err)
}

// deleteRollout deletes the Rollout of a Deployment, if it has one. The
// default cascade also deletes the ReplicaSets of the Rollout.
func deleteRollout(ctx context.Context, client *ClusterClient, ns, name string) error {
	if enabled, err := client.ArgoRolloutsEnabled(); err != nil || !enabled {
		return err
	}
	cli, err := rolloutClient(client, ns)
	if err != nil {
		return err
	}
	err = cli.Delete(ctx, name, metav1.DeleteOptions{PropagationPolicy: propagationPtr(metav1.DeletePropagationForeground)})
	if err != nil && !k8sErrors.IsNotFound(err) {
		return errors.WithStack(err)
	}
	return nil
}

// waitRollout waits until Argo Rollouts applied the last change of the
// Rollout, and of its Deployment when dep is not nil, and the pods of the
// current step are ready.
func waitRollout(ctx context.Context, client *ClusterClient, ns, name string, dep *appsv1.Deployment, w io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, getKubeConfig().DeploymentProgressTimeout)
	defer cancel()
	atLeast := func(observed string, generation int64) bool {
		n, err := strconv.ParseInt(observed, 10, 64)
		return err == nil && n >= generation
	}
	var last string
	return waitFor(ctx, func() (bool, error) {
		ro, err := getRollout(ctx, client, ns, name)
		if err != nil {
			return false, err
		}
		if ro == nil {
			return false, errors.Errorf("rollout %s not found", name)
		}
		if !atLeast(ro.Status.ObservedGeneration, ro.Generation) || (dep != nil && !atLeast(ro.Status.WorkloadObservedGeneration, dep.Generation)) {
			return false, nil
		}
		if msg := fmt.Sprintf("Rollout %s: %s %s", name, ro.Status.Phase, ro.Status.Message); msg != last {
			streamfmt.FprintlnActionf(w, "%s", msg)
			last = msg
		}
		if restartAt := ro.Spec.RestartAt; restartAt != nil && (ro.Status.RestartedAt == nil || ro.Status.RestartedAt.Before(restartAt)) {
			return false, nil
		}
		switch ro.Status.Phase {
		case "Healthy", "Paused":
			return true, nil
		case "Degraded":
			return false, errors.Errorf("rollout %s is degraded: %s", name, ro.Status.Message)
		}
		return false, nil
	}, nil)
}

// convertToRollout moves a process from its Deployment to a Rollout. Argo
// Rollouts does not adopt the pods of the Deployment, so it starts new pods of
// the same version and scales the Deployment down while they get ready. If the
// Rollout does not get ready, tsuru scales the Deployment back up and deletes
// the Rollout.
func convertToRollout(ctx context.Context, client *ClusterClient, a *appTypes.App, dep *appsv1.Deployment, w io.Writer) (*rollout, error) {
	if ok, err := crdExists(ctx, client, rolloutCRDName); err != nil || !ok {
		return nil, errors.Errorf("Argo Rollouts is not installed in the cluster (missing CRD %s)", rolloutCRDName)
	}
	replicas := 1
	if dep.Spec.Replicas != nil {
		replicas = int(*dep.Spec.Replicas)
	}
	st := rolloutState{stable: labelSetFromMeta(&dep.Spec.Template.ObjectMeta).AppVersion(), replicas: replicas}
	obj := st.patch()
	annotations := map[string]any{annotationStableVersion: strconv.Itoa(st.stable)}
	obj["apiVersion"], obj["kind"] = rolloutAPIVersion, rolloutKind
	obj["metadata"] = map[string]any{"name": dep.Name, "namespace": dep.Namespace, "labels": dep.Labels, "annotations": annotations}
	spec := obj["spec"].(map[string]any)
	spec["selector"] = dep.Spec.Selector
	spec["workloadRef"] = map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "name": dep.Name, "scaleDown": "progressively"}
	data, err := json.Marshal(obj)
	if err != nil {
		return nil, errors.WithStack(err)
	}
	var u unstructured.Unstructured
	if err = json.Unmarshal(data, &u.Object); err != nil {
		return nil, errors.WithStack(err)
	}
	cli, err := rolloutClient(client, dep.Namespace)
	if err != nil {
		return nil, err
	}
	fmt.Fprint(w, "\n")
	streamfmt.FprintlnSectionf(w, "Moving %s to Argo Rollouts, its units restart once", dep.Name)
	if _, err = cli.Create(ctx, &u, metav1.CreateOptions{}); err != nil {
		return nil, errors.WithStack(err)
	}
	// An autoscaler of the Deployment would scale it up again.
	process := labelSetFromMeta(&dep.ObjectMeta).AppProcess()
	err = ensureAutoScale(ctx, client, a, process)
	if err == nil {
		err = waitRollout(ctx, client, dep.Namespace, dep.Name, nil, w)
	}
	if err != nil {
		streamfmt.FprintlnErrorf(w, "Moving back to the Deployment: %v", err)
		backErr := revertRollout(ctx, client, dep, replicas)
		if backErr == nil {
			backErr = ensureAutoScale(ctx, client, a, process)
		}
		if backErr != nil {
			err = tsuruErrors.NewMultiError(err, backErr)
		}
		return nil, err
	}
	return getRollout(ctx, client, dep.Namespace, dep.Name)
}

// revertRollout gives the pods back to the Deployment. The Rollout must not
// scale the Deployment down again, so tsuru sets scaleDown to never first.
func revertRollout(ctx context.Context, client *ClusterClient, dep *appsv1.Deployment, replicas int) error {
	err := patchRollout(ctx, client, dep.Namespace, dep.Name, map[string]any{"spec": map[string]any{"workloadRef": map[string]any{"scaleDown": "never"}}})
	if err != nil {
		return err
	}
	patchType, patch, err := replicasPatch(replicas)
	if err != nil {
		return err
	}
	if _, err = client.AppsV1().Deployments(dep.Namespace).Patch(ctx, dep.Name, patchType, patch, metav1.PatchOptions{}); err != nil {
		return errors.WithStack(err)
	}
	waitCtx, cancel := context.WithTimeout(ctx, getKubeConfig().DeploymentProgressTimeout)
	defer cancel()
	err = waitFor(waitCtx, func() (bool, error) {
		d, err := client.AppsV1().Deployments(dep.Namespace).Get(waitCtx, dep.Name, metav1.GetOptions{})
		if err != nil {
			return false, errors.WithStack(err)
		}
		return int(d.Status.ReadyReplicas) >= replicas, nil
	}, nil)
	if err != nil {
		return err
	}
	return deleteRollout(ctx, client, dep.Namespace, dep.Name)
}

// prepareRollouts writes into the Rollout of each process the state that a
// deploy needs, before the new pod template reaches the Deployment. At the
// first --new-version, it moves the processes to Rollouts. It returns the
// states to put back if the deploy fails.
func prepareRollouts(ctx context.Context, client *ClusterClient, args provision.DeployArgs) (map[string]rolloutState, error) {
	rollouts, err := rolloutsForApp(ctx, client, args.App)
	if err != nil {
		return nil, err
	}
	if args.PreserveVersions {
		if enabled, _ := client.ArgoRolloutsEnabled(); !enabled {
			return nil, errMultiVersion
		}
	} else if len(rollouts) == 0 {
		return nil, nil
	}
	byProcess := map[string]*rollout{}
	for _, ro := range rollouts {
		st := stateFromRollout(ro)
		if st.canary != 0 && !args.OverrideVersions {
			return nil, errors.Errorf("the app runs version %d next to version %d: remove one of them (tsuru app version remove) or deploy with --override-old-versions", st.canary, st.stable)
		}
		byProcess[ro.process()] = ro
	}
	processes, err := args.Version.Processes()
	if err != nil {
		return nil, err
	}
	ns, err := client.AppNamespace(ctx, args.App)
	if err != nil {
		return nil, err
	}
	var deps []appsv1.Deployment
	if args.PreserveVersions {
		deps, err = allDeploymentsForApp(ctx, client, args.App)
		if err != nil {
			return nil, err
		}
		for _, dep := range deps {
			// shortcut: a canary must keep the processes of the stable
			// version. Supporting a removed process needs the cleanup to
			// keep its stable pods.
			if process := labelSetFromMeta(&dep.ObjectMeta).AppProcess(); !hasKey(processes, process) {
				return nil, errors.Errorf("version %d has no process %q, so it cannot run next to the current version", args.Version.Version(), process)
			}
		}
	}
	previous := map[string]rolloutState{}
	for process := range processes {
		ro := byProcess[process]
		if ro == nil {
			dep := findDeployment(deps, deploymentNameForAppBase(args.App, process))
			if dep == nil {
				// A new process starts on a Deployment with the new version.
				continue
			}
			if ro, err = convertToRollout(ctx, client, args.App, dep, args.Event); err != nil {
				return previous, err
			}
		}
		st := stateFromRollout(ro)
		next := rolloutState{stable: args.Version.Version(), stoppedReplicas: st.stoppedReplicas}
		stable, canary := st.units()
		if args.PreserveVersions {
			next = st
			next.canary = args.Version.Version()
			next.stableRoutable, next.canaryRoutable = true, false
			next.setUnits(stable, 1)
		} else {
			// The new version gets the units of the routable versions.
			if st.stableRoutable {
				next.replicas += stable
			}
			if st.canary != 0 && st.canaryRoutable {
				next.replicas += canary
			}
			if next.replicas == 0 {
				next.replicas = st.replicas
			}
		}
		previous[process] = st
		if err = patchRollout(ctx, client, ns, ro.Name, next.patch()); err != nil {
			return previous, err
		}
	}
	return previous, nil
}

func hasKey(m map[string][]string, key string) bool {
	_, ok := m[key]
	return ok
}

func findDeployment(deps []appsv1.Deployment, name string) *appsv1.Deployment {
	for i := range deps {
		if deps[i].Name == name {
			return &deps[i]
		}
	}
	return nil
}

func restoreRollouts(ctx context.Context, client *ClusterClient, a *appTypes.App, previous map[string]rolloutState) error {
	ns, err := client.AppNamespace(ctx, a)
	if err != nil {
		return err
	}
	errs := tsuruErrors.NewMultiError()
	for process, st := range previous {
		if err = patchRollout(ctx, client, ns, deploymentNameForAppBase(a, process), st.patch()); err != nil {
			errs.Add(err)
		}
	}
	return errs.ToError()
}

// rolloutVersionState returns the Rollouts of an app with their states, and
// refuses a version that none of them runs.
func rolloutVersionState(ctx context.Context, client *ClusterClient, a *appTypes.App, version int) ([]*rollout, []rolloutState, error) {
	rollouts, err := rolloutsForApp(ctx, client, a)
	if err != nil {
		return nil, nil, err
	}
	if len(rollouts) == 0 {
		return nil, nil, errMultiVersion
	}
	states := make([]rolloutState, len(rollouts))
	for i, ro := range rollouts {
		states[i] = stateFromRollout(ro)
		if version != states[i].stable && (version != states[i].canary || version == 0) {
			return nil, nil, errors.Errorf("version %d is not running", version)
		}
	}
	return rollouts, states, nil
}

// toggleRoutableRollouts sets the routable flag of a version in the Rollouts
// of an app. The pods get the new label in place.
func toggleRoutableRollouts(ctx context.Context, client *ClusterClient, a *appTypes.App, version int, isRoutable bool) error {
	rollouts, states, err := rolloutVersionState(ctx, client, a, version)
	if err != nil {
		return err
	}
	for i := range states {
		if version == states[i].stable {
			states[i].stableRoutable = isRoutable
		} else {
			states[i].canaryRoutable = isRoutable
		}
		if states[i].canary == 0 && !isRoutable || !states[i].stableRoutable && !states[i].canaryRoutable {
			return errors.Errorf("version %d is the last routable version of the app", version)
		}
	}
	for i, ro := range rollouts {
		if err = patchRollout(ctx, client, ro.Namespace, ro.Name, states[i].patch()); err != nil {
			return err
		}
	}
	return nil
}

// changeRolloutUnits adds units to one version of a Rollout, or removes
// units from it.
func changeRolloutUnits(ctx context.Context, client *ClusterClient, ro *rollout, version, units int, w io.Writer) error {
	st := stateFromRollout(ro)
	stable, canary := st.units()
	switch {
	case version == st.canary && st.canary != 0:
		canary += units
	case version == st.stable:
		stable += units
	default:
		return errors.Errorf("version %d is not running", version)
	}
	if stable < 0 || canary < 0 {
		return errors.New("cannot have less than 0 units")
	}
	st.setUnits(stable, canary)
	streamfmt.FprintlnSectionf(w, "Patching %s to %d units of version %d and %d units of version %d", ro.Name, stable, st.stable, canary, st.canary)
	if err := patchRollout(ctx, client, ro.Namespace, ro.Name, st.patch()); err != nil {
		return err
	}
	return waitRollout(ctx, client, ro.Namespace, ro.Name, nil, w)
}

// changeRolloutState stops, starts or restarts a Rollout, or one version of
// it. A restart without a canary builds the pod template again, so it gets
// the new env vars. With a canary, restartAt restarts the pods of both
// versions (decision 13 of the study).
func changeRolloutState(ctx context.Context, sm *serviceManager, a *appTypes.App, ro *rollout, version int, state servicecommon.ProcessState) error {
	st := stateFromRollout(ro)
	if version != 0 && version != st.stable && version != st.canary {
		return errors.Errorf("version %d is not running", version)
	}
	if st.canary == 0 {
		version = 0
	}
	stable, canary := st.units()
	switch {
	case state.Restart && st.canary == 0:
		v, err := servicemanager.AppVersion.VersionByImageOrVersion(ctx, a, strconv.Itoa(st.stable))
		if err != nil {
			return err
		}
		return servicecommon.ChangeAppState(ctx, sm, a, ro.process(), state, v)
	case state.Restart:
		patch := map[string]any{"spec": map[string]any{"restartAt": time.Now().UTC().Format(time.RFC3339)}}
		if err := patchRollout(ctx, sm.client, ro.Namespace, ro.Name, patch); err != nil {
			return err
		}
		return waitRollout(ctx, sm.client, ro.Namespace, ro.Name, nil, sm.writer)
	case state.Stop && version == 0:
		if st.replicas > 0 {
			st.stoppedReplicas = st.replicas
		}
		st.replicas = 0
	case state.Stop && version == st.canary:
		st.setUnits(stable, 0)
	case state.Stop:
		st.setUnits(0, canary)
	case state.Start && version == 0:
		if st.replicas == 0 {
			st.replicas = max(st.stoppedReplicas, 1)
		}
		st.stoppedReplicas = 0
	// shortcut: start of one version gives it 1 unit, not the units it had
	// before its stop. Keep its units in the state if users need them.
	case state.Start && version == st.canary && canary == 0:
		st.setUnits(stable, 1)
	case state.Start && version == st.stable && stable == 0:
		st.setUnits(1, canary)
	}
	if err := patchRollout(ctx, sm.client, ro.Namespace, ro.Name, st.patch()); err != nil {
		return err
	}
	// KEDA must pause while the process has no units.
	if err := ensureAutoScale(ctx, sm.client, a, ro.process()); err != nil {
		return err
	}
	return waitRollout(ctx, sm.client, ro.Namespace, ro.Name, nil, sm.writer)
}

// removeRolloutVersion removes one version from the Rollouts of an app.
// Without the stable version, the canary becomes the stable version (promote
// full). Without the canary, the Deployment gets the template of the stable
// version back, and Argo Rollouts goes back to the stable pods.
func removeRolloutVersion(ctx context.Context, sm *serviceManager, a *appTypes.App, version appTypes.AppVersion) error {
	rollouts, states, err := rolloutVersionState(ctx, sm.client, a, version.Version())
	if err != nil {
		return err
	}
	for i, st := range states {
		if st.canary == 0 {
			return errors.Errorf("version %d is the only version of the app", version.Version())
		}
		if version.Version() == st.stable && !st.canaryRoutable {
			return errors.Errorf("version %d is not routable, make it routable before version %d goes away", st.canary, st.stable)
		}
		ro := rollouts[i]
		stable, canary := st.units()
		next := rolloutState{stable: st.stable, replicas: stable, stoppedReplicas: st.stoppedReplicas}
		if version.Version() == st.stable {
			next.stable, next.replicas = st.canary, canary
			err = patchRollout(ctx, sm.client, ro.Namespace, ro.Name, next.patch())
			if err == nil {
				err = patchRollout(ctx, sm.client, ro.Namespace, ro.Name, map[string]any{"status": map[string]any{"promoteFull": true}}, "status")
			}
		} else {
			// shortcut: tsuru builds the template of the stable version
			// again. If it differs from the stable pods (a new plan, for
			// example), Argo Rollouts replaces the stable pods once.
			var stableVersion appTypes.AppVersion
			stableVersion, err = servicemanager.AppVersion.VersionByImageOrVersion(ctx, a, strconv.Itoa(st.stable))
			if err == nil {
				err = servicecommon.ChangeAppState(ctx, sm, a, ro.process(), servicecommon.ProcessState{}, stableVersion)
			}
			if err == nil {
				err = patchRollout(ctx, sm.client, ro.Namespace, ro.Name, next.patch())
			}
		}
		if err == nil {
			err = waitRollout(ctx, sm.client, ro.Namespace, ro.Name, nil, sm.writer)
		}
		if err != nil {
			return err
		}
	}
	return sm.CleanupServices(ctx, a, version.Version())
}
