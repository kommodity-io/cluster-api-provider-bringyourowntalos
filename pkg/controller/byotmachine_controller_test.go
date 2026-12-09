package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	infrav1 "github.com/kommodity-io/cluster-api-provider-bringyourowntalos/api/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	cloudproviderapi "k8s.io/cloud-provider/api"
	clusterv1 "sigs.k8s.io/cluster-api/api/v1beta1"
	"sigs.k8s.io/cluster-api/controllers/clustercache"
	"sigs.k8s.io/cluster-api/util/conditions"
	"sigs.k8s.io/cluster-api/util/patch"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

func objectKey(name string, namespace string) types.NamespacedName {
	return types.NamespacedName{Name: name, Namespace: namespace}
}

const (
	testClusterName = "test-cluster"
	testMachineName = "test-machine"
	testNamespace   = "default"
	testMachineUID  = "machine-uid"
	testHostName    = "test-host"

	// testHostPublicIP is the example address used for resolved hosts in tests.
	testHostPublicIP = "203.0.113.10"

	// testHostInternalIP is the example RFC1918 address for resolved hosts.
	testHostInternalIP = "10.0.0.5"
)

func clusterKey(obj metav1.Object) types.NamespacedName {
	return types.NamespacedName{Name: obj.GetName(), Namespace: obj.GetNamespace()}
}

// newByotMachine builds a ByotMachine that has already claimed test-host
// (resolvedHost/resolvedPublicIP set) so adoption-target tests can proceed
// past the claim step. publicIP is the resolved host IP.
func newByotMachine(publicIP string) *infrav1.ByotMachine {
	return &infrav1.ByotMachine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testMachineName,
			Namespace: testNamespace,
			UID:       testMachineUID,
			Labels: map[string]string{
				clusterv1.ClusterNameLabel: testClusterName,
			},
		},
		Spec: infrav1.ByotMachineSpec{
			HostRef: &infrav1.LocalObjectReference{Name: testHostName},
		},
		Status: infrav1.ByotMachineStatus{
			ResolvedHost:     testHostName,
			ResolvedPublicIP: publicIP,
		},
	}
}

// newClaimedByotHost builds the ByotHost claimed by newByotMachine: phase
// Claimed, claimRef pointing at the test ByotMachine, spec.publicIP set.
func newClaimedByotHost(publicIP string) *infrav1.ByotHost {
	return &infrav1.ByotHost{
		ObjectMeta: metav1.ObjectMeta{
			Name:       testHostName,
			Namespace:  testNamespace,
			Finalizers: []string{byotHostFinalizer},
		},
		Spec: infrav1.ByotHostSpec{PublicIP: publicIP},
		Status: infrav1.ByotHostStatus{
			Phase: infrav1.HostPhaseClaimed,
			ClaimRef: &infrav1.HostClaimRef{
				Kind:      "ByotMachine",
				Name:      testMachineName,
				Namespace: testNamespace,
				UID:       testMachineUID,
			},
		},
	}
}
func TestByotMachineReconcileAddsFinalizer(t *testing.T) {
	t.Parallel()

	scheme := newTestScheme(t)

	err := clusterv1.AddToScheme(scheme)
	require.NoError(t, err)

	byotMachine := newByotMachine("203.0.113.10")

	client := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(byotMachine).
		WithStatusSubresource(byotMachine).
		Build()

	reconciler := NewByotMachineReconciler(client)

	// No Machine owner yet: the reconciler adds the finalizer and requeues.
	result, err := reconciler.Reconcile(t.Context(), reconcile.Request{
		NamespacedName: clusterKey(byotMachine),
	})
	require.NoError(t, err)
	assert.Equal(t, requeueAfterBootstrap, result.RequeueAfter)

	updated := &infrav1.ByotMachine{}

	err = client.Get(t.Context(), clusterKey(byotMachine), updated)
	require.NoError(t, err)
	assert.Contains(t, updated.Finalizers, byotMachineFinalizer)
	assert.False(t, updated.Status.Ready)
	assert.Nil(t, updated.Spec.ProviderID)
}

// newAdoptedByotMachine builds a ByotMachine that is already adopted (ready,
// providerID set, owner Machine reference attached) for tests that start past
// the adoption phase. publicIP and configHash are kept as parameters for
// readability even though current callers share defaults.
func newAdoptedByotMachine(publicIP string, configHash string) *infrav1.ByotMachine {
	machine := newByotMachine(publicIP)
	providerID := infrav1.ProviderIDPrefix + publicIP
	machine.Spec.ProviderID = &providerID
	machine.Status.Ready = true
	machine.Status.LastAppliedConfigSHA = configHash
	machine.OwnerReferences = []metav1.OwnerReference{
		{
			APIVersion: clusterv1.GroupVersion.String(),
			Kind:       "Machine",
			Name:       testMachineName,
			UID:        testMachineUID,
		},
	}

	return machine
}

// newOwningMachine builds the CAPI Machine owning a ByotMachine, with its
// bootstrap data secret reference set. dataSecretName is kept as a parameter
// for readability even though current callers share a default.
//
//nolint:unparam // test builder: parameter documents intent for future cases
func newOwningMachine(dataSecretName string) *clusterv1.Machine {
	return &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testMachineName,
			Namespace: testNamespace,
			UID:       testMachineUID,
			Labels: map[string]string{
				clusterv1.ClusterNameLabel: testClusterName,
			},
		},
		Spec: clusterv1.MachineSpec{
			ClusterName: testClusterName,
			Bootstrap: clusterv1.Bootstrap{
				DataSecretName: &dataSecretName,
			},
		},
	}
}

//nolint:unparam // test builder: name/namespace fixed for readability
func newBootstrapSecret(name string, namespace string, data []byte) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Data: map[string][]byte{
			bootstrapSecretDataKey: data,
		},
	}
}

func sha256HexOf(data []byte) string {
	sum := sha256.Sum256(data)

	return hex.EncodeToString(sum[:])
}

func TestByotMachineReconcileNoOpWhenConfigUnchanged(t *testing.T) {
	t.Parallel()

	scheme := newTestScheme(t)

	err := clusterv1.AddToScheme(scheme)
	require.NoError(t, err)

	configData := []byte("cluster:\n  controlPlane: {}\n")
	currentHash := sha256HexOf(configData)

	byotMachine := newAdoptedByotMachine("203.0.113.10", currentHash)
	host := newClaimedByotHost("203.0.113.10")
	machine := newOwningMachine("test-bootstrap")
	machine.Status.NodeRef = &corev1.ObjectReference{Name: "test-node"} // node already linked
	secret := newBootstrapSecret("test-bootstrap", "default", configData)

	client := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(byotMachine, host, machine, secret).
		WithStatusSubresource(&infrav1.ByotMachine{}).
		Build()

	reconciler := NewByotMachineReconciler(client)

	result, err := reconciler.Reconcile(t.Context(), reconcile.Request{
		NamespacedName: clusterKey(byotMachine),
	})
	require.NoError(t, err)
	assert.Zero(t, result.RequeueAfter)
	assert.False(t, result.Requeue)
}

// TestByotMachineReconcileDoesNotReadoptOnFailedUpgrade verifies that a
// Failed upgrade (host reset, config hash cleared) is not re-adopted: the
// reset evicted the node, and re-applying the config would re-join it. The
// Failed state is terminal until an operator retrigger.
func TestByotMachineReconcileDoesNotReadoptOnFailedUpgrade(t *testing.T) {
	t.Parallel()

	scheme := newTestScheme(t)

	err := clusterv1.AddToScheme(scheme)
	require.NoError(t, err)

	configData := []byte("cluster:\n  controlPlane: {}\n")

	// Failed upgrade: Ready cleared, config hash cleared, state=Failed.
	desired := "ghcr.io/siderolabs/installer:v1.13.9"
	byotMachine := newAdoptedByotMachine("203.0.113.10", "")
	byotMachine.Status.Ready = false
	byotMachine.Status.UpgradeState = infrav1.UpgradeStateFailed
	byotMachine.Status.UpgradeAttemptGeneration = 1
	byotMachine.Generation = 1
	byotMachine.Spec.DesiredTalosVersion = &desired

	host := newClaimedByotHost("203.0.113.10")
	machine := newOwningMachine("test-bootstrap")
	machine.Status.NodeRef = &corev1.ObjectReference{Name: "test-node"}
	secret := newBootstrapSecret("test-bootstrap", "default", configData)

	client := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(byotMachine, host, machine, secret).
		WithStatusSubresource(&infrav1.ByotMachine{}).
		Build()

	var applied int

	reconciler := NewByotMachineReconciler(client)

	reconciler.applyMachineConfig = func(_ context.Context, _ Endpoints, _ []byte, _ []byte) error {
		applied++

		return nil
	}

	result, err := reconciler.Reconcile(t.Context(), reconcile.Request{
		NamespacedName: clusterKey(byotMachine),
	})
	require.NoError(t, err)
	// reconcileAdopted stops on Failed (handled, no requeue).
	assert.Zero(t, result.RequeueAfter)
	assert.Equal(t, 0, applied, "config must not be re-applied on a Failed upgrade (node would re-join)")

	updated := &infrav1.ByotMachine{}
	require.NoError(t, client.Get(t.Context(), clusterKey(byotMachine), updated))
	assert.False(t, updated.Status.Ready, "Ready stays cleared (node evicted)")
	assert.Equal(t, infrav1.UpgradeStateFailed, updated.Status.UpgradeState)
}

func TestByotMachineReconcileRequeuesWhenClusterTalosConfigMissing(t *testing.T) {
	t.Parallel()

	scheme := newTestScheme(t)

	err := clusterv1.AddToScheme(scheme)
	require.NoError(t, err)

	byotMachine := newAdoptedByotMachine("203.0.113.10", "stale-hash")
	host := newClaimedByotHost("203.0.113.10")
	machine := newOwningMachine("test-bootstrap")
	secret := newBootstrapSecret("test-bootstrap", "default", []byte("new-config"))

	client := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(byotMachine, host, machine, secret).
		WithStatusSubresource(&infrav1.ByotMachine{}).
		Build()

	reconciler := NewByotMachineReconciler(client)

	// Config changed; machine is already configured, so it needs the cluster
	// talosconfig, which does not exist yet: expect a requeue.
	result, err := reconciler.Reconcile(t.Context(), reconcile.Request{
		NamespacedName: clusterKey(byotMachine),
	})
	require.NoError(t, err)
	assert.Equal(t, requeueAfterBootstrap, result.RequeueAfter)
}

func TestByotMachineReconcileDeleteBlocksUntilResetSucceeds(t *testing.T) {
	t.Parallel()

	scheme := newTestScheme(t)

	err := clusterv1.AddToScheme(scheme)
	require.NoError(t, err)

	// 127.0.0.1 refuses the Talos API connection immediately: the reset
	// of an adopted host fails fast and deletion must stay blocked with the
	// finalizer retained.
	byotMachine := newAdoptedByotMachine("127.0.0.1", "config-hash")
	host := newClaimedByotHost("127.0.0.1")
	byotMachine.Finalizers = []string{byotMachineFinalizer}

	client := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(byotMachine, host).
		WithStatusSubresource(byotMachine, host).
		Build()

	reconciler := NewByotMachineReconciler(client)

	err = client.Delete(t.Context(), byotMachine)
	require.NoError(t, err)

	result, err := reconciler.Reconcile(t.Context(), reconcile.Request{
		NamespacedName: clusterKey(byotMachine),
	})
	require.NoError(t, err)
	assert.Equal(t, requeueAfterResetIssued, result.RequeueAfter)

	// Deletion is blocked: the object still carries the finalizer.
	preserved := &infrav1.ByotMachine{}
	err = client.Get(t.Context(), clusterKey(byotMachine), preserved)
	require.NoError(t, err)
	assert.Contains(t, preserved.Finalizers, byotMachineFinalizer)
}

func TestByotMachineReconcileDeleteReleasesWithoutReset(t *testing.T) {
	t.Parallel()

	scheme := newTestScheme(t)

	err := clusterv1.AddToScheme(scheme)
	require.NoError(t, err)

	// A ByotMachine that never claimed a host is removed immediately on
	// delete (no host to reset).
	byotMachine := newByotMachine("127.0.0.1")
	byotMachine.Status.ResolvedHost = ""
	byotMachine.Status.ResolvedPublicIP = ""
	byotMachine.Finalizers = []string{byotMachineFinalizer}

	client := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(byotMachine).
		WithStatusSubresource(byotMachine).
		Build()

	reconciler := NewByotMachineReconciler(client)

	err = client.Delete(t.Context(), byotMachine)
	require.NoError(t, err)

	result, err := reconciler.Reconcile(t.Context(), reconcile.Request{
		NamespacedName: clusterKey(byotMachine),
	})
	require.NoError(t, err)
	assert.Zero(t, result.RequeueAfter)

	// Finalizer removed: the object is gone.
	deleted := &infrav1.ByotMachine{}
	err = client.Get(t.Context(), clusterKey(byotMachine), deleted)
	assert.True(t, apierrors.IsNotFound(err))
}

func TestByotMachineReconcileDeleteReleasesClaimedNeverAdoptedHostWithoutReset(t *testing.T) {
	t.Parallel()

	scheme := newTestScheme(t)

	err := clusterv1.AddToScheme(scheme)
	require.NoError(t, err)

	// A ByotMachine that claimed a host but never adopted it (Ready=false, e.g.
	// a worker held at the WaitingForControlPlane gate) releases the host
	// without a reset: the host is still in maintenance mode, there is nothing
	// to wipe, and a maintenance client is Reader-only and cannot Reset. The
	// host returns to Available for immediate re-claim, and the ByotMachine is
	// deleted.
	byotMachine := newByotMachine("203.0.113.10")
	byotMachine.Status.Ready = false
	byotMachine.Finalizers = []string{byotMachineFinalizer}
	host := newClaimedByotHost("203.0.113.10")

	client := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(byotMachine, host).
		WithStatusSubresource(byotMachine, host).
		Build()

	reconciler := NewByotMachineReconciler(client)
	// The host is genuinely in maintenance mode (no config applied):
	// the probe confirms this, so the reset is skipped.
	reconciler.probeMaintenance = func(context.Context, Endpoints) bool { return true }

	err = client.Delete(t.Context(), byotMachine)
	require.NoError(t, err)

	result, err := reconciler.Reconcile(t.Context(), reconcile.Request{
		NamespacedName: clusterKey(byotMachine),
	})
	require.NoError(t, err)
	assert.Zero(t, result.RequeueAfter)

	// ByotMachine finalizer removed: the object is gone.
	deleted := &infrav1.ByotMachine{}
	err = client.Get(t.Context(), clusterKey(byotMachine), deleted)
	assert.True(t, apierrors.IsNotFound(err))

	// The host returns to Available with no claim.
	released := &infrav1.ByotHost{}
	err = client.Get(t.Context(), clusterKey(host), released)
	require.NoError(t, err)
	assert.Equal(t, infrav1.HostPhaseAvailable, released.Status.Phase)
	assert.Nil(t, released.Status.ClaimRef)
}

// TestByotMachineReconcileDeleteResetsClaimedHostWhenNodeNotInMaintenance is the
// regression test for the stale-etcd-data bug. A ByotMachine whose config was
// applied but whose Ready flag was never patched (controller crash or patch
// conflict between apply and markAdopted) must still trigger a reset on
// release: the node is NOT in maintenance mode, so it carries a persisted
// config and possibly etcd data that must be wiped before the host returns
// to Available. The old code checked Ready (false here) and skipped the
// reset, leaving stale data on the host.
func TestByotMachineReconcileDeleteResetsClaimedHostWhenNodeNotInMaintenance(t *testing.T) {
	t.Parallel()

	scheme := newTestScheme(t)

	err := clusterv1.AddToScheme(scheme)
	require.NoError(t, err)

	// Config was applied to the node but Ready is false: the adoption
	// reconcile crashed or hit a patch conflict after the apply RPC
	// returned but before markAdopted patched status.
	byotMachine := newByotMachine("127.0.0.1")
	byotMachine.Status.Ready = false
	byotMachine.Status.LastAppliedConfigSHA = "config-hash"
	byotMachine.Finalizers = []string{byotMachineFinalizer}
	host := newClaimedByotHost("127.0.0.1")

	client := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(byotMachine, host).
		WithStatusSubresource(byotMachine, host).
		Build()

	reconciler := NewByotMachineReconciler(client)
	// Node is NOT in maintenance mode: config is applied, so the probe
	// must return false, forcing a reset attempt.
	reconciler.probeMaintenance = func(context.Context, Endpoints) bool { return false }

	err = client.Delete(t.Context(), byotMachine)
	require.NoError(t, err)

	result, err := reconciler.Reconcile(t.Context(), reconcile.Request{
		NamespacedName: clusterKey(byotMachine),
	})
	require.NoError(t, err)
	// Reset of 127.0.0.1 fails fast (connection refused): deletion stays
	// blocked with the finalizer retained, same as an adopted host whose
	// reset fails.
	assert.Equal(t, requeueAfterResetIssued, result.RequeueAfter)

	preserved := &infrav1.ByotMachine{}
	err = client.Get(t.Context(), clusterKey(byotMachine), preserved)
	require.NoError(t, err)
	assert.Contains(t, preserved.Finalizers, byotMachineFinalizer)

	// Host stays Claimed (not flipped to Available): no stale data leak.
	released := &infrav1.ByotHost{}
	err = client.Get(t.Context(), clusterKey(host), released)
	require.NoError(t, err)
	assert.Equal(t, infrav1.HostPhaseClaimed, released.Status.Phase)
}

// resetCapture records the reset issued through the issueReset seam.
type resetCapture struct {
	userDisks  []string
	wipeSystem bool
	err        error
}

func (c *resetCapture) install(r *ByotMachineReconciler) {
	r.issueReset = func(_ context.Context, _ *infrav1.ByotMachine, userDisks []string, wipeSystem bool) error {
		c.userDisks = userDisks
		c.wipeSystem = wipeSystem

		return c.err
	}
}

//nolint:unparam // test builder: publicIP parameter documents the host IP
func newWipeHost(publicIP string, devices ...string) *infrav1.ByotHost {
	host := newClaimedByotHost(publicIP)

	for _, device := range devices {
		host.Spec.WipeDevicesOnRelease = append(host.Spec.WipeDevicesOnRelease, infrav1.WipeDevice{Path: device})
	}

	return host
}

var (
	errTestWipeDeviceNotFound = errors.New("reset user disk failed: device /dev/md1 wasn't found")
	errTestNodeUnreachable    = errors.New("node unreachable")
)

func TestByotMachineReconcileDeleteResetCarriesHostWipeList(t *testing.T) {
	t.Parallel()

	scheme := newTestScheme(t)

	err := clusterv1.AddToScheme(scheme)
	require.NoError(t, err)

	// An adopted node (not in maintenance) with a host wipe list gets the
	// full release reset: STATE + EPHEMERAL plus every listed device.
	byotMachine := newAdoptedByotMachine("203.0.113.10", "config-hash")
	byotMachine.Finalizers = []string{byotMachineFinalizer}
	host := newWipeHost("203.0.113.10", "/dev/md1", "/dev/nvme2n1")

	client := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(byotMachine, host).
		WithStatusSubresource(byotMachine, host).
		Build()

	reconciler := NewByotMachineReconciler(client)
	reconciler.probeMaintenance = func(context.Context, Endpoints) bool { return false }

	capture := &resetCapture{}
	capture.install(reconciler)

	err = client.Delete(t.Context(), byotMachine)
	require.NoError(t, err)

	result, err := reconciler.Reconcile(t.Context(), reconcile.Request{
		NamespacedName: clusterKey(byotMachine),
	})
	require.NoError(t, err)
	assert.Zero(t, result.RequeueAfter)

	assert.Equal(t, []string{"/dev/md1", "/dev/nvme2n1"}, capture.userDisks)
	assert.True(t, capture.wipeSystem, "release reset wipes system partitions")

	// Machine released, host in Releasing with no claim.
	deleted := &infrav1.ByotMachine{}
	err = client.Get(t.Context(), clusterKey(byotMachine), deleted)
	assert.True(t, apierrors.IsNotFound(err))

	released := &infrav1.ByotHost{}
	err = client.Get(t.Context(), clusterKey(host), released)
	require.NoError(t, err)
	assert.Equal(t, infrav1.HostPhaseReleasing, released.Status.Phase)
	assert.Nil(t, released.Status.ClaimRef)
}

func TestByotMachineReconcileDeleteMaintenanceBypassIssuesUserDisksOnlyReset(t *testing.T) {
	t.Parallel()

	scheme := newTestScheme(t)

	err := clusterv1.AddToScheme(scheme)
	require.NoError(t, err)

	// The node already answers in maintenance, but the host lists devices
	// to wipe: the bypass must not skip the policy. A user-disks-only
	// reset is issued (no system partitions).
	byotMachine := newByotMachine("203.0.113.10")
	byotMachine.Finalizers = []string{byotMachineFinalizer}
	host := newWipeHost("203.0.113.10", "/dev/md1")

	client := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(byotMachine, host).
		WithStatusSubresource(byotMachine, host).
		Build()

	reconciler := NewByotMachineReconciler(client)
	reconciler.probeMaintenance = func(context.Context, Endpoints) bool { return true }

	capture := &resetCapture{}
	capture.install(reconciler)

	err = client.Delete(t.Context(), byotMachine)
	require.NoError(t, err)

	result, err := reconciler.Reconcile(t.Context(), reconcile.Request{
		NamespacedName: clusterKey(byotMachine),
	})
	require.NoError(t, err)
	assert.Zero(t, result.RequeueAfter)

	assert.Equal(t, []string{"/dev/md1"}, capture.userDisks)
	assert.False(t, capture.wipeSystem, "maintenance bypass resets user disks only")

	released := &infrav1.ByotHost{}
	err = client.Get(t.Context(), clusterKey(host), released)
	require.NoError(t, err)
	assert.Equal(t, infrav1.HostPhaseReleasing, released.Status.Phase)
	assert.Nil(t, released.Status.ClaimRef)
}

func TestByotMachineReconcileDeleteWipeResetFailureBlocksAndSetsCondition(t *testing.T) {
	t.Parallel()

	scheme := newTestScheme(t)

	err := clusterv1.AddToScheme(scheme)
	require.NoError(t, err)

	// Fail-closed: a wipe reset failure keeps the ByotMachine finalizer,
	// requeues, and surfaces a WipeFailed condition on the host.
	byotMachine := newAdoptedByotMachine("203.0.113.10", "config-hash")
	byotMachine.Finalizers = []string{byotMachineFinalizer}
	host := newWipeHost("203.0.113.10", "/dev/md1")

	client := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(byotMachine, host).
		WithStatusSubresource(byotMachine, host).
		Build()

	reconciler := NewByotMachineReconciler(client)
	reconciler.probeMaintenance = func(context.Context, Endpoints) bool { return false }

	capture := &resetCapture{err: errTestWipeDeviceNotFound}
	capture.install(reconciler)

	err = client.Delete(t.Context(), byotMachine)
	require.NoError(t, err)

	result, err := reconciler.Reconcile(t.Context(), reconcile.Request{
		NamespacedName: clusterKey(byotMachine),
	})
	require.NoError(t, err)
	assert.Equal(t, requeueAfterResetIssued, result.RequeueAfter)

	// Deletion blocked: the ByotMachine keeps its finalizer.
	preserved := &infrav1.ByotMachine{}
	err = client.Get(t.Context(), clusterKey(byotMachine), preserved)
	require.NoError(t, err)
	assert.Contains(t, preserved.Finalizers, byotMachineFinalizer)

	// The host carries the WipeFailed condition naming the reset error.
	failed := &infrav1.ByotHost{}
	err = client.Get(t.Context(), clusterKey(host), failed)
	require.NoError(t, err)

	condition := conditions.Get(failed, infrav1.HostWipeFailedCondition)
	require.NotNil(t, condition)
	assert.Equal(t, "ResetFailed", condition.Reason)
	assert.Contains(t, condition.Message, "/dev/md1 wasn't found")
	assert.Equal(t, infrav1.HostPhaseClaimed, failed.Status.Phase, "host not released on wipe failure")
}

func TestByotMachineReconcileDeleteWipeResetFailureRetriesThenClearsCondition(t *testing.T) {
	t.Parallel()

	scheme := newTestScheme(t)

	err := clusterv1.AddToScheme(scheme)
	require.NoError(t, err)

	// Transient failure: the first reset fails (condition set, deletion
	// blocked), the retry succeeds (condition cleared, machine deleted).
	byotMachine := newAdoptedByotMachine("203.0.113.10", "config-hash")
	byotMachine.Finalizers = []string{byotMachineFinalizer}
	host := newWipeHost("203.0.113.10", "/dev/md1")

	client := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(byotMachine, host).
		WithStatusSubresource(byotMachine, host).
		Build()

	reconciler := NewByotMachineReconciler(client)
	reconciler.probeMaintenance = func(context.Context, Endpoints) bool { return false }

	var fail bool

	reconciler.issueReset = func(_ context.Context, _ *infrav1.ByotMachine, _ []string, _ bool) error {
		if fail {
			fail = false

			return errTestNodeUnreachable
		}

		return nil
	}

	err = client.Delete(t.Context(), byotMachine)
	require.NoError(t, err)

	fail = true
	result, err := reconcileDeletion(t, reconciler, client, byotMachine)
	require.NoError(t, err)
	assert.Equal(t, requeueAfterResetIssued, result.RequeueAfter)

	failed := &infrav1.ByotHost{}
	err = client.Get(t.Context(), clusterKey(host), failed)
	require.NoError(t, err)
	assert.NotNil(t, conditions.Get(failed, infrav1.HostWipeFailedCondition))

	result, err = reconcileDeletion(t, reconciler, client, byotMachine)
	require.NoError(t, err)
	assert.Zero(t, result.RequeueAfter)

	deleted := &infrav1.ByotMachine{}
	err = client.Get(t.Context(), clusterKey(byotMachine), deleted)
	assert.True(t, apierrors.IsNotFound(err))

	wiped := &infrav1.ByotHost{}
	err = client.Get(t.Context(), clusterKey(host), wiped)
	require.NoError(t, err)
	assert.Nil(t, conditions.Get(wiped, infrav1.HostWipeFailedCondition), "condition cleared on success")
	assert.Equal(t, infrav1.HostPhaseReleasing, wiped.Status.Phase)
}

// reconcileDeletion marks the ByotMachine deleted and runs one reconcile;
// the machine controller's delete path is driven by the DeletionTimestamp.
func reconcileDeletion(
	t *testing.T,
	reconciler *ByotMachineReconciler,
	client ctrlclient.Client,
	byotMachine *infrav1.ByotMachine,
) (ctrl.Result, error) {
	t.Helper()

	err := client.Delete(t.Context(), byotMachine)
	require.NoError(t, err)

	return reconciler.Reconcile(t.Context(), reconcile.Request{
		NamespacedName: clusterKey(byotMachine),
	})
}

func TestFinalizeUpgradeFailureResetNeverWipesUserDisks(t *testing.T) {
	t.Parallel()

	scheme := newTestScheme(t)

	err := clusterv1.AddToScheme(scheme)
	require.NoError(t, err)

	// The upgrade-failure reset must not wipe the host's listed devices:
	// an operator-retried upgrade finds the node's data intact.
	byotMachine := newAdoptedByotMachine("203.0.113.10", "config-hash")
	byotMachine.Finalizers = []string{byotMachineFinalizer}
	host := newWipeHost("203.0.113.10", "/dev/md1")

	client := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(byotMachine, host).
		WithStatusSubresource(byotMachine, host).
		Build()

	reconciler := NewByotMachineReconciler(client)

	capture := &resetCapture{}
	capture.install(reconciler)

	err = reconciler.resetAdoptedHostImpl(t.Context(), byotMachine)
	require.NoError(t, err)

	assert.Empty(t, capture.userDisks, "upgrade-failure reset never carries user disks")
	assert.True(t, capture.wipeSystem)
}

func TestByotMachineReconcileJoinPreflightFailsWithoutCredentials(t *testing.T) {
	t.Parallel()

	scheme := newTestScheme(t)

	err := clusterv1.AddToScheme(scheme)
	require.NoError(t, err)

	// 127.0.0.1 refuses every Talos API connection: the machine is neither
	// in maintenance mode nor verifiable against the cluster talosconfig,
	// and no foreign talosconfig reference exists. The join preflight must
	// fail with NoCredentials instead of blindly applying configuration.
	byotMachine := newByotMachine("127.0.0.1")
	host := newClaimedByotHost("127.0.0.1")
	byotMachine.OwnerReferences = []metav1.OwnerReference{
		{
			APIVersion: clusterv1.GroupVersion.String(),
			Kind:       "Machine",
			Name:       "test-machine",
			UID:        testMachineUID,
		},
	}
	machine := newOwningMachine("test-bootstrap")
	secret := newBootstrapSecret("test-bootstrap", "default", []byte("new-config"))
	cluster := newTalosConfigSecret("test-cluster-talosconfig", "default", []byte("cluster"))

	client := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(byotMachine, host, machine, secret, cluster).
		WithStatusSubresource(&infrav1.ByotMachine{}, &infrav1.ByotHost{}).
		Build()

	reconciler := NewByotMachineReconciler(client)

	_, err = reconciler.Reconcile(t.Context(), reconcile.Request{
		NamespacedName: clusterKey(byotMachine),
	})
	require.ErrorIs(t, err, ErrJoinNoCredentials)

	updated := &infrav1.ByotMachine{}
	err = client.Get(t.Context(), clusterKey(byotMachine), updated)
	require.NoError(t, err)
	assert.False(t, updated.Status.Ready)

	condition := conditions.Get(updated, JoinPreflightCondition)
	require.NotNil(t, condition)
	assert.Equal(t, corev1.ConditionFalse, condition.Status)
	assert.Equal(t, "NoCredentials", condition.Reason)
}

func TestResetCredentialCandidatesOrder(t *testing.T) {
	t.Parallel()

	scheme := newTestScheme(t)

	err := clusterv1.AddToScheme(scheme)
	require.NoError(t, err)

	byotMachine := newByotMachine("203.0.113.10")
	byotMachine.Spec.TalosConfigSecretRef = &infrav1.LocalObjectReference{Name: "foreign-creds"}

	foreign := newTalosConfigSecret("foreign-creds", "default", []byte("foreign"))
	cluster := newTalosConfigSecret("test-cluster-talosconfig", "default", []byte("cluster"))

	client := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(byotMachine, foreign, cluster).
		Build()

	reconciler := NewByotMachineReconciler(client)

	candidates, err := reconciler.resetCredentialCandidates(t.Context(), byotMachine)
	require.NoError(t, err)
	require.Len(t, candidates, 3)
	assert.Equal(t, []byte("foreign"), candidates[0])
	assert.Equal(t, []byte("cluster"), candidates[1])
	assert.Nil(t, candidates[2])
}

func TestResetCredentialCandidatesInsecureOnly(t *testing.T) {
	t.Parallel()

	scheme := newTestScheme(t)

	err := clusterv1.AddToScheme(scheme)
	require.NoError(t, err)

	byotMachine := newByotMachine("203.0.113.10")

	client := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(byotMachine).
		Build()

	reconciler := NewByotMachineReconciler(client)

	candidates, err := reconciler.resetCredentialCandidates(t.Context(), byotMachine)
	require.NoError(t, err)
	require.Len(t, candidates, 1)
	assert.Nil(t, candidates[0])
}

func TestAttemptResetWithoutCredentials(t *testing.T) {
	t.Parallel()

	err := attemptReset(t.Context(), [][]byte{}, Endpoints{"203.0.113.10"}, nil, true)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrNoResetCredentials)
}

//nolint:unparam // test builder: name/namespace fixed for readability
func newTalosConfigSecret(name string, namespace string, data []byte) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Data: map[string][]byte{
			talosConfigSecretDataKey: data,
		},
	}
}

var errTestKubeletNotDefined = errors.New(`service "kubelet" not defined`)

var (
	errTestWorkloadGet   = errors.New("workload api down")
	errTestWorkloadPatch = errors.New("patch forbidden")
	errTestMustNotCall   = errors.New("workload client must not be called")
	errTestByoHostGet    = errors.New("byohost get failure")
)

func TestNudgeKubeletAfterSplitReadoptFailsNonFatal(t *testing.T) {
	t.Parallel()

	byotMachine := newByotMachine("203.0.113.10")

	// Genuine bundleMatch re-adopt: bundleMatch on a not-yet-ready ByotMachine
	// whose kubelet is already Running, with a failing restart (machine
	// rebooting, kubelet service not yet defined). The nudge records a
	// warning but never reverts adoption.
	nudgeKubeletAfterReadopt(t.Context(), byotMachine, []byte("talosconfig"),
		true, false,
		func(context.Context, Endpoints, []byte, string) (bool, error) { return true, nil },
		func(context.Context, Endpoints, []byte, string) error {
			return errTestKubeletNotDefined
		})

	condition := conditions.Get(byotMachine, KubeletRestartNudgeCondition)
	require.NotNil(t, condition)
	assert.Equal(t, corev1.ConditionFalse, condition.Status)
	assert.Equal(t, "RestartFailed", condition.Reason)
	assert.Equal(t, clusterv1.ConditionSeverityWarning, condition.Severity)
	assert.Contains(t, condition.Message, `service "kubelet" not defined`)
}

func TestNudgeKubeletAfterSplitReadoptSucceeds(t *testing.T) {
	t.Parallel()

	byotMachine := newByotMachine("203.0.113.10")

	nudgeKubeletAfterReadopt(t.Context(), byotMachine, []byte("talosconfig"),
		true, false,
		func(context.Context, Endpoints, []byte, string) (bool, error) { return true, nil },
		func(context.Context, Endpoints, []byte, string) error {
			return nil
		})

	condition := conditions.Get(byotMachine, KubeletRestartNudgeCondition)
	require.NotNil(t, condition)
	assert.Equal(t, corev1.ConditionTrue, condition.Status)
}

func TestNudgeKubeletAfterSplitReadoptSkipsWhenNotBundleMatch(t *testing.T) {
	t.Parallel()

	byotMachine := newByotMachine("203.0.113.10")

	// Fresh maintenance-mode adoption (bundleMatch=false): no kubelet restart
	// nudge is issued, the kubelet starts on boot.
	nudgeKubeletAfterReadopt(t.Context(), byotMachine, nil, false, false,
		func(context.Context, Endpoints, []byte, string) (bool, error) {
			t.Fatal("running probe must not be called when bundleMatch is false")

			return false, nil
		},
		func(context.Context, Endpoints, []byte, string) error {
			t.Fatal("restart must not be called when bundleMatch is false")

			return nil
		})

	assert.Nil(t, conditions.Get(byotMachine, KubeletRestartNudgeCondition))
}

func TestNudgeKubeletAfterSplitReadoptSkipsWhenAlreadyReady(t *testing.T) {
	t.Parallel()

	byotMachine := newByotMachine("203.0.113.10")

	// Re-apply on an already-adopted machine (wasReady=true): no nudge, the
	// kubelet picks up the updated config without a restart.
	nudgeKubeletAfterReadopt(t.Context(), byotMachine, []byte("talosconfig"), true, true,
		func(context.Context, Endpoints, []byte, string) (bool, error) {
			t.Fatal("running probe must not be called when the machine was already ready")

			return false, nil
		},
		func(context.Context, Endpoints, []byte, string) error {
			t.Fatal("restart must not be called when the machine was already ready")

			return nil
		})

	assert.Nil(t, conditions.Get(byotMachine, KubeletRestartNudgeCondition))
}

func TestNudgeKubeletAfterSplitReadoptSkipsFreshAdoption(t *testing.T) {
	t.Parallel()

	byotMachine := newByotMachine("203.0.113.10")

	// Fresh maintenance-mode adoption: the first apply reboots the machine,
	// and a stale-cache reconcile probes bundleMatch=true with wasReady=false
	// before the kubelet is back up. The running probe reports not-Running,
	// so the nudge must not fire: the kubelet registers on boot. This is the
	// race that previously recorded a spurious
	// KubeletRestartNudge=False/RestartFailed right after a first adoption.
	nudgeKubeletAfterReadopt(t.Context(), byotMachine, []byte("talosconfig"), true, false,
		func(context.Context, Endpoints, []byte, string) (bool, error) { return false, nil },
		func(context.Context, Endpoints, []byte, string) error {
			t.Fatal("restart must not be called when the kubelet is not yet running")

			return nil
		})

	assert.Nil(t, conditions.Get(byotMachine, KubeletRestartNudgeCondition))
}

func TestNudgeKubeletAfterSplitReadoptSkipsOnRunningProbeError(t *testing.T) {
	t.Parallel()

	byotMachine := newByotMachine("203.0.113.10")

	// The running probe fails (machine rebooting, Talos API unreachable): the
	// nudge is skipped without recording a condition. The kubelet registers
	// on boot regardless.
	nudgeKubeletAfterReadopt(t.Context(), byotMachine, []byte("talosconfig"), true, false,
		func(context.Context, Endpoints, []byte, string) (bool, error) { return false, errTestKubeletNotDefined },
		func(context.Context, Endpoints, []byte, string) error {
			t.Fatal("restart must not be called when the running probe fails")

			return nil
		})

	assert.Nil(t, conditions.Get(byotMachine, KubeletRestartNudgeCondition))
}

func TestNudgeKubeletAfterSplitReadoptFiresOnRoundTrip(t *testing.T) {
	t.Parallel()

	byotMachine := newByotMachine("203.0.113.10")

	// Re-adopt after deletion: the ByotMachine is deleted by Cluster API
	// and recreated by Helm with no prior config hash, but the host still
	// carries the bundle (bundleMatch=true). Its kubelet is Running with a
	// Node deleted by Cluster API, so the nudge must restart it to
	// re-register. The previouslyAdopted (config hash) guard could not
	// distinguish this from a fresh adoption; the running probe can.
	nudgeKubeletAfterReadopt(t.Context(), byotMachine, []byte("talosconfig"), true, false,
		func(context.Context, Endpoints, []byte, string) (bool, error) { return true, nil },
		func(context.Context, Endpoints, []byte, string) error {
			return nil
		})

	condition := conditions.Get(byotMachine, KubeletRestartNudgeCondition)
	require.NotNil(t, condition)
	assert.Equal(t, corev1.ConditionTrue, condition.Status)
}

func TestEnsureNodeLinkedRetriggersWhenNoNodeRef(t *testing.T) {
	t.Parallel()

	scheme := newTestScheme(t)

	err := clusterv1.AddToScheme(scheme)
	require.NoError(t, err)

	byotMachine := newAdoptedByotMachine("203.0.113.10", "hash")
	machine := newOwningMachine("test-bootstrap") // no NodeRef

	client := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(byotMachine, machine).
		WithStatusSubresource(&infrav1.ByotMachine{}).
		Build()

	reconciler := NewByotMachineReconciler(client)
	patchHelper, err := patch.NewHelper(byotMachine, client)
	require.NoError(t, err)

	result, err := reconciler.ensureNodeLinked(t.Context(), patchHelper, byotMachine, machine)
	require.NoError(t, err)
	assert.Equal(t, requeueAfterNodeLink, result.RequeueAfter)

	updated := &infrav1.ByotMachine{}
	err = client.Get(t.Context(), clusterKey(byotMachine), updated)
	require.NoError(t, err)
	assert.Contains(t, updated.Annotations, nodeLinkRetriggerAnnotation)
}

func TestEnsureNodeLinkedClearsAnnotationWhenLinked(t *testing.T) {
	t.Parallel()

	scheme := newTestScheme(t)

	err := clusterv1.AddToScheme(scheme)
	require.NoError(t, err)

	byotMachine := newAdoptedByotMachine("203.0.113.10", "hash")
	byotMachine.Annotations = map[string]string{nodeLinkRetriggerAnnotation: "12345"}
	machine := newOwningMachine("test-bootstrap")
	machine.Status.NodeRef = &corev1.ObjectReference{Name: "test-node"} // node now linked

	client := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(byotMachine, machine).
		WithStatusSubresource(&infrav1.ByotMachine{}).
		Build()

	reconciler := NewByotMachineReconciler(client)
	patchHelper, err := patch.NewHelper(byotMachine, client)
	require.NoError(t, err)

	result, err := reconciler.ensureNodeLinked(t.Context(), patchHelper, byotMachine, machine)
	require.NoError(t, err)
	assert.Zero(t, result.RequeueAfter)

	updated := &infrav1.ByotMachine{}
	err = client.Get(t.Context(), clusterKey(byotMachine), updated)
	require.NoError(t, err)
	assert.NotContains(t, updated.Annotations, nodeLinkRetriggerAnnotation)
}

func TestEnsureNodeLinkedNoopWhenNotReady(t *testing.T) {
	t.Parallel()

	scheme := newTestScheme(t)

	err := clusterv1.AddToScheme(scheme)
	require.NoError(t, err)

	// Not yet adopted: nothing to link, no requeue.
	byotMachine := newByotMachine("203.0.113.10")
	machine := newOwningMachine("test-bootstrap")

	client := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(byotMachine, machine).
		WithStatusSubresource(&infrav1.ByotMachine{}).
		Build()

	reconciler := NewByotMachineReconciler(client)
	patchHelper, err := patch.NewHelper(byotMachine, client)
	require.NoError(t, err)

	result, err := reconciler.ensureNodeLinked(t.Context(), patchHelper, byotMachine, machine)
	require.NoError(t, err)
	assert.Zero(t, result.RequeueAfter)
}

func TestWithoutNodeLinkRetriggerStripsAnnotation(t *testing.T) {
	t.Parallel()

	const otherKey = "other"

	t.Run("nil map returns empty map", func(t *testing.T) {
		t.Parallel()
		assert.Equal(t, map[string]string{}, withoutNodeLinkRetrigger(nil))
	})

	t.Run("strips only the node-link annotation", func(t *testing.T) {
		t.Parallel()

		got := withoutNodeLinkRetrigger(map[string]string{
			nodeLinkRetriggerAnnotation: "1700000000000000000",
			otherKey:                    "kept",
		})
		assert.Equal(t, map[string]string{otherKey: "kept"}, got)
	})
}

func TestNodeLinkRetriggerSelfFilterUpdate(t *testing.T) {
	t.Parallel()

	makeMachine := func(annotations map[string]string, generation int64) *infrav1.ByotMachine {
		m := newByotMachine("203.0.113.10")
		m.Annotations = annotations
		m.Generation = generation

		return m
	}

	t.Run("drops annotation-only bump", func(t *testing.T) {
		t.Parallel()

		oldObj := makeMachine(map[string]string{nodeLinkRetriggerAnnotation: "1"}, 1)
		newObj := makeMachine(map[string]string{nodeLinkRetriggerAnnotation: "2"}, 1)
		assert.False(t, nodeLinkRetriggerSelfFilter{}.Update(event.UpdateEvent{
			ObjectOld: oldObj, ObjectNew: newObj,
		}))
	})

	t.Run("drops annotation removal", func(t *testing.T) {
		t.Parallel()

		oldObj := makeMachine(map[string]string{nodeLinkRetriggerAnnotation: "1"}, 1)
		newObj := makeMachine(map[string]string{}, 1)
		assert.False(t, nodeLinkRetriggerSelfFilter{}.Update(event.UpdateEvent{
			ObjectOld: oldObj, ObjectNew: newObj,
		}))
	})

	t.Run("keeps spec change despite annotation bump", func(t *testing.T) {
		t.Parallel()

		oldObj := makeMachine(map[string]string{nodeLinkRetriggerAnnotation: "1"}, 1)
		newObj := makeMachine(map[string]string{nodeLinkRetriggerAnnotation: "2"}, 2)
		assert.True(t, nodeLinkRetriggerSelfFilter{}.Update(event.UpdateEvent{
			ObjectOld: oldObj, ObjectNew: newObj,
		}))
	})

	t.Run("keeps other annotation change", func(t *testing.T) {
		t.Parallel()

		oldObj := makeMachine(map[string]string{nodeLinkRetriggerAnnotation: "1"}, 1)
		newObj := makeMachine(map[string]string{nodeLinkRetriggerAnnotation: "2", "other": "added"}, 1)
		assert.True(t, nodeLinkRetriggerSelfFilter{}.Update(event.UpdateEvent{
			ObjectOld: oldObj, ObjectNew: newObj,
		}))
	})

	t.Run("keeps when old is nil", func(t *testing.T) {
		t.Parallel()

		newObj := makeMachine(map[string]string{nodeLinkRetriggerAnnotation: "1"}, 1)
		assert.True(t, nodeLinkRetriggerSelfFilter{}.Update(event.UpdateEvent{
			ObjectNew: newObj,
		}))
	})
}

func TestNodeLinkRetriggerSelfFilterCreateDeleteGeneric(t *testing.T) {
	t.Parallel()

	filter := nodeLinkRetriggerSelfFilter{}
	assert.True(t, filter.Create(event.CreateEvent{}))
	assert.True(t, filter.Delete(event.DeleteEvent{}))
	assert.True(t, filter.Generic(event.GenericEvent{}))
}

// newWorkloadNode builds a workload-cluster Node named after the owning
// Machine, with an empty providerID (the host-registry default: the kubelet
// self-reports none because the IP is resolved at claim time).
//

func newWorkloadNode(name string, providerID string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       corev1.NodeSpec{ProviderID: providerID},
	}
}

// getInterceptor returns interceptor.Funcs whose Get fails with err.
func getInterceptor(err error) interceptor.Funcs {
	return interceptor.Funcs{
		Get: func(
			context.Context,
			ctrlclient.WithWatch,
			ctrlclient.ObjectKey,
			ctrlclient.Object,
			...ctrlclient.GetOption,
		) error {
			return err
		},
	}
}

// patchInterceptor returns interceptor.Funcs whose Patch fails with err, or
// aborts the test with msg when fatal is set.
func patchInterceptor(t *testing.T, err error, fatal bool, msg string) interceptor.Funcs {
	t.Helper()

	return interceptor.Funcs{
		Patch: func(
			context.Context,
			ctrlclient.WithWatch,
			ctrlclient.Object,
			ctrlclient.Patch,
			...ctrlclient.PatchOption,
		) error {
			if fatal {
				t.Fatal(msg)
			}

			return err
		},
	}
}

// workloadClientBuilder returns a fake client builder with the schemes needed
// to host workload-cluster Nodes (core v1 only).
func workloadClientBuilder(t *testing.T) *fake.ClientBuilder {
	t.Helper()

	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))

	return fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&corev1.Node{})
}

func TestUpdateNodeProviderIDPatchesNodeAndSetsFlag(t *testing.T) {
	t.Parallel()

	byotMachine := newAdoptedByotMachine("203.0.113.10", "hash")
	machine := newOwningMachine("test-bootstrap")
	node := newWorkloadNode(testMachineName, "") // kubelet reported no providerID

	workload := workloadClientBuilder(t).WithObjects(node).Build()

	mgmtClient := fake.NewClientBuilder().
		WithScheme(newTestScheme(t)).
		WithObjects(byotMachine).
		WithStatusSubresource(&infrav1.ByotMachine{}).
		Build()

	reconciler := NewByotMachineReconciler(mgmtClient)
	reconciler.getWorkloadClient = func(context.Context, types.NamespacedName) (ctrlclient.Client, error) {
		return workload, nil
	}
	patchHelper, err := patch.NewHelper(byotMachine, mgmtClient)
	require.NoError(t, err)

	result, err := reconciler.updateNodeProviderID(t.Context(), patchHelper, byotMachine, machine)
	require.NoError(t, err)
	assert.Zero(t, result.RequeueAfter)

	updated := &infrav1.ByotMachine{}
	require.NoError(t, mgmtClient.Get(t.Context(), clusterKey(byotMachine), updated))
	assert.True(t, updated.Status.NodeUpdated)

	patched := &corev1.Node{}
	require.NoError(t, workload.Get(t.Context(), ctrlclient.ObjectKey{Name: testMachineName}, patched))
	assert.Equal(t, infrav1.ProviderIDPrefix+"203.0.113.10", patched.Spec.ProviderID)
}

// TestUpdateNodeProviderIDDoesNotPatchAddresses verifies BYOT does not
// touch Node addresses — the kubelet owns them. ProviderID is set;
// kubelet-set addresses are preserved, no ExternalIP added.
func TestUpdateNodeProviderIDDoesNotPatchAddresses(t *testing.T) {
	t.Parallel()

	byotMachine := newAdoptedByotMachine("203.0.113.10", "hash")
	machine := newOwningMachine("test-bootstrap")

	node := newWorkloadNode(testMachineName, "")
	node.Status.Addresses = []corev1.NodeAddress{
		{Type: corev1.NodeInternalIP, Address: testHostInternalIP},
		{Type: corev1.NodeHostName, Address: "test-machine"},
	}

	workload := workloadClientBuilder(t).WithObjects(node).Build()

	mgmtClient := fake.NewClientBuilder().
		WithScheme(newTestScheme(t)).
		WithObjects(byotMachine).
		WithStatusSubresource(&infrav1.ByotMachine{}).
		Build()

	reconciler := NewByotMachineReconciler(mgmtClient)
	reconciler.getWorkloadClient = func(context.Context, types.NamespacedName) (ctrlclient.Client, error) {
		return workload, nil
	}
	patchHelper, err := patch.NewHelper(byotMachine, mgmtClient)
	require.NoError(t, err)

	result, err := reconciler.updateNodeProviderID(t.Context(), patchHelper, byotMachine, machine)
	require.NoError(t, err)
	assert.Zero(t, result.RequeueAfter)

	patched := &corev1.Node{}
	require.NoError(t, workload.Get(t.Context(), ctrlclient.ObjectKey{Name: testMachineName}, patched))
	assert.Equal(t, infrav1.ProviderIDPrefix+"203.0.113.10", patched.Spec.ProviderID)

	// Addresses unchanged — no ExternalIP added.
	assertHasNodeAddress(t, patched, corev1.NodeInternalIP, testHostInternalIP)
	assertHasNodeAddress(t, patched, corev1.NodeHostName, "test-machine")

	for _, addr := range patched.Status.Addresses {
		assert.NotEqual(t, corev1.NodeExternalIP, addr.Type,
			"must not add ExternalIP to workload Node")
	}
}

func TestUpdateNodeProviderIDNoopWhenNodeUpdated(t *testing.T) {
	t.Parallel()

	byotMachine := newAdoptedByotMachine("203.0.113.10", "hash")
	byotMachine.Status.NodeUpdated = true // already patched once
	machine := newOwningMachine("test-bootstrap")

	calls := 0
	workload := workloadClientBuilder(t).WithObjects(newWorkloadNode(testMachineName, "")).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(
				context.Context,
				ctrlclient.WithWatch,
				ctrlclient.ObjectKey,
				ctrlclient.Object,
				...ctrlclient.GetOption,
			) error {
				calls++

				return nil
			},
			Patch: patchInterceptor(t, nil, true, "must not patch when already NodeUpdated").Patch,
		}).Build()

	mgmtClient := fake.NewClientBuilder().
		WithScheme(newTestScheme(t)).
		WithObjects(byotMachine).
		WithStatusSubresource(&infrav1.ByotMachine{}).
		Build()

	reconciler := NewByotMachineReconciler(mgmtClient)
	reconciler.getWorkloadClient = func(context.Context, types.NamespacedName) (ctrlclient.Client, error) {
		return workload, nil
	}
	patchHelper, err := patch.NewHelper(byotMachine, mgmtClient)
	require.NoError(t, err)

	result, err := reconciler.updateNodeProviderID(t.Context(), patchHelper, byotMachine, machine)
	require.NoError(t, err)
	assert.Zero(t, result.RequeueAfter)
	assert.Zero(t, calls)
}

func TestUpdateNodeProviderIDNoopWhenNotAdopted(t *testing.T) {
	t.Parallel()

	byotMachine := newByotMachine("203.0.113.10") // no providerID, not ready
	machine := newOwningMachine("test-bootstrap")

	mgmtClient := fake.NewClientBuilder().
		WithScheme(newTestScheme(t)).
		WithObjects(byotMachine).
		WithStatusSubresource(&infrav1.ByotMachine{}).
		Build()

	reconciler := NewByotMachineReconciler(mgmtClient)
	reconciler.getWorkloadClient = func(context.Context, types.NamespacedName) (ctrlclient.Client, error) {
		return nil, errTestMustNotCall
	}
	patchHelper, err := patch.NewHelper(byotMachine, mgmtClient)
	require.NoError(t, err)

	result, err := reconciler.updateNodeProviderID(t.Context(), patchHelper, byotMachine, machine)
	require.NoError(t, err)
	assert.Zero(t, result.RequeueAfter)
}

func TestUpdateNodeProviderIDNoopWhenNoClusterCache(t *testing.T) {
	t.Parallel()

	byotMachine := newAdoptedByotMachine("203.0.113.10", "hash")
	machine := newOwningMachine("test-bootstrap")

	mgmtClient := fake.NewClientBuilder().
		WithScheme(newTestScheme(t)).
		WithObjects(byotMachine).
		WithStatusSubresource(&infrav1.ByotMachine{}).
		Build()

	reconciler := NewByotMachineReconciler(mgmtClient) // getWorkloadClient nil
	patchHelper, err := patch.NewHelper(byotMachine, mgmtClient)
	require.NoError(t, err)

	result, err := reconciler.updateNodeProviderID(t.Context(), patchHelper, byotMachine, machine)
	require.NoError(t, err)
	assert.Zero(t, result.RequeueAfter)

	updated := &infrav1.ByotMachine{}
	require.NoError(t, mgmtClient.Get(t.Context(), clusterKey(byotMachine), updated))
	assert.False(t, updated.Status.NodeUpdated)
}

// TestUpdateNodeProviderIDRequeuesWhenClusterNotConnected verifies that
// when ClusterCache returns ErrClusterNotConnected and the kubeconfig
// secret is not yet available, the IP-direct fallback requeues.
func TestUpdateNodeProviderIDRequeuesWhenClusterNotConnected(t *testing.T) {
	t.Parallel()

	byotMachine := newAdoptedByotMachine("203.0.113.10", "hash")
	machine := newOwningMachine("test-bootstrap")

	mgmtClient := fake.NewClientBuilder().
		WithScheme(newTestScheme(t)).
		WithObjects(byotMachine).
		WithStatusSubresource(&infrav1.ByotMachine{}).
		Build()

	reconciler := NewByotMachineReconciler(mgmtClient)
	reconciler.getWorkloadClient = func(context.Context, types.NamespacedName) (ctrlclient.Client, error) {
		return nil, clustercache.ErrClusterNotConnected
	}
	patchHelper, err := patch.NewHelper(byotMachine, mgmtClient)
	require.NoError(t, err)

	result, err := reconciler.updateNodeProviderID(t.Context(), patchHelper, byotMachine, machine)
	require.NoError(t, err)
	assert.Equal(t, requeueAfterNodeLink, result.RequeueAfter)

	updated := &infrav1.ByotMachine{}
	require.NoError(t, mgmtClient.Get(t.Context(), clusterKey(byotMachine), updated))
	assert.False(t, updated.Status.NodeUpdated)
}

func TestUpdateNodeProviderIDRequeuesWhenNodeNotFound(t *testing.T) {
	t.Parallel()

	byotMachine := newAdoptedByotMachine("203.0.113.10", "hash")
	machine := newOwningMachine("test-bootstrap")

	workload := workloadClientBuilder(t).Build() // no Node

	mgmtClient := fake.NewClientBuilder().
		WithScheme(newTestScheme(t)).
		WithObjects(byotMachine).
		WithStatusSubresource(&infrav1.ByotMachine{}).
		Build()

	reconciler := NewByotMachineReconciler(mgmtClient)
	reconciler.getWorkloadClient = func(context.Context, types.NamespacedName) (ctrlclient.Client, error) {
		return workload, nil
	}
	patchHelper, err := patch.NewHelper(byotMachine, mgmtClient)
	require.NoError(t, err)

	result, err := reconciler.updateNodeProviderID(t.Context(), patchHelper, byotMachine, machine)
	require.NoError(t, err)
	assert.Equal(t, requeueAfterNodeLink, result.RequeueAfter)
}

func TestUpdateNodeProviderIDMarksUpdatedWhenAlreadyMatching(t *testing.T) {
	t.Parallel()

	byotMachine := newAdoptedByotMachine("203.0.113.10", "hash")
	machine := newOwningMachine("test-bootstrap")
	// A prior run already patched the Node.
	node := newWorkloadNode(testMachineName, infrav1.ProviderIDPrefix+"203.0.113.10")

	patched := false
	workload := workloadClientBuilder(t).WithObjects(node).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(
				context.Context,
				ctrlclient.WithWatch,
				ctrlclient.Object,
				ctrlclient.Patch,
				...ctrlclient.PatchOption,
			) error {
				patched = true

				return nil
			},
		}).Build()

	mgmtClient := fake.NewClientBuilder().
		WithScheme(newTestScheme(t)).
		WithObjects(byotMachine).
		WithStatusSubresource(&infrav1.ByotMachine{}).
		Build()

	reconciler := NewByotMachineReconciler(mgmtClient)
	reconciler.getWorkloadClient = func(context.Context, types.NamespacedName) (ctrlclient.Client, error) {
		return workload, nil
	}
	patchHelper, err := patch.NewHelper(byotMachine, mgmtClient)
	require.NoError(t, err)

	result, err := reconciler.updateNodeProviderID(t.Context(), patchHelper, byotMachine, machine)
	require.NoError(t, err)
	assert.Zero(t, result.RequeueAfter)
	assert.False(t, patched)

	updated := &infrav1.ByotMachine{}
	require.NoError(t, mgmtClient.Get(t.Context(), clusterKey(byotMachine), updated))
	assert.True(t, updated.Status.NodeUpdated)
}

func TestUpdateNodeProviderIDReturnsErrorOnGetFailure(t *testing.T) {
	t.Parallel()

	byotMachine := newAdoptedByotMachine("203.0.113.10", "hash")
	machine := newOwningMachine("test-bootstrap")

	errGet := errTestWorkloadGet
	workload := workloadClientBuilder(t).
		WithInterceptorFuncs(getInterceptor(errGet)).Build()

	mgmtClient := fake.NewClientBuilder().
		WithScheme(newTestScheme(t)).
		WithObjects(byotMachine).
		WithStatusSubresource(&infrav1.ByotMachine{}).
		Build()

	reconciler := NewByotMachineReconciler(mgmtClient)
	reconciler.getWorkloadClient = func(context.Context, types.NamespacedName) (ctrlclient.Client, error) {
		return workload, nil
	}
	patchHelper, err := patch.NewHelper(byotMachine, mgmtClient)
	require.NoError(t, err)

	_, err = reconciler.updateNodeProviderID(t.Context(), patchHelper, byotMachine, machine)
	require.ErrorIs(t, err, errGet)
}

func TestUpdateNodeProviderIDReturnsErrorOnPatchFailure(t *testing.T) {
	t.Parallel()

	byotMachine := newAdoptedByotMachine("203.0.113.10", "hash")
	machine := newOwningMachine("test-bootstrap")
	node := newWorkloadNode(testMachineName, "")

	errPatch := errTestWorkloadPatch
	workload := workloadClientBuilder(t).WithObjects(node).
		WithInterceptorFuncs(patchInterceptor(t, errPatch, false, "")).Build()

	mgmtClient := fake.NewClientBuilder().
		WithScheme(newTestScheme(t)).
		WithObjects(byotMachine).
		WithStatusSubresource(&infrav1.ByotMachine{}).
		Build()

	reconciler := NewByotMachineReconciler(mgmtClient)
	reconciler.getWorkloadClient = func(context.Context, types.NamespacedName) (ctrlclient.Client, error) {
		return workload, nil
	}
	patchHelper, err := patch.NewHelper(byotMachine, mgmtClient)
	require.NoError(t, err)

	_, err = reconciler.updateNodeProviderID(t.Context(), patchHelper, byotMachine, machine)
	require.ErrorIs(t, err, errPatch)

	updated := &infrav1.ByotMachine{}
	require.NoError(t, mgmtClient.Get(t.Context(), clusterKey(byotMachine), updated))
	assert.False(t, updated.Status.NodeUpdated)
}

func TestUpdateNodeProviderIDNoopWhenProviderIDSet(t *testing.T) {
	t.Parallel()

	byotMachine := newAdoptedByotMachine("203.0.113.10", "hash")
	machine := newOwningMachine("test-bootstrap")

	node := newWorkloadNode(testMachineName, infrav1.ProviderIDPrefix+"203.0.113.10")

	patchCalls := 0
	workload := workloadClientBuilder(t).WithObjects(node).
		WithInterceptorFuncs(patchCountInterceptor(&patchCalls)).Build()

	mgmtClient := fake.NewClientBuilder().
		WithScheme(newTestScheme(t)).
		WithObjects(byotMachine).
		WithStatusSubresource(&infrav1.ByotMachine{}).
		Build()

	reconciler := NewByotMachineReconciler(mgmtClient)
	reconciler.getWorkloadClient = func(context.Context, types.NamespacedName) (ctrlclient.Client, error) {
		return workload, nil
	}
	patchHelper, err := patch.NewHelper(byotMachine, mgmtClient)
	require.NoError(t, err)

	result, err := reconciler.updateNodeProviderID(t.Context(), patchHelper, byotMachine, machine)
	require.NoError(t, err)
	assert.Zero(t, result.RequeueAfter)
	assert.Zero(t, patchCalls)

	updated := &infrav1.ByotMachine{}
	require.NoError(t, mgmtClient.Get(t.Context(), clusterKey(byotMachine), updated))
	assert.True(t, updated.Status.NodeUpdated)
}

// TestUpdateNodeProviderIDFallsBackToIPDirectOnClusterNotConnected verifies
// that when ClusterCache returns ErrClusterNotConnected, the controller
// falls back to the ipDirectClient seam and patches the workload Node.
func TestUpdateNodeProviderIDFallsBackToIPDirectOnClusterNotConnected(t *testing.T) {
	t.Parallel()

	byotMachine := newAdoptedByotMachine("203.0.113.10", "hash")
	machine := newOwningMachine("test-bootstrap")
	node := newWorkloadNode(testMachineName, "")

	workload := workloadClientBuilder(t).WithObjects(node).Build()

	mgmtClient := fake.NewClientBuilder().
		WithScheme(newTestScheme(t)).
		WithObjects(byotMachine).
		WithStatusSubresource(&infrav1.ByotMachine{}).
		Build()

	reconciler := NewByotMachineReconciler(mgmtClient)
	reconciler.getWorkloadClient = func(context.Context, types.NamespacedName) (ctrlclient.Client, error) {
		return nil, clustercache.ErrClusterNotConnected
	}
	reconciler.ipDirectClient = func(
		context.Context, types.NamespacedName, *infrav1.ByotMachine,
	) (ctrlclient.Client, error) {
		return workload, nil
	}
	patchHelper, err := patch.NewHelper(byotMachine, mgmtClient)
	require.NoError(t, err)

	result, err := reconciler.updateNodeProviderID(t.Context(), patchHelper, byotMachine, machine)
	require.NoError(t, err)
	assert.Zero(t, result.RequeueAfter)

	updated := &infrav1.ByotMachine{}
	require.NoError(t, mgmtClient.Get(t.Context(), clusterKey(byotMachine), updated))
	assert.True(t, updated.Status.NodeUpdated)

	patched := &corev1.Node{}
	require.NoError(t, workload.Get(t.Context(), ctrlclient.ObjectKey{Name: testMachineName}, patched))
	assert.Equal(t, infrav1.ProviderIDPrefix+"203.0.113.10", patched.Spec.ProviderID)
}

// TestUpdateNodeProviderIDRemovesUninitializedTaint verifies that the
// node.cloudprovider.kubernetes.io/uninitialized taint is removed in the
// same patch as providerID.
func TestUpdateNodeProviderIDRemovesUninitializedTaint(t *testing.T) {
	t.Parallel()

	byotMachine := newAdoptedByotMachine("203.0.113.10", "hash")
	machine := newOwningMachine("test-bootstrap")
	node := newWorkloadNodeWithTaints(testMachineName, "", corev1.Taint{
		Key:    cloudproviderapi.TaintExternalCloudProvider,
		Effect: corev1.TaintEffectNoSchedule,
	})

	workload := workloadClientBuilder(t).WithObjects(node).Build()

	mgmtClient := fake.NewClientBuilder().
		WithScheme(newTestScheme(t)).
		WithObjects(byotMachine).
		WithStatusSubresource(&infrav1.ByotMachine{}).
		Build()

	reconciler := NewByotMachineReconciler(mgmtClient)
	reconciler.getWorkloadClient = func(context.Context, types.NamespacedName) (ctrlclient.Client, error) {
		return workload, nil
	}
	patchHelper, err := patch.NewHelper(byotMachine, mgmtClient)
	require.NoError(t, err)

	result, err := reconciler.updateNodeProviderID(t.Context(), patchHelper, byotMachine, machine)
	require.NoError(t, err)
	assert.Zero(t, result.RequeueAfter)

	updated := &infrav1.ByotMachine{}
	require.NoError(t, mgmtClient.Get(t.Context(), clusterKey(byotMachine), updated))
	assert.True(t, updated.Status.NodeUpdated)

	patched := &corev1.Node{}
	require.NoError(t, workload.Get(t.Context(), ctrlclient.ObjectKey{Name: testMachineName}, patched))
	assert.Equal(t, infrav1.ProviderIDPrefix+"203.0.113.10", patched.Spec.ProviderID)

	for _, taint := range patched.Spec.Taints {
		assert.NotEqual(t, cloudproviderapi.TaintExternalCloudProvider, taint.Key,
			"uninitialized taint must be removed")
	}

	assert.Empty(t, patched.Spec.Taints, "no taints should remain")
}

// TestUpdateNodeProviderIDPreservesExistingTaints verifies that only the
// uninitialized taint is removed; other taints (e.g. node-role control-plane)
// are preserved.
func TestUpdateNodeProviderIDPreservesExistingTaints(t *testing.T) {
	t.Parallel()

	byotMachine := newAdoptedByotMachine("203.0.113.10", "hash")
	machine := newOwningMachine("test-bootstrap")

	controlPlaneTaint := corev1.Taint{
		Key:    "node-role.kubernetes.io/control-plane",
		Effect: corev1.TaintEffectNoSchedule,
	}
	uninitializedTaint := corev1.Taint{
		Key:    cloudproviderapi.TaintExternalCloudProvider,
		Effect: corev1.TaintEffectNoSchedule,
	}
	node := newWorkloadNodeWithTaints(testMachineName, "", controlPlaneTaint, uninitializedTaint)

	workload := workloadClientBuilder(t).WithObjects(node).Build()

	mgmtClient := fake.NewClientBuilder().
		WithScheme(newTestScheme(t)).
		WithObjects(byotMachine).
		WithStatusSubresource(&infrav1.ByotMachine{}).
		Build()

	reconciler := NewByotMachineReconciler(mgmtClient)
	reconciler.getWorkloadClient = func(context.Context, types.NamespacedName) (ctrlclient.Client, error) {
		return workload, nil
	}
	patchHelper, err := patch.NewHelper(byotMachine, mgmtClient)
	require.NoError(t, err)

	result, err := reconciler.updateNodeProviderID(t.Context(), patchHelper, byotMachine, machine)
	require.NoError(t, err)
	assert.Zero(t, result.RequeueAfter)

	patched := &corev1.Node{}
	require.NoError(t, workload.Get(t.Context(), ctrlclient.ObjectKey{Name: testMachineName}, patched))

	assert.Len(t, patched.Spec.Taints, 1, "only the control-plane taint should remain")
	assert.Equal(t, controlPlaneTaint.Key, patched.Spec.Taints[0].Key)
}

// TestUpdateNodeProviderIDNoTaintRemovalWhenAlreadyAbsent verifies that
// when the Node has no uninitialized taint, the patch proceeds normally
// for providerID without taint removal.
func TestUpdateNodeProviderIDNoTaintRemovalWhenAlreadyAbsent(t *testing.T) {
	t.Parallel()

	byotMachine := newAdoptedByotMachine("203.0.113.10", "hash")
	machine := newOwningMachine("test-bootstrap")

	// Node with a control-plane taint but NO uninitialized taint.
	controlPlaneTaint := corev1.Taint{
		Key:    "node-role.kubernetes.io/control-plane",
		Effect: corev1.TaintEffectNoSchedule,
	}
	node := newWorkloadNodeWithTaints(testMachineName, "", controlPlaneTaint)

	workload := workloadClientBuilder(t).WithObjects(node).Build()

	mgmtClient := fake.NewClientBuilder().
		WithScheme(newTestScheme(t)).
		WithObjects(byotMachine).
		WithStatusSubresource(&infrav1.ByotMachine{}).
		Build()

	reconciler := NewByotMachineReconciler(mgmtClient)
	reconciler.getWorkloadClient = func(context.Context, types.NamespacedName) (ctrlclient.Client, error) {
		return workload, nil
	}
	patchHelper, err := patch.NewHelper(byotMachine, mgmtClient)
	require.NoError(t, err)

	result, err := reconciler.updateNodeProviderID(t.Context(), patchHelper, byotMachine, machine)
	require.NoError(t, err)
	assert.Zero(t, result.RequeueAfter)

	updated := &infrav1.ByotMachine{}
	require.NoError(t, mgmtClient.Get(t.Context(), clusterKey(byotMachine), updated))
	assert.True(t, updated.Status.NodeUpdated)

	patched := &corev1.Node{}
	require.NoError(t, workload.Get(t.Context(), ctrlclient.ObjectKey{Name: testMachineName}, patched))
	assert.Equal(t, infrav1.ProviderIDPrefix+"203.0.113.10", patched.Spec.ProviderID)

	// Control-plane taint preserved (not removed — only uninitialized
	// taint would be removed, and it was absent).
	assert.Len(t, patched.Spec.Taints, 1)
	assert.Equal(t, controlPlaneTaint.Key, patched.Spec.Taints[0].Key)
}

// newWorkloadNodeWithTaints builds a workload Node with the given taints.
func newWorkloadNodeWithTaints(name string, providerID string, taints ...corev1.Taint) *corev1.Node {
	node := newWorkloadNode(name, providerID)
	node.Spec.Taints = taints

	return node
}

// assertHasNodeAddress asserts that a Node's status.addresses contains an
// entry of the given type with the given address.
func assertHasNodeAddress(
	t *testing.T, node *corev1.Node, addrType corev1.NodeAddressType, address string,
) {
	t.Helper()

	for _, addr := range node.Status.Addresses {
		if addr.Type == addrType && addr.Address == address {
			return
		}
	}

	t.Fatalf("Node %s missing address %s=%s; have %v",
		node.Name, addrType, address, node.Status.Addresses)
}

// patchCountInterceptor returns interceptor.Funcs whose Patch and
// SubResourcePatch both increment *calls, for asserting no patches issued.
func patchCountInterceptor(calls *int) interceptor.Funcs {
	return interceptor.Funcs{
		Patch: func(
			context.Context,
			ctrlclient.WithWatch,
			ctrlclient.Object,
			ctrlclient.Patch,
			...ctrlclient.PatchOption,
		) error {
			*calls++

			return nil
		},
		SubResourcePatch: func(
			_ context.Context,
			_ ctrlclient.Client,
			_ string,
			_ ctrlclient.Object,
			_ ctrlclient.Patch,
			_ ...ctrlclient.SubResourcePatchOption,
		) error {
			*calls++

			return nil
		},
	}
}

const (
	// testInstallerV1139 is the desired installer image ref for upgrade tests.
	testInstallerV1139 = "ghcr.io/siderolabs/installer:v1.13.9"
)

// newUpgradeByotMachine builds an adopted ByotMachine (Ready=true, node linked)
// with DesiredTalosVersion set (generation 1) for the post-adoption upgrade
// state-machine tests.
func newUpgradeByotMachine(desired string) *infrav1.ByotMachine {
	byotMachine := newAdoptedByotMachine(testHostPublicIP, "config-hash")
	byotMachine.Status.NodeUpdated = true

	if desired != "" {
		byotMachine.Spec.DesiredTalosVersion = &desired
	}

	byotMachine.Generation = 1

	return byotMachine
}

// upgradeReconciler builds a ByotMachineReconciler with the upgrade seams
// injected. The cluster talosconfig is loaded from the fake client
// (test-cluster-talosconfig secret). upgradeFn returns (bootID, error):
// bootID is the pre-reboot boot-id the real upgradeMachine captures; tests
// return a sentinel to drive the InFlight boot-id gate, or "" to exercise the
// reachability + version-change fallback. bootIDFn drives the InFlight
// completion-gate probe (defaults to a permission-denied fallback when nil).
func upgradeReconciler(
	t *testing.T,
	client ctrlclient.Client,
	versionProbeFn func(context.Context, Endpoints, []byte) (string, error),
	upgradeFn func(context.Context, Endpoints, []byte, string) (string, error),
	bootIDFn ...func(context.Context, Endpoints, []byte) (string, error),
) *ByotMachineReconciler {
	t.Helper()

	reconciler := NewByotMachineReconciler(client)
	reconciler.versionProbeAuthenticated = versionProbeFn
	reconciler.upgradeMachine = upgradeFn

	if len(bootIDFn) > 0 && bootIDFn[0] != nil {
		reconciler.bootIDAuthenticated = bootIDFn[0]
	} else {
		// Default: boot-id read permission-denied → InFlight uses the
		// reachability + version-change fallback (exercises the path a
		// credential without boot-id read permission takes).
		reconciler.bootIDAuthenticated = func(context.Context, Endpoints, []byte) (string, error) {
			return "", errBootIDUnauthorized
		}
	}

	return reconciler
}

// scriptedVersionProbe returns scripted tags (or errors) in order, one per
// call, failing the test if called more times than scripted.
func scriptedVersionProbe(t *testing.T, results ...any) func(context.Context, Endpoints, []byte) (string, error) {
	t.Helper()

	var calls int

	return func(context.Context, Endpoints, []byte) (string, error) {
		require.Less(t, calls, len(results), "versionProbe called more than scripted")

		value := results[calls]
		calls++

		switch typed := value.(type) {
		case string:
			return typed, nil
		case error:
			return "", typed
		default:
			t.Fatalf("unexpected scripted result type %T", value)

			return "", nil
		}
	}
}

// refreshByotMachine re-fetches the ByotMachine from the fake client.
func refreshByotMachine(t *testing.T, client ctrlclient.Client, byotMachine *infrav1.ByotMachine) *infrav1.ByotMachine {
	t.Helper()

	updated := &infrav1.ByotMachine{}
	require.NoError(t, client.Get(t.Context(), clusterKey(byotMachine), updated))

	return updated
}

// upgradePatchHelper builds a patch helper for the given ByotMachine.
func upgradePatchHelper(t *testing.T, client ctrlclient.Client, byotMachine *infrav1.ByotMachine) *patch.Helper {
	t.Helper()

	helper, err := patch.NewHelper(byotMachine, client)
	require.NoError(t, err)

	return helper
}

// upgradeTestClient builds a fake client seeded with an adopted ByotMachine,
// its owning Machine, the bootstrap secret, and the cluster talosconfig
// secret (so awaitClusterTalosConfig resolves).
func upgradeTestClient(t *testing.T, byotMachine *infrav1.ByotMachine) ctrlclient.Client {
	t.Helper()

	scheme := newTestScheme(t)
	require.NoError(t, clusterv1.AddToScheme(scheme))

	host := newClaimedByotHost(testHostPublicIP)
	machine := newOwningMachine("test-bootstrap")
	machine.Status.NodeRef = &corev1.ObjectReference{Name: "test-node"} // node already linked
	bootstrap := newBootstrapSecret("test-bootstrap", "default", []byte("config"))
	talosConfig := newTalosConfigSecret("test-cluster-talosconfig", "default", []byte("cluster-talosconfig"))

	return fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(byotMachine, host, machine, bootstrap, talosConfig).
		WithStatusSubresource(&infrav1.ByotMachine{}, &infrav1.ByotHost{}).
		Build()
}

func TestEnsureTalosVersionMismatchUpgradeAndComplete(t *testing.T) {
	t.Parallel()

	byotMachine := newUpgradeByotMachine(testInstallerV1139)
	client := upgradeTestClient(t, byotMachine)

	var upgrades int

	reconciler := upgradeReconciler(t, client,
		scriptedVersionProbe(t, "v1.13.8", "v1.13.9"),
		func(_ context.Context, _ Endpoints, _ []byte, image string) (string, error) {
			upgrades++

			assert.Equal(t, testInstallerV1139, image)

			return "", nil
		},
	)

	// 1. State "": probe reports the live (mismatching) tag → issue Upgrade,
	//    move to InFlight, requeue.
	machine := newOwningMachine("test-bootstrap")

	result, handled, err := reconciler.ensureTalosVersion(
		t.Context(), upgradePatchHelper(t, client, byotMachine), byotMachine, machine)
	require.NoError(t, err)
	assert.True(t, handled)
	assert.Equal(t, requeueAfterUpgrade, result.RequeueAfter)

	updated := refreshByotMachine(t, client, byotMachine)
	assert.Equal(t, infrav1.UpgradeStateInFlight, updated.Status.UpgradeState)
	assert.Equal(t, "v1.13.8", updated.Status.CurrentTalosVersion)
	assert.False(t, conditions.IsTrue(updated, TalosVersionReadyCondition))
	assert.Equal(t, "Upgrading", conditions.GetReason(updated, TalosVersionReadyCondition))
	assert.Equal(t, 1, upgrades)

	// 2. State InFlight: probe reports the desired tag → complete.
	result, handled, err = reconciler.ensureTalosVersion(
		t.Context(), upgradePatchHelper(t, client, updated), updated, machine)
	require.NoError(t, err)
	assert.False(t, handled)
	assert.Zero(t, result.RequeueAfter)

	updated = refreshByotMachine(t, client, byotMachine)
	assert.Empty(t, updated.Status.UpgradeState)
	assert.Equal(t, "v1.13.9", updated.Status.CurrentTalosVersion)
	assert.True(t, conditions.IsTrue(updated, TalosVersionReadyCondition))
	assert.Equal(t, "Upgraded", conditions.GetReason(updated, TalosVersionReadyCondition))
}

func TestEnsureTalosVersionSameRefAlreadyAppliedSkipsUpgrade(t *testing.T) {
	t.Parallel()

	// With the lifecycle Upgrade migration the version-match skip is gone
	// (custom installer tags break it). Dedup is ref+gen based: when
	// UpgradeAppliedImageRef == DesiredTalosVersion and the attempt
	// generation matches, the upgrade is already complete and skipped.
	byotMachine := newUpgradeByotMachine(testInstallerV1139)
	byotMachine.Status.UpgradeAppliedImageRef = testInstallerV1139
	byotMachine.Status.UpgradeAttemptGeneration = 1 // matches Generation (1)
	client := upgradeTestClient(t, byotMachine)

	var upgrades int

	reconciler := upgradeReconciler(t, client,
		func(context.Context, Endpoints, []byte) (string, error) {
			t.Fatal("version probe must not run on a deduped upgrade")

			return "", nil
		},
		func(context.Context, Endpoints, []byte, string) (string, error) {
			upgrades++

			return "", nil
		},
	)

	machine := newOwningMachine("test-bootstrap")

	result, handled, err := reconciler.ensureTalosVersion(
		t.Context(), upgradePatchHelper(t, client, byotMachine), byotMachine, machine)
	require.NoError(t, err)
	assert.False(t, handled)
	assert.Zero(t, result.RequeueAfter)

	updated := refreshByotMachine(t, client, byotMachine)
	assert.Empty(t, updated.Status.UpgradeState)
	assert.True(t, conditions.IsTrue(updated, TalosVersionReadyCondition))
	assert.Equal(t, "Upgraded", conditions.GetReason(updated, TalosVersionReadyCondition))
	assert.Zero(t, upgrades)
}

// driveUpgradeUntilStopped runs ensureTalosVersion repeatedly with a failing
// probe until it stops (no requeue), returning the final ByotMachine.
func driveUpgradeUntilStopped(
	t *testing.T,
	reconciler *ByotMachineReconciler,
	client ctrlclient.Client,
	byotMachine *infrav1.ByotMachine,
) *infrav1.ByotMachine {
	t.Helper()

	machine := newOwningMachine("test-bootstrap")
	current := byotMachine

	for {
		result, handled, err := reconciler.ensureTalosVersion(
			t.Context(), upgradePatchHelper(t, client, current), current, machine)
		require.NoError(t, err)
		assert.True(t, handled)

		current = refreshByotMachine(t, client, byotMachine)

		if result.RequeueAfter == 0 {
			return current
		}
	}
}

func TestEnsureTalosVersionProbeFailureStopsAtThreshold(t *testing.T) {
	t.Parallel()

	byotMachine := newUpgradeByotMachine(testInstallerV1139)
	client := upgradeTestClient(t, byotMachine)

	reconciler := upgradeReconciler(t, client,
		func(context.Context, Endpoints, []byte) (string, error) { return "", assert.AnError },
		func(context.Context, Endpoints, []byte, string) (string, error) {
			return "", nil
		},
	)

	updated := driveUpgradeUntilStopped(t, reconciler, client, byotMachine)

	assert.Equal(t, infrav1.UpgradeStateFailed, updated.Status.UpgradeState)
	assert.Equal(t, versionProbeThreshold, updated.Status.UpgradeProbeFailures)
	assert.False(t, conditions.IsTrue(updated, TalosVersionReadyCondition))
	assert.Equal(t, "VersionProbeFailed", conditions.GetReason(updated, TalosVersionReadyCondition))
}

func TestEnsureTalosVersionUpgradeFailureStopsAtThreshold(t *testing.T) {
	t.Parallel()

	byotMachine := newUpgradeByotMachine(testInstallerV1139)
	byotMachine.Status.UpgradeState = infrav1.UpgradeStateInFlight
	byotMachine.Status.UpgradeAttemptGeneration = 1
	client := upgradeTestClient(t, byotMachine)

	reconciler := upgradeReconciler(t, client,
		func(context.Context, Endpoints, []byte) (string, error) { return "", assert.AnError },
		func(context.Context, Endpoints, []byte, string) (string, error) {
			return "", nil
		},
	)
	reconciler.resetAdoptedHost = func(_ context.Context, _ *infrav1.ByotMachine) error { return nil }

	updated := driveUpgradeUntilStopped(t, reconciler, client, byotMachine)

	assert.Equal(t, infrav1.UpgradeStateFailed, updated.Status.UpgradeState)
	assert.Equal(t, upgradeThreshold, updated.Status.UpgradeProbeFailures)
	assert.Equal(t, "UpgradeFailed", conditions.GetReason(updated, TalosVersionReadyCondition))
	assert.False(t, updated.Status.Ready, "Ready cleared after reset on failure")
}

func TestEnsureTalosVersionUpgradeRPCErrorFailsAndResets(t *testing.T) {
	t.Parallel()

	// If the Upgrade RPC fails, the upgrade is finalized as Failed and the
	// host is reset to maintenance so the node (which joined at config-apply,
	// before the upgrade) does not linger in the cluster on the wrong Talos
	// version. Ready is cleared so a retrigger re-applies the config.
	byotMachine := newUpgradeByotMachine(testInstallerV1139)
	client := upgradeTestClient(t, byotMachine)

	var upgrades, resets int

	reconciler := upgradeReconciler(t, client,
		scriptedVersionProbe(t, "v1.13.8"),
		func(context.Context, Endpoints, []byte, string) (string, error) {
			upgrades++

			return "", assert.AnError
		},
	)
	reconciler.resetAdoptedHost = func(_ context.Context, _ *infrav1.ByotMachine) error {
		resets++

		return nil
	}

	machine := newOwningMachine("test-bootstrap")

	result, handled, err := reconciler.ensureTalosVersion(
		t.Context(), upgradePatchHelper(t, client, byotMachine), byotMachine, machine)
	require.NoError(t, err)
	assert.True(t, handled)
	assert.Zero(t, result.RequeueAfter) // finalized: stopped, no scheduled requeue

	updated := refreshByotMachine(t, client, byotMachine)
	assert.Equal(t, infrav1.UpgradeStateFailed, updated.Status.UpgradeState, "Failed on RPC error")
	assert.Equal(t, "UpgradeFailed", conditions.GetReason(updated, TalosVersionReadyCondition))
	assert.False(t, updated.Status.Ready, "Ready cleared so retrigger re-applies config")
	assert.Empty(t, updated.Status.LastAppliedConfigSHA, "config hash cleared to force re-apply")
	assert.Equal(t, 1, upgrades)
	assert.Equal(t, 1, resets, "host reset to evict the node")
}

func TestEnsureTalosVersionUpgradeRPCErrorResetFailureRetries(t *testing.T) {
	t.Parallel()

	// If the reset after a failed upgrade itself fails, finalizeUpgradeFailure
	// requeues to retry the reset; the Failed state is already persisted so the
	// upgrade is not re-issued meanwhile.
	byotMachine := newUpgradeByotMachine(testInstallerV1139)
	client := upgradeTestClient(t, byotMachine)

	reconciler := upgradeReconciler(t, client,
		scriptedVersionProbe(t, "v1.13.8"),
		func(context.Context, Endpoints, []byte, string) (string, error) {
			return "", assert.AnError
		},
	)
	reconciler.resetAdoptedHost = func(_ context.Context, _ *infrav1.ByotMachine) error {
		return assert.AnError
	}

	machine := newOwningMachine("test-bootstrap")

	result, handled, err := reconciler.ensureTalosVersion(
		t.Context(), upgradePatchHelper(t, client, byotMachine), byotMachine, machine)
	require.NoError(t, err)
	assert.True(t, handled)
	assert.Equal(t, requeueAfterResetIssued, result.RequeueAfter, "requeue to retry the reset")

	updated := refreshByotMachine(t, client, byotMachine)
	assert.Equal(t, infrav1.UpgradeStateFailed, updated.Status.UpgradeState)
	assert.True(t, updated.Status.Ready, "Ready not cleared until reset succeeds")
}

func TestEnsureTalosVersionOptOutSkipsUpgrade(t *testing.T) {
	t.Parallel()

	byotMachine := newUpgradeByotMachine("")
	client := upgradeTestClient(t, byotMachine)

	var probed int

	reconciler := upgradeReconciler(t, client,
		func(context.Context, Endpoints, []byte) (string, error) {
			probed++

			return "", nil
		},
		func(context.Context, Endpoints, []byte, string) (string, error) {
			return "", nil
		},
	)

	machine := newOwningMachine("test-bootstrap")

	result, handled, err := reconciler.ensureTalosVersion(
		t.Context(), upgradePatchHelper(t, client, byotMachine), byotMachine, machine)
	require.NoError(t, err)
	assert.False(t, handled)
	assert.Zero(t, result.RequeueAfter)
	assert.Zero(t, probed)
}

func TestEnsureTalosVersionSkipsWhenNotReady(t *testing.T) {
	t.Parallel()

	// Post-adoption only: a not-yet-adopted ByotMachine is a no-op even with
	// DesiredTalosVersion set (the cluster talosconfig is not usable yet).
	byotMachine := newUpgradeByotMachine(testInstallerV1139)
	byotMachine.Status.Ready = false
	byotMachine.Status.NodeUpdated = false
	client := upgradeTestClient(t, byotMachine)

	var probed int

	reconciler := upgradeReconciler(t, client,
		func(context.Context, Endpoints, []byte) (string, error) {
			probed++

			return "", nil
		},
		func(context.Context, Endpoints, []byte, string) (string, error) {
			return "", nil
		},
	)

	machine := newOwningMachine("test-bootstrap")

	result, handled, err := reconciler.ensureTalosVersion(
		t.Context(), upgradePatchHelper(t, client, byotMachine), byotMachine, machine)
	require.NoError(t, err)
	assert.False(t, handled)
	assert.Zero(t, result.RequeueAfter)
	assert.Zero(t, probed)
}

func TestEnsureTalosVersionRetriggerAfterFailure(t *testing.T) {
	t.Parallel()

	// A Failed upgrade whose generation is stale (operator edited
	// DesiredTalosVersion) is cleared and the state machine restarts. This
	// models the VersionProbeFailed path (resetOnFailure=false, so the host
	// keeps its config); an UpgradeFailed failure resets the host to
	// maintenance first, then a retrigger re-applies the config via the
	// adopt path (configUnchanged is false once Ready is cleared).
	byotMachine := newUpgradeByotMachine(testInstallerV1139)
	byotMachine.Status.UpgradeState = infrav1.UpgradeStateFailed
	byotMachine.Status.UpgradeAttemptGeneration = 1
	byotMachine.Generation = 2 // operator edited DesiredTalosVersion to retrigger
	client := upgradeTestClient(t, byotMachine)

	var (
		probed   int
		upgrades int
	)

	reconciler := upgradeReconciler(t, client,
		func(context.Context, Endpoints, []byte) (string, error) {
			probed++

			return "v1.13.8", nil
		},
		func(context.Context, Endpoints, []byte, string) (string, error) {
			upgrades++

			return "", nil
		},
	)

	machine := newOwningMachine("test-bootstrap")

	// Retrigger clears Failed → "" and restarts the state machine. The live
	// tag mismatches, so an Upgrade is issued and the machine moves to InFlight.
	result, handled, err := reconciler.ensureTalosVersion(
		t.Context(), upgradePatchHelper(t, client, byotMachine), byotMachine, machine)
	require.NoError(t, err)
	assert.True(t, handled)
	assert.Equal(t, requeueAfterUpgrade, result.RequeueAfter)

	updated := refreshByotMachine(t, client, byotMachine)
	assert.Equal(t, infrav1.UpgradeStateInFlight, updated.Status.UpgradeState)
	assert.Equal(t, int64(2), updated.Status.UpgradeAttemptGeneration)
	assert.Equal(t, 1, probed)
	assert.Equal(t, 1, upgrades)
}

func TestInstallerTagRemoved(t *testing.T) {
	t.Parallel()

	// installerTag was removed with the lifecycle Upgrade migration: the
	// completion gate is a boot-id change, not a version-match, so the tag
	// is no longer parsed from the installer ref. This test is a placeholder
	// documenting the removal; remove it if a future helper is reintroduced.
	_ = t
}

// TestEnsureTalosVersionBootIDGateComplete covers the primary InFlight
// completion path: a pre-reboot boot-id was captured at issue time, and the
// InFlight poll sees a changed live boot-id (host rebooted) → complete. This
// also exercises the bootIDFn variadic of upgradeReconciler.
func TestEnsureTalosVersionBootIDGateComplete(t *testing.T) {
	t.Parallel()

	byotMachine := newUpgradeByotMachine(testInstallerV1139)
	client := upgradeTestClient(t, byotMachine)

	const preReboot, postReboot = "boot-id-pre", "boot-id-post"

	reconciler := upgradeReconciler(t, client,
		scriptedVersionProbe(t, "v1.13.8", "v1.13.9"), // pre-upgrade probe + post-reboot refresh in the boot-id gate
		func(_ context.Context, _ Endpoints, _ []byte, _ string) (string, error) {
			return preReboot, nil // capture pre-reboot boot-id
		},
		func(context.Context, Endpoints, []byte) (string, error) {
			return postReboot, nil // live boot-id differs → complete
		},
	)

	machine := newOwningMachine("test-bootstrap")

	// 1. Issue: probe → upgrade → stash preReboot boot-id → InFlight.
	result, handled, err := reconciler.ensureTalosVersion(
		t.Context(), upgradePatchHelper(t, client, byotMachine), byotMachine, machine)
	require.NoError(t, err)
	assert.True(t, handled)
	assert.Equal(t, requeueAfterUpgrade, result.RequeueAfter)

	updated := refreshByotMachine(t, client, byotMachine)
	assert.Equal(t, infrav1.UpgradeStateInFlight, updated.Status.UpgradeState)
	assert.Equal(t, preReboot, updated.Status.UpgradePreRebootBootID)

	// 2. InFlight: live boot-id differs → complete.
	result, handled, err = reconciler.ensureTalosVersion(
		t.Context(), upgradePatchHelper(t, client, updated), updated, machine)
	require.NoError(t, err)
	assert.False(t, handled)
	assert.Zero(t, result.RequeueAfter)

	updated = refreshByotMachine(t, client, byotMachine)
	assert.Empty(t, updated.Status.UpgradeState)
	assert.Empty(t, updated.Status.UpgradePreRebootBootID, "boot-id cleared on completion")
	assert.Equal(t, testInstallerV1139, updated.Status.UpgradeAppliedImageRef)
	assert.Equal(t, "v1.13.9", updated.Status.CurrentTalosVersion,
		"boot-id gate refreshes CurrentTalosVersion on completion")
	assert.True(t, conditions.IsTrue(updated, TalosVersionReadyCondition))
}

// TestClusterControlPlaneReady verifies the worker-adoption gate's signal:
// the helper reports Ready only when the Cluster carries ControlPlaneReady
// True. A worker is held at WaitingForControlPlane until the control plane
// provider (TalosControlPlane) sets this condition, so the worker's apid can
// obtain certs from trustd on a live CP instead of wedging against an
// unreachable controlPlaneEndpoint.
func TestClusterControlPlaneReady(t *testing.T) {
	t.Parallel()

	scheme := newTestScheme(t)
	require.NoError(t, clusterv1.AddToScheme(scheme))

	applyCondition := func(status corev1.ConditionStatus) func(*clusterv1.Cluster) {
		return func(cluster *clusterv1.Cluster) {
			switch status {
			case corev1.ConditionTrue:
				conditions.MarkTrue(cluster, clusterv1.ControlPlaneReadyCondition)
			case corev1.ConditionFalse:
				conditions.MarkFalse(cluster, clusterv1.ControlPlaneReadyCondition,
					"Provisioning", clusterv1.ConditionSeverityWarning, "")
			case corev1.ConditionUnknown:
				// No condition set: the helper reads no ControlPlaneReady.
			}
		}
	}

	cases := []struct {
		name      string
		present   bool
		status    corev1.ConditionStatus
		wantReady bool
	}{
		{name: "absent", wantReady: false},
		{name: "unset", present: true, wantReady: false},
		{name: "false", present: true, status: corev1.ConditionFalse, wantReady: false},
		{name: "true", present: true, status: corev1.ConditionTrue, wantReady: true},
	}

	for _, scenario := range cases {
		t.Run(scenario.name, func(t *testing.T) {
			t.Parallel()

			var objs []ctrlclient.Object

			if scenario.present {
				cluster := &clusterv1.Cluster{
					ObjectMeta: metav1.ObjectMeta{Name: testClusterName, Namespace: testNamespace},
				}
				applyCondition(scenario.status)(cluster)
				objs = append(objs, cluster)
			}

			client := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
			reconciler := NewByotMachineReconciler(client)

			ready, err := reconciler.clusterControlPlaneReady(t.Context(), testClusterName, testNamespace)
			require.NoError(t, err)
			assert.Equal(t, scenario.wantReady, ready)
		})
	}
}

// gateCluster builds a Cluster whose ControlPlaneReady condition matches ready
// for the worker-adoption-gate integration tests.
func gateCluster(ready bool) *clusterv1.Cluster {
	cluster := &clusterv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Name: testClusterName, Namespace: testNamespace},
	}
	if ready {
		conditions.MarkTrue(cluster, clusterv1.ControlPlaneReadyCondition)
	} else {
		conditions.MarkFalse(cluster, clusterv1.ControlPlaneReadyCondition,
			"Provisioning", clusterv1.ConditionSeverityWarning, "")
	}

	return cluster
}

// gateReconciler builds a reconciler whose host answers maintenance mode so
// preflightJoin succeeds and the reconcile reaches the adoption gate. The
// real config apply remains, so a non-held machine fails fast at the apply
// (dialing 127.0.0.1, refused) instead of looping on the gate.
func gateReconciler(client ctrlclient.Client) *ByotMachineReconciler {
	r := NewByotMachineReconciler(client)
	r.probeMaintenance = func(context.Context, Endpoints) bool { return true }
	r.probeAuthenticated = func(context.Context, Endpoints, []byte) bool { return false }

	return r
}

// gateAdoptionFixture builds a not-yet-adopted ByotMachine (claimed host,
// owning Machine, bootstrap secret) ready to reach the adoption gate.
// controlPlane labels the owning Machine as a control-plane member.
func gateAdoptionFixture(controlPlane bool) (
	*infrav1.ByotMachine, *clusterv1.Machine, *infrav1.ByotHost, *corev1.Secret,
) {
	byotMachine := newByotMachine("127.0.0.1")
	byotMachine.Finalizers = []string{byotMachineFinalizer}
	byotMachine.OwnerReferences = []metav1.OwnerReference{
		{
			APIVersion: clusterv1.GroupVersion.String(),
			Kind:       "Machine",
			Name:       testMachineName,
			UID:        testMachineUID,
		},
	}

	machine := newOwningMachine("test-bootstrap")
	if controlPlane {
		machine.Labels[clusterv1.MachineControlPlaneLabel] = ""
	}

	host := newClaimedByotHost("127.0.0.1")
	secret := newBootstrapSecret("test-bootstrap", "default", []byte("machine-config"))

	return byotMachine, machine, host, secret
}

// gateTestClient builds a fake client seeded with the given objects for the
// worker-adoption-gate integration tests.
func gateTestClient(t *testing.T, objs ...ctrlclient.Object) ctrlclient.Client {
	t.Helper()

	scheme := newTestScheme(t)
	require.NoError(t, clusterv1.AddToScheme(scheme))

	return fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objs...).
		WithStatusSubresource(&infrav1.ByotMachine{}, &infrav1.ByotHost{}).
		Build()
}

// TestReconcileWorkerHeldUntilControlPlaneReady exercises awaitControlPlaneReady
// through the full reconcile path (not just the clusterControlPlaneReady
// helper): a worker whose host is in maintenance mode is held with
// MachineAdopted=False/WaitingForControlPlane and requeued while the cluster
// control plane is not Ready.
func TestReconcileWorkerHeldUntilControlPlaneReady(t *testing.T) {
	t.Parallel()

	byotMachine, machine, host, secret := gateAdoptionFixture(false)
	cluster := gateCluster(false)
	client := gateTestClient(t, byotMachine, host, machine, secret, cluster)

	result, err := gateReconciler(client).Reconcile(t.Context(), reconcile.Request{
		NamespacedName: clusterKey(byotMachine),
	})
	require.NoError(t, err)
	assert.Equal(t, requeueAfterBootstrap, result.RequeueAfter)

	updated := &infrav1.ByotMachine{}
	require.NoError(t, client.Get(t.Context(), clusterKey(byotMachine), updated))
	assert.False(t, updated.Status.Ready, "worker must not be adopted while CP not ready")

	cond := conditions.Get(updated, MachineAdoptedCondition)
	require.NotNil(t, cond)
	assert.Equal(t, corev1.ConditionFalse, cond.Status)
	assert.Equal(t, "WaitingForControlPlane", cond.Reason)
}

// TestReconcileWorkerProceedsPastGateOnceControlPlaneReady shows the gate
// opens once the control plane is Ready: the reconcile proceeds past the
// gate to the config apply, which dials the (refused) host and fails. An
// apply failure (not a WaitingForControlPlane requeue) proves the worker
// was not held.
func TestReconcileWorkerProceedsPastGateOnceControlPlaneReady(t *testing.T) {
	t.Parallel()

	byotMachine, machine, host, secret := gateAdoptionFixture(false)
	cluster := gateCluster(true)
	client := gateTestClient(t, byotMachine, host, machine, secret, cluster)

	_, err := gateReconciler(client).Reconcile(t.Context(), reconcile.Request{
		NamespacedName: clusterKey(byotMachine),
	})
	require.Error(t, err)

	updated := &infrav1.ByotMachine{}
	require.NoError(t, client.Get(t.Context(), clusterKey(byotMachine), updated))
	assert.False(t, updated.Status.Ready)

	cond := conditions.Get(updated, MachineAdoptedCondition)
	require.NotNil(t, cond)
	assert.Equal(t, corev1.ConditionFalse, cond.Status)
	assert.NotEqual(t, "WaitingForControlPlane", cond.Reason)
}

// TestReconcileControlPlaneMachineNotGated shows a control-plane machine is
// never held at the gate: even with the control plane not Ready it proceeds
// past the gate to the apply (which fails on the refused host), never
// setting WaitingForControlPlane.
func TestReconcileControlPlaneMachineNotGated(t *testing.T) {
	t.Parallel()

	byotMachine, machine, host, secret := gateAdoptionFixture(true)
	cluster := gateCluster(false) // CP not ready, but CP machines are not gated
	client := gateTestClient(t, byotMachine, host, machine, secret, cluster)

	_, err := gateReconciler(client).Reconcile(t.Context(), reconcile.Request{
		NamespacedName: clusterKey(byotMachine),
	})
	require.Error(t, err)

	updated := &infrav1.ByotMachine{}
	require.NoError(t, client.Get(t.Context(), clusterKey(byotMachine), updated))

	cond := conditions.Get(updated, MachineAdoptedCondition)
	if cond != nil {
		assert.NotEqual(t, "WaitingForControlPlane", cond.Reason)
	}
}

// TestSyncHostTalosVersionMirrorsAfterUpgrade covers issue PLA-6555: the
// ByotHost's recorded status.talosVersion must reflect the new live version
// after an in-place upgrade. The ByotHost controller only (re)discovers the
// version while the host is in maintenance; while Claimed probing is paused,
// so the ByotMachine reconciler mirrors currentTalosVersion onto the host
// when the upgrade completes.
func TestSyncHostTalosVersionMirrorsAfterUpgrade(t *testing.T) {
	t.Parallel()

	byotMachine := newUpgradeByotMachine(testInstallerV1139)
	client := upgradeTestClient(t, byotMachine)

	reconciler := upgradeReconciler(t, client,
		scriptedVersionProbe(t, "v1.13.8", "v1.13.9"),
		func(_ context.Context, _ Endpoints, _ []byte, _ string) (string, error) { return "", nil },
	)

	machine := newOwningMachine("test-bootstrap")

	// 1. Mismatch → issue Upgrade, InFlight.
	current := byotMachine
	_, handled, err := reconciler.ensureTalosVersion(
		t.Context(), upgradePatchHelper(t, client, current), current, machine)
	require.NoError(t, err)
	assert.True(t, handled)

	current = refreshByotMachine(t, client, byotMachine)
	assert.Equal(t, infrav1.UpgradeStateInFlight, current.Status.UpgradeState)

	// Host still on the pre-upgrade (discovered) version: not mirrored yet.
	host := &infrav1.ByotHost{}
	require.NoError(t, client.Get(t.Context(), ctrlclient.ObjectKey{Name: testHostName, Namespace: testNamespace}, host))
	assert.Empty(t, host.Status.TalosVersion)

	// 2. InFlight → desired tag → complete → mirror onto ByotHost.
	_, handled, err = reconciler.ensureTalosVersion(
		t.Context(), upgradePatchHelper(t, client, current), current, machine)
	require.NoError(t, err)
	assert.False(t, handled)

	host = &infrav1.ByotHost{}
	require.NoError(t, client.Get(t.Context(), ctrlclient.ObjectKey{Name: testHostName, Namespace: testNamespace}, host))
	assert.Equal(t, "v1.13.9", host.Status.TalosVersion,
		"ByotHost.talosVersion must mirror the upgraded live version")
}

// TestReconcileAdoptedUpgradesBeforeLinking covers the non-disruptive rollout
// order (issue PLA-6555): a freshly-adopted host upgrades (reboots) BEFORE the
// workload Node is linked, so the MachineDeployment does not roll the old
// node away until the new host is on the desired version. While the upgrade
// is in flight the Node providerID is not set and status.nodeUpdated stays
// false; only once the upgrade completes does linkNode run.
func TestReconcileAdoptedUpgradesBeforeLinking(t *testing.T) {
	t.Parallel()

	byotMachine := newUpgradeByotMachine(testInstallerV1139)
	byotMachine.Status.NodeUpdated = false // not yet linked
	client := upgradeTestClient(t, byotMachine)

	node := newWorkloadNode(testMachineName, "") // kubelet registered, no providerID
	workload := workloadClientBuilder(t).WithObjects(node).Build()

	var upgrades int

	reconciler := upgradeReconciler(t, client,
		scriptedVersionProbe(t, "v1.13.8", "v1.13.9"),
		func(_ context.Context, _ Endpoints, _ []byte, image string) (string, error) {
			upgrades++

			assert.Equal(t, testInstallerV1139, image)

			return "", nil
		},
	)
	reconciler.getWorkloadClient = func(context.Context, types.NamespacedName) (ctrlclient.Client, error) {
		return workload, nil
	}

	machine := newOwningMachine("test-bootstrap")

	// 1. Upgrade in flight: host on old version → issue Upgrade, do NOT link.
	result, err := reconciler.reconcileAdopted(
		t.Context(), upgradePatchHelper(t, client, byotMachine), byotMachine, machine)
	require.NoError(t, err)
	assert.True(t, result.RequeueAfter > 0 || result.Requeue)

	updated := refreshByotMachine(t, client, byotMachine)
	assert.Equal(t, infrav1.UpgradeStateInFlight, updated.Status.UpgradeState)
	assert.False(t, updated.Status.NodeUpdated, "node must not be linked while upgrade in flight")
	assert.Equal(t, 1, upgrades)

	patched := &corev1.Node{}
	require.NoError(t, workload.Get(t.Context(), ctrlclient.ObjectKey{Name: testMachineName}, patched))
	assert.Empty(t, patched.Spec.ProviderID, "workload Node providerID must not be set before upgrade completes")

	// 2. Upgrade completes → linkNode runs → Node providerID patched.
	result, err = reconciler.reconcileAdopted(
		t.Context(), upgradePatchHelper(t, client, updated), updated, machine)
	require.NoError(t, err)
	assert.False(t, result.Requeue)

	updated = refreshByotMachine(t, client, byotMachine)
	assert.Empty(t, updated.Status.UpgradeState)
	assert.True(t, conditions.IsTrue(updated, TalosVersionReadyCondition))
	assert.True(t, updated.Status.NodeUpdated, "node linked after upgrade completes")

	patched = &corev1.Node{}
	require.NoError(t, workload.Get(t.Context(), ctrlclient.ObjectKey{Name: testMachineName}, patched))
	assert.Equal(t, infrav1.ProviderIDPrefix+testHostPublicIP, patched.Spec.ProviderID)
}

func TestMarkAdoptedSetsExternalAndInternalIP(t *testing.T) {
	t.Parallel()

	machine := newByotMachine(testHostPublicIP)
	machine.Status.ResolvedInternalIP = "172.16.16.2"

	markAdopted(machine, "abc123")

	require.Len(t, machine.Status.Addresses, 2)
	assert.Equal(t, clusterv1.MachineExternalIP, machine.Status.Addresses[0].Type)
	assert.Equal(t, testHostPublicIP, machine.Status.Addresses[0].Address)
	assert.Equal(t, clusterv1.MachineInternalIP, machine.Status.Addresses[1].Type)
	assert.Equal(t, "172.16.16.2", machine.Status.Addresses[1].Address)
}

func TestMarkAdoptedOmitsInternalIPWhenEmpty(t *testing.T) {
	t.Parallel()

	machine := newByotMachine(testHostPublicIP)

	markAdopted(machine, "abc123")

	require.Len(t, machine.Status.Addresses, 1)
	assert.Equal(t, clusterv1.MachineExternalIP, machine.Status.Addresses[0].Type)
	assert.Equal(t, testHostPublicIP, machine.Status.Addresses[0].Address)
}

func TestByotMachineReconcileCustomRequeueAfterBootstrapFlowsThrough(t *testing.T) {
	t.Parallel()

	scheme := newTestScheme(t)
	require.NoError(t, clusterv1.AddToScheme(scheme))

	byotMachine := newByotMachine("203.0.113.10")

	client := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(byotMachine).
		WithStatusSubresource(byotMachine).
		Build()

	reconciler := NewByotMachineReconciler(client)
	custom := 42 * time.Second
	reconciler.RequeueAfterBootstrap = custom

	// No Machine owner yet: the reconciler adds the finalizer and requeues.
	result, err := reconciler.Reconcile(t.Context(), reconcile.Request{
		NamespacedName: clusterKey(byotMachine),
	})
	require.NoError(t, err)
	assert.Equal(t, custom, result.RequeueAfter)
}

func TestEnsureTalosVersionCustomVersionProbeThresholdStopsEarly(t *testing.T) {
	t.Parallel()

	byotMachine := newUpgradeByotMachine(testInstallerV1139)
	client := upgradeTestClient(t, byotMachine)

	reconciler := upgradeReconciler(t, client,
		func(context.Context, Endpoints, []byte) (string, error) { return "", assert.AnError },
		func(context.Context, Endpoints, []byte, string) (string, error) {
			return "", nil
		},
	)
	reconciler.VersionProbeThreshold = 2

	updated := driveUpgradeUntilStopped(t, reconciler, client, byotMachine)

	assert.Equal(t, infrav1.UpgradeStateFailed, updated.Status.UpgradeState)
	assert.Equal(t, int32(2), updated.Status.UpgradeProbeFailures)
	assert.Equal(t, "VersionProbeFailed", conditions.GetReason(updated, TalosVersionReadyCondition))
}

func TestEnsureTalosVersionCustomUpgradeThresholdStopsEarly(t *testing.T) {
	t.Parallel()

	byotMachine := newUpgradeByotMachine(testInstallerV1139)
	byotMachine.Status.UpgradeState = infrav1.UpgradeStateInFlight

	client := upgradeTestClient(t, byotMachine)

	reconciler := upgradeReconciler(t, client,
		func(context.Context, Endpoints, []byte) (string, error) { return "", assert.AnError },
		func(context.Context, Endpoints, []byte, string) (string, error) {
			return "", nil
		},
	)
	reconciler.UpgradeThreshold = 3
	reconciler.resetAdoptedHost = func(_ context.Context, _ *infrav1.ByotMachine) error { return nil }

	updated := driveUpgradeUntilStopped(t, reconciler, client, byotMachine)

	assert.Equal(t, infrav1.UpgradeStateFailed, updated.Status.UpgradeState)
	assert.Equal(t, int32(3), updated.Status.UpgradeProbeFailures)
	assert.Equal(t, "UpgradeFailed", conditions.GetReason(updated, TalosVersionReadyCondition))
}

func TestEnsureTalosVersionCustomRequeueAfterUpgradeFlowsThrough(t *testing.T) {
	t.Parallel()

	byotMachine := newUpgradeByotMachine(testInstallerV1139)
	client := upgradeTestClient(t, byotMachine)

	reconciler := upgradeReconciler(t, client,
		scriptedVersionProbe(t, "v1.13.8"),
		func(_ context.Context, _ Endpoints, _ []byte, _ string) (string, error) {
			return "", nil
		},
	)
	custom := 42 * time.Second
	reconciler.RequeueAfterUpgrade = custom

	machine := newOwningMachine("test-bootstrap")

	result, handled, err := reconciler.ensureTalosVersion(
		t.Context(), upgradePatchHelper(t, client, byotMachine), byotMachine, machine)
	require.NoError(t, err)
	assert.True(t, handled)
	assert.Equal(t, custom, result.RequeueAfter)
}

func TestByotMachineSetOptionsAppliesNonZeroOnly(t *testing.T) {
	t.Parallel()

	reconciler := &ByotMachineReconciler{}
	reconciler.SetOptions(ByotMachineOptions{
		RequeueAfterBootstrap:   42 * time.Second,
		RequeueAfterResetIssued: 0, // zero: kept as default
		RequeueAfterNodeLink:    7 * time.Second,
		RequeueAfterUpgrade:     99 * time.Second,
		VersionProbeThreshold:   0, // zero: kept as default
		UpgradeThreshold:        3,
	})

	assert.Equal(t, 42*time.Second, reconciler.RequeueAfterBootstrap)
	assert.Zero(t, reconciler.RequeueAfterResetIssued)
	assert.Equal(t, 7*time.Second, reconciler.RequeueAfterNodeLink)
	assert.Equal(t, 99*time.Second, reconciler.RequeueAfterUpgrade)
	assert.Zero(t, reconciler.VersionProbeThreshold)
	assert.Equal(t, int32(3), reconciler.UpgradeThreshold)

	// Accessors return defaults for zero-valued fields.
	assert.Equal(t, requeueAfterResetIssued, reconciler.requeueAfterResetIssued())
	assert.Equal(t, versionProbeThreshold, reconciler.versionProbeThreshold())
}

func TestByotMachineReconcileCustomRequeueAfterResetIssuedFlowsThrough(t *testing.T) {
	t.Parallel()

	scheme := newTestScheme(t)
	require.NoError(t, clusterv1.AddToScheme(scheme))

	byotMachine := newAdoptedByotMachine("127.0.0.1", "config-hash")
	host := newClaimedByotHost("127.0.0.1")
	byotMachine.Finalizers = []string{byotMachineFinalizer}

	client := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(byotMachine, host).
		WithStatusSubresource(byotMachine, host).
		Build()

	reconciler := NewByotMachineReconciler(client)
	custom := 42 * time.Second
	reconciler.RequeueAfterResetIssued = custom

	require.NoError(t, client.Delete(t.Context(), byotMachine))

	result, err := reconciler.Reconcile(t.Context(), reconcile.Request{
		NamespacedName: clusterKey(byotMachine),
	})
	require.NoError(t, err)
	assert.Equal(t, custom, result.RequeueAfter)
}

func TestEnsureNodeLinkedCustomRequeueAfterNodeLinkFlowsThrough(t *testing.T) {
	t.Parallel()

	scheme := newTestScheme(t)
	require.NoError(t, clusterv1.AddToScheme(scheme))

	byotMachine := newAdoptedByotMachine("203.0.113.10", "hash")
	machine := newOwningMachine("test-bootstrap") // no NodeRef

	client := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(byotMachine, machine).
		WithStatusSubresource(&infrav1.ByotMachine{}).
		Build()

	reconciler := NewByotMachineReconciler(client)
	custom := 42 * time.Second
	reconciler.RequeueAfterNodeLink = custom

	patchHelper, err := patch.NewHelper(byotMachine, client)
	require.NoError(t, err)

	result, err := reconciler.ensureNodeLinked(t.Context(), patchHelper, byotMachine, machine)
	require.NoError(t, err)
	assert.Equal(t, custom, result.RequeueAfter)
}

// --- ByoHost label propagation tests ---

// newClaimedByotHostWithLabels builds a claimed ByotHost with the given labels.
func newClaimedByotHostWithLabels(labels map[string]string) *infrav1.ByotHost {
	host := newClaimedByotHost(testHostPublicIP)
	host.Labels = labels

	return host
}

// newLabelSyncReconciler builds a reconciler wired with a workload client and
// a management client holding the given objects (byotMachine, byoHost).
func newLabelSyncReconciler(
	t *testing.T,
	byotMachine *infrav1.ByotMachine,
	machine *clusterv1.Machine,
	objs ...ctrlclient.Object,
) (*ByotMachineReconciler, ctrlclient.Client) {
	t.Helper()

	scheme := newTestScheme(t)
	require.NoError(t, clusterv1.AddToScheme(scheme))

	mgmtObjs := make([]ctrlclient.Object, 0, 2+len(objs))
	mgmtObjs = append(mgmtObjs, byotMachine, machine)
	mgmtObjs = append(mgmtObjs, objs...)

	mgmtClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(mgmtObjs...).
		WithStatusSubresource(&infrav1.ByotMachine{}).
		Build()

	workload := workloadClientBuilder(t).WithObjects(newWorkloadNode(testMachineName, "")).Build()

	reconciler := NewByotMachineReconciler(mgmtClient)
	reconciler.getWorkloadClient = func(context.Context, types.NamespacedName) (ctrlclient.Client, error) {
		return workload, nil
	}

	return reconciler, workload
}

func TestPatchWorkloadNodeLabelsAddsByoHostLabels(t *testing.T) {
	t.Parallel()

	byotMachine := newAdoptedByotMachine(testHostPublicIP, "hash")
	machine := newOwningMachine("test-bootstrap")
	host := newClaimedByotHostWithLabels(map[string]string{
		"byot.io/gpu-model": "A100",
		"site":              "copenhagen",
	})

	reconciler, workload := newLabelSyncReconciler(t, byotMachine, machine, host)

	result, err := reconciler.syncNodeLabels(t.Context(), byotMachine, machine)
	require.NoError(t, err)
	assert.Zero(t, result.RequeueAfter)

	patched := &corev1.Node{}
	require.NoError(t, workload.Get(t.Context(), ctrlclient.ObjectKey{Name: testMachineName}, patched))
	assert.Equal(t, "A100", patched.Labels["byot.io/gpu-model"])
	assert.Equal(t, "copenhagen", patched.Labels["site"])
}

func TestPatchWorkloadNodeLabelsPreservesExistingNodeLabels(t *testing.T) {
	t.Parallel()

	byotMachine := newAdoptedByotMachine(testHostPublicIP, "hash")
	machine := newOwningMachine("test-bootstrap")
	host := newClaimedByotHostWithLabels(map[string]string{"byot.io/cpu-arch": "arm64"})

	scheme := newTestScheme(t)
	require.NoError(t, clusterv1.AddToScheme(scheme))

	mgmtClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(byotMachine, machine, host).
		WithStatusSubresource(&infrav1.ByotMachine{}).
		Build()

	node := newWorkloadNode(testMachineName, "")
	node.Labels = map[string]string{"node-role.kubernetes.io/worker": "", "custom.io/foo": "bar"}
	workload := workloadClientBuilder(t).WithObjects(node).Build()

	reconciler := NewByotMachineReconciler(mgmtClient)
	reconciler.getWorkloadClient = func(context.Context, types.NamespacedName) (ctrlclient.Client, error) {
		return workload, nil
	}

	result, err := reconciler.syncNodeLabels(t.Context(), byotMachine, machine)
	require.NoError(t, err)
	assert.Zero(t, result.RequeueAfter)

	patched := &corev1.Node{}
	require.NoError(t, workload.Get(t.Context(), ctrlclient.ObjectKey{Name: testMachineName}, patched))
	assert.Equal(t, "arm64", patched.Labels["byot.io/cpu-arch"])
	assert.Contains(t, patched.Labels, "node-role.kubernetes.io/worker")
	assert.Equal(t, "bar", patched.Labels["custom.io/foo"])
}

func TestPatchWorkloadNodeLabelsOverwritesOnCollision(t *testing.T) {
	t.Parallel()

	byotMachine := newAdoptedByotMachine(testHostPublicIP, "hash")
	machine := newOwningMachine("test-bootstrap")
	host := newClaimedByotHostWithLabels(map[string]string{"site": "copenhagen"})

	scheme := newTestScheme(t)
	require.NoError(t, clusterv1.AddToScheme(scheme))

	mgmtClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(byotMachine, machine, host).
		WithStatusSubresource(&infrav1.ByotMachine{}).
		Build()

	node := newWorkloadNode(testMachineName, "")
	node.Labels = map[string]string{"site": "aarhus"}
	workload := workloadClientBuilder(t).WithObjects(node).Build()

	reconciler := NewByotMachineReconciler(mgmtClient)
	reconciler.getWorkloadClient = func(context.Context, types.NamespacedName) (ctrlclient.Client, error) {
		return workload, nil
	}

	result, err := reconciler.syncNodeLabels(t.Context(), byotMachine, machine)
	require.NoError(t, err)
	assert.Zero(t, result.RequeueAfter)

	patched := &corev1.Node{}
	require.NoError(t, workload.Get(t.Context(), ctrlclient.ObjectKey{Name: testMachineName}, patched))
	assert.Equal(t, "copenhagen", patched.Labels["site"])
}

func TestPatchWorkloadNodeLabelsStripsReservedPrefixes(t *testing.T) {
	t.Parallel()

	byotMachine := newAdoptedByotMachine(testHostPublicIP, "hash")
	machine := newOwningMachine("test-bootstrap")
	host := newClaimedByotHostWithLabels(map[string]string{
		"byot.io/gpu-model":           "A100",
		"kubernetes.io/hostname":      "node-1",
		"k8s.io/role":                 "worker",
		"cluster.x-k8s.io/cluster-name": "test-cluster",
	})

	reconciler, workload := newLabelSyncReconciler(t, byotMachine, machine, host)

	result, err := reconciler.syncNodeLabels(t.Context(), byotMachine, machine)
	require.NoError(t, err)
	assert.Zero(t, result.RequeueAfter)

	patched := &corev1.Node{}
	require.NoError(t, workload.Get(t.Context(), ctrlclient.ObjectKey{Name: testMachineName}, patched))
	assert.Equal(t, "A100", patched.Labels["byot.io/gpu-model"])
	assert.NotContains(t, patched.Labels, "kubernetes.io/hostname")
	assert.NotContains(t, patched.Labels, "k8s.io/role")
	assert.NotContains(t, patched.Labels, "cluster.x-k8s.io/cluster-name")
}

func TestPatchWorkloadNodeLabelsSkipsInvalidKeepsValid(t *testing.T) {
	t.Parallel()

	byotMachine := newAdoptedByotMachine(testHostPublicIP, "hash")
	machine := newOwningMachine("test-bootstrap")
	host := newClaimedByotHostWithLabels(map[string]string{
		"byot.io/gpu-model": "A100",
		"UPPER/Invalid Key": "bad",
		"valid.io/key":      strings.Repeat("a", 63),
	})

	reconciler, workload := newLabelSyncReconciler(t, byotMachine, machine, host)

	result, err := reconciler.syncNodeLabels(t.Context(), byotMachine, machine)
	require.NoError(t, err)
	assert.Zero(t, result.RequeueAfter)

	patched := &corev1.Node{}
	require.NoError(t, workload.Get(t.Context(), ctrlclient.ObjectKey{Name: testMachineName}, patched))
	assert.Equal(t, "A100", patched.Labels["byot.io/gpu-model"])
	assert.Equal(t, strings.Repeat("a", 63), patched.Labels["valid.io/key"])
	assert.NotContains(t, patched.Labels, "UPPER/Invalid Key")
}

func TestPatchWorkloadNodeLabelsNoPatchWhenAllFilteredOut(t *testing.T) {
	t.Parallel()

	byotMachine := newAdoptedByotMachine(testHostPublicIP, "hash")
	machine := newOwningMachine("test-bootstrap")
	host := newClaimedByotHostWithLabels(map[string]string{
		"kubernetes.io/hostname": "node-1",
		"k8s.io/role":            "worker",
	})

	patched := false
	scheme := newTestScheme(t)
	require.NoError(t, clusterv1.AddToScheme(scheme))

	mgmtClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(byotMachine, machine, host).
		WithStatusSubresource(&infrav1.ByotMachine{}).
		Build()

	workload := workloadClientBuilder(t).
		WithObjects(newWorkloadNode(testMachineName, "")).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(
				context.Context,
				ctrlclient.WithWatch,
				ctrlclient.Object,
				ctrlclient.Patch,
				...ctrlclient.PatchOption,
			) error {
				patched = true

				return nil
			},
		}).Build()

	reconciler := NewByotMachineReconciler(mgmtClient)
	reconciler.getWorkloadClient = func(context.Context, types.NamespacedName) (ctrlclient.Client, error) {
		return workload, nil
	}

	result, err := reconciler.syncNodeLabels(t.Context(), byotMachine, machine)
	require.NoError(t, err)
	assert.Zero(t, result.RequeueAfter)
	assert.False(t, patched)
}

func TestPatchWorkloadNodeLabelsNoPatchWhenAlreadyMatching(t *testing.T) {
	t.Parallel()

	byotMachine := newAdoptedByotMachine(testHostPublicIP, "hash")
	machine := newOwningMachine("test-bootstrap")
	host := newClaimedByotHostWithLabels(map[string]string{"byot.io/gpu-model": "A100"})

	scheme := newTestScheme(t)
	require.NoError(t, clusterv1.AddToScheme(scheme))

	mgmtClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(byotMachine, machine, host).
		WithStatusSubresource(&infrav1.ByotMachine{}).
		Build()

	node := newWorkloadNode(testMachineName, "")
	node.Labels = map[string]string{"byot.io/gpu-model": "A100"}

	patched := false
	workload := workloadClientBuilder(t).
		WithObjects(node).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(
				context.Context,
				ctrlclient.WithWatch,
				ctrlclient.Object,
				ctrlclient.Patch,
				...ctrlclient.PatchOption,
			) error {
				patched = true

				return nil
			},
		}).Build()

	reconciler := NewByotMachineReconciler(mgmtClient)
	reconciler.getWorkloadClient = func(context.Context, types.NamespacedName) (ctrlclient.Client, error) {
		return workload, nil
	}

	result, err := reconciler.syncNodeLabels(t.Context(), byotMachine, machine)
	require.NoError(t, err)
	assert.Zero(t, result.RequeueAfter)
	assert.False(t, patched)
}

func TestSyncNodeLabelsFallsBackToIPDirectOnClusterNotConnected(t *testing.T) {
	t.Parallel()

	byotMachine := newAdoptedByotMachine(testHostPublicIP, "hash")
	machine := newOwningMachine("test-bootstrap")
	host := newClaimedByotHostWithLabels(map[string]string{"site": "copenhagen"})

	scheme := newTestScheme(t)
	require.NoError(t, clusterv1.AddToScheme(scheme))

	mgmtClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(byotMachine, machine, host).
		WithStatusSubresource(&infrav1.ByotMachine{}).
		Build()

	workload := workloadClientBuilder(t).WithObjects(newWorkloadNode(testMachineName, "")).Build()

	reconciler := NewByotMachineReconciler(mgmtClient)
	reconciler.getWorkloadClient = func(context.Context, types.NamespacedName) (ctrlclient.Client, error) {
		return nil, clustercache.ErrClusterNotConnected
	}
	reconciler.ipDirectClient = func(
		context.Context, types.NamespacedName, *infrav1.ByotMachine,
	) (ctrlclient.Client, error) {
		return workload, nil
	}

	result, err := reconciler.syncNodeLabels(t.Context(), byotMachine, machine)
	require.NoError(t, err)
	assert.Zero(t, result.RequeueAfter)

	patched := &corev1.Node{}
	require.NoError(t, workload.Get(t.Context(), ctrlclient.ObjectKey{Name: testMachineName}, patched))
	assert.Equal(t, "copenhagen", patched.Labels["site"])
}

func TestSyncNodeLabelsRequeuesWhenNodeNotFound(t *testing.T) {
	t.Parallel()

	byotMachine := newAdoptedByotMachine(testHostPublicIP, "hash")
	machine := newOwningMachine("test-bootstrap")
	host := newClaimedByotHostWithLabels(map[string]string{"site": "copenhagen"})

	scheme := newTestScheme(t)
	require.NoError(t, clusterv1.AddToScheme(scheme))

	mgmtClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(byotMachine, machine, host).
		WithStatusSubresource(&infrav1.ByotMachine{}).
		Build()

	workload := workloadClientBuilder(t).Build() // no Node

	reconciler := NewByotMachineReconciler(mgmtClient)
	reconciler.getWorkloadClient = func(context.Context, types.NamespacedName) (ctrlclient.Client, error) {
		return workload, nil
	}

	result, err := reconciler.syncNodeLabels(t.Context(), byotMachine, machine)
	require.NoError(t, err)
	assert.Equal(t, requeueAfterNodeLink, result.RequeueAfter)
}

func TestSyncNodeLabelsSkipsWhenNoClusterCache(t *testing.T) {
	t.Parallel()

	byotMachine := newAdoptedByotMachine(testHostPublicIP, "hash")
	machine := newOwningMachine("test-bootstrap")
	host := newClaimedByotHostWithLabels(map[string]string{"site": "copenhagen"})

	scheme := newTestScheme(t)
	require.NoError(t, clusterv1.AddToScheme(scheme))

	mgmtClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(byotMachine, machine, host).
		WithStatusSubresource(&infrav1.ByotMachine{}).
		Build()

	reconciler := NewByotMachineReconciler(mgmtClient) // getWorkloadClient nil

	patched := false
	workload := workloadClientBuilder(t).
		WithObjects(newWorkloadNode(testMachineName, "")).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(
				context.Context,
				ctrlclient.WithWatch,
				ctrlclient.Object,
				ctrlclient.Patch,
				...ctrlclient.PatchOption,
			) error {
				patched = true

				return nil
			},
		}).Build()
	_ = workload

	result, err := reconciler.syncNodeLabels(t.Context(), byotMachine, machine)
	require.NoError(t, err)
	assert.Zero(t, result.RequeueAfter)
	assert.False(t, patched)
}

func TestSyncNodeLabelsSkipsWhenByoHostNotFound(t *testing.T) {
	t.Parallel()

	byotMachine := newAdoptedByotMachine(testHostPublicIP, "hash")
	machine := newOwningMachine("test-bootstrap")

	scheme := newTestScheme(t)
	require.NoError(t, clusterv1.AddToScheme(scheme))

	mgmtClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(byotMachine, machine).
		WithStatusSubresource(&infrav1.ByotMachine{}).
		Build()

	patched := false
	workload := workloadClientBuilder(t).
		WithObjects(newWorkloadNode(testMachineName, "")).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(
				context.Context,
				ctrlclient.WithWatch,
				ctrlclient.Object,
				ctrlclient.Patch,
				...ctrlclient.PatchOption,
			) error {
				patched = true

				return nil
			},
		}).Build()

	reconciler := NewByotMachineReconciler(mgmtClient)
	reconciler.getWorkloadClient = func(context.Context, types.NamespacedName) (ctrlclient.Client, error) {
		return workload, nil
	}

	result, err := reconciler.syncNodeLabels(t.Context(), byotMachine, machine)
	require.NoError(t, err)
	assert.Zero(t, result.RequeueAfter)
	assert.False(t, patched)
}

func TestSyncNodeLabelsRequeuesOnByoHostGetError(t *testing.T) {
	t.Parallel()

	byotMachine := newAdoptedByotMachine(testHostPublicIP, "hash")
	machine := newOwningMachine("test-bootstrap")

	scheme := newTestScheme(t)
	require.NoError(t, clusterv1.AddToScheme(scheme))

	mgmtClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(byotMachine, machine).
		WithStatusSubresource(&infrav1.ByotMachine{}).
		WithInterceptorFuncs(getInterceptor(errTestByoHostGet)).
		Build()

	workload := workloadClientBuilder(t).WithObjects(newWorkloadNode(testMachineName, "")).Build()

	reconciler := NewByotMachineReconciler(mgmtClient)
	reconciler.getWorkloadClient = func(context.Context, types.NamespacedName) (ctrlclient.Client, error) {
		return workload, nil
	}

	_, err := reconciler.syncNodeLabels(t.Context(), byotMachine, machine)
	require.ErrorIs(t, err, errTestByoHostGet)
}

// --- Watch predicate tests ---

// makeByoHostForPredicate builds a ByoHost for the label-change predicate tests.
func makeByoHostForPredicate(labels map[string]string, claimed bool) *infrav1.ByotHost {
	host := &infrav1.ByotHost{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testHostName,
			Namespace: testNamespace,
			Labels:    labels,
		},
	}
	if claimed {
		host.Status.ClaimRef = &infrav1.HostClaimRef{
			Kind: "ByotMachine", Name: testMachineName,
			Namespace: testNamespace, UID: testMachineUID,
		}
	}

	return host
}

func TestByoHostLabelChangeFilterFiresOnLabelChangeOfClaimedHost(t *testing.T) {
	t.Parallel()

	oldHost := makeByoHostForPredicate(map[string]string{"site": "copenhagen"}, true)
	newHost := makeByoHostForPredicate(map[string]string{"site": "aarhus"}, true)
	assert.True(t, byoHostLabelChangeFilter{}.Update(event.UpdateEvent{
		ObjectOld: oldHost, ObjectNew: newHost,
	}))
}

func TestByoHostLabelChangeFilterDropsPhaseOnlyChange(t *testing.T) {
	t.Parallel()

	oldHost := makeByoHostForPredicate(map[string]string{"site": "copenhagen"}, true)
	oldHost.Status.Phase = infrav1.HostPhaseClaimed
	newHost := makeByoHostForPredicate(map[string]string{"site": "copenhagen"}, true)
	newHost.Status.Phase = infrav1.HostPhaseReleasing
	assert.False(t, byoHostLabelChangeFilter{}.Update(event.UpdateEvent{
		ObjectOld: oldHost, ObjectNew: newHost,
	}))
}

func TestByoHostLabelChangeFilterDropsProbeUpdate(t *testing.T) {
	t.Parallel()

	oldHost := makeByoHostForPredicate(map[string]string{"site": "copenhagen"}, true)
	oldHost.Status.ProbeFailureCount = 0
	newHost := makeByoHostForPredicate(map[string]string{"site": "copenhagen"}, true)
	newHost.Status.ProbeFailureCount = 3
	assert.False(t, byoHostLabelChangeFilter{}.Update(event.UpdateEvent{
		ObjectOld: oldHost, ObjectNew: newHost,
	}))
}

func TestByoHostLabelChangeFilterDropsUnclaimedHostLabelChange(t *testing.T) {
	t.Parallel()

	oldHost := makeByoHostForPredicate(map[string]string{"site": "copenhagen"}, false)
	newHost := makeByoHostForPredicate(map[string]string{"site": "aarhus"}, false)
	assert.False(t, byoHostLabelChangeFilter{}.Update(event.UpdateEvent{
		ObjectOld: oldHost, ObjectNew: newHost,
	}))
}

func TestByoHostLabelChangeFilterKeepsWhenOldIsNil(t *testing.T) {
	t.Parallel()

	newHost := makeByoHostForPredicate(map[string]string{"site": "copenhagen"}, true)
	assert.True(t, byoHostLabelChangeFilter{}.Update(event.UpdateEvent{
		ObjectNew: newHost,
	}))
}

func TestByoHostLabelChangeFilterCreateDeleteGeneric(t *testing.T) {
	t.Parallel()

	filter := byoHostLabelChangeFilter{}
	assert.True(t, filter.Create(event.CreateEvent{}))
	assert.True(t, filter.Delete(event.DeleteEvent{}))
	assert.True(t, filter.Generic(event.GenericEvent{}))
}

func TestByoHostToByotMachineMapsClaimedHost(t *testing.T) {
	t.Parallel()

	host := &infrav1.ByotHost{
		ObjectMeta: metav1.ObjectMeta{Name: testHostName, Namespace: testNamespace},
		Status: infrav1.ByotHostStatus{
			ClaimRef: &infrav1.HostClaimRef{
				Kind: "ByotMachine", Name: testMachineName,
				Namespace: testNamespace, UID: testMachineUID,
			},
		},
	}

	reqs := byoHostToByotMachine(t.Context(), host)
	require.Len(t, reqs, 1)
	assert.Equal(t, testMachineName, reqs[0].Name)
	assert.Equal(t, testNamespace, reqs[0].Namespace)
}

func TestByoHostToByotMachineUnclaimedReturnsNil(t *testing.T) {
	t.Parallel()

	host := &infrav1.ByotHost{
		ObjectMeta: metav1.ObjectMeta{Name: testHostName, Namespace: testNamespace},
	}

	reqs := byoHostToByotMachine(t.Context(), host)
	assert.Nil(t, reqs)
}

// --- filterHostLabels unit tests ---

func TestFilterHostLabelsStripsReserved(t *testing.T) {
	t.Parallel()

	result := filterHostLabels(map[string]string{
		"byot.io/gpu-model":             "A100",
		"kubernetes.io/hostname":        "node-1",
		"k8s.io/role":                   "worker",
		"cluster.x-k8s.io/cluster-name": "test",
	})

	assert.Len(t, result, 1)
	assert.Equal(t, "A100", result["byot.io/gpu-model"])
}

func TestFilterHostLabelsStripsReservedSubdomains(t *testing.T) {
	t.Parallel()

	result := filterHostLabels(map[string]string{
		"byot.io/gpu-model":                       "A100",
		"node-role.kubernetes.io/control-plane":  "",
		"topology.kubernetes.io/zone":             "eu-cph",
		"node-restriction.kubernetes.io/isolated": "",
		"node-role.k8s.io/worker":                 "",
		"machineset.cluster.x-k8s.io/name":        "ms-1",
	})

	assert.Len(t, result, 1)
	assert.Equal(t, "A100", result["byot.io/gpu-model"])
}

func TestFilterHostLabelsSkipsInvalid(t *testing.T) {
	t.Parallel()

	result := filterHostLabels(map[string]string{
		"byot.io/gpu-model": "A100",
		"UPPER/Invalid Key": "bad",
	})

	assert.Len(t, result, 1)
	assert.Equal(t, "A100", result["byot.io/gpu-model"])
}

func TestFilterHostLabelsReturnsNilWhenEmpty(t *testing.T) {
	t.Parallel()

	assert.Nil(t, filterHostLabels(nil))
	assert.Nil(t, filterHostLabels(map[string]string{}))
}
