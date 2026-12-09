package controller

import (
	"context"
	"errors"
	"fmt"
	"sort"

	infrav1 "github.com/kommodity-io/cluster-api-provider-bringyourowntalos/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clusterv1 "sigs.k8s.io/cluster-api/api/v1beta1"
	"sigs.k8s.io/cluster-api/util/conditions"
	"sigs.k8s.io/cluster-api/util/patch"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// ErrNoHostAvailable indicates no ByotHost currently matches the claim
// criteria (none exists, or none is Available). The ByotMachine requeues and
// retries until a host becomes available.
var ErrNoHostAvailable = errors.New("no available ByotHost matches the claim criteria")

// claimHost ensures the ByotMachine has claimed an Available ByotHost. It is
// idempotent: a ByotMachine that already holds a host keeps it. On a successful
// claim it sets status.resolvedHost, status.resolvedPublicIP, and
// status.resolvedInternalIP. handled is true when the caller must return
// the given result (requeue waiting for a host, or a CAS conflict)
// instead of proceeding to adoption.
func (r *ByotMachineReconciler) claimHost(
	ctx context.Context,
	byotMachine *infrav1.ByotMachine,
	patchHelper *patch.Helper,
) (ctrl.Result, bool, error) {
	kept, err := r.verifyExistingClaim(ctx, byotMachine, patchHelper)
	if err != nil {
		return ctrl.Result{}, true, err
	}

	if kept {
		return ctrl.Result{}, false, nil
	}

	host, err := r.resolveClaimCandidate(ctx, byotMachine)
	if err != nil {
		if errors.Is(err, ErrNoHostAvailable) {
			log.FromContext(ctx).Info("Waiting for an available ByotHost",
				"byotMachine", byotMachine.Name)

			return ctrl.Result{RequeueAfter: r.requeueAfterBootstrap()}, true, nil
		}

		return ctrl.Result{}, true, err
	}

	err = r.claimCAS(ctx, host, byotMachine)
	if err != nil {
		if apierrors.IsConflict(err) {
			// Lost the race to claim: retry on the next reconcile.
			return ctrl.Result{Requeue: true}, true, nil
		}

		return ctrl.Result{}, true, fmt.Errorf("failed to claim ByotHost %s: %w", host.Name, err)
	}

	byotMachine.Status.ResolvedHost = host.Name
	byotMachine.Status.ResolvedPublicIP = host.Spec.PublicIP
	byotMachine.Status.ResolvedInternalIP = hostInternalIP(host)

	err = patchHelper.Patch(ctx, byotMachine)
	if err != nil {
		return ctrl.Result{}, true, fmt.Errorf("failed to patch ByotMachine after claim: %w", err)
	}

	log.FromContext(ctx).Info("Claimed ByotHost",
		"byotMachine", byotMachine.Name, "byotHost", host.Name, "publicIP", host.Spec.PublicIP)

	return ctrl.Result{}, false, nil
}

// verifyExistingClaim returns kept=true when the ByotMachine already holds a
// valid claim on its resolved host. A confirmed-lost claim (host gone or
// re-claimed elsewhere) is cleared so the caller re-claims. A transient Get
// error (throttle/timeout/5xx) is returned without mutating status: clearing
// ResolvedHost here while the host is still Claimed-by-self would orphan it on
// the next reconcile (resolveHostRef re-fetches, sees Phase != Available, and
// requeues forever; deleting the ByotMachine no-ops releaseHost and leaves the
// host Claimed with a dangling claimRef).
func (r *ByotMachineReconciler) verifyExistingClaim(
	ctx context.Context,
	byotMachine *infrav1.ByotMachine,
	patchHelper *patch.Helper,
) (bool, error) {
	if byotMachine.Status.ResolvedHost == "" {
		return false, nil
	}

	host := &infrav1.ByotHost{}

	err := r.Client.Get(ctx, ctrlclient.ObjectKey{
		Namespace: byotMachine.Namespace,
		Name:      byotMachine.Status.ResolvedHost,
	}, host)
	if err != nil {
		if apierrors.IsNotFound(err) {
			// Host genuinely gone: clear and re-claim.
			return false, r.clearResolvedHost(ctx, byotMachine, patchHelper)
		}

		// Transient error: do not mutate status, retry on next reconcile.
		return false, fmt.Errorf("failed to get ByotHost %s: %w", byotMachine.Status.ResolvedHost, err)
	}

	if host.Status.ClaimRef == nil || host.Status.ClaimRef.UID != string(byotMachine.UID) {
		// Lost the claim (host re-claimed elsewhere): clear and re-claim.
		return false, r.clearResolvedHost(ctx, byotMachine, patchHelper)
	}

	// Keep the resolved IP in sync (the host IP is immutable, so this
	// only heals a stale status).
	if byotMachine.Status.ResolvedPublicIP != host.Spec.PublicIP {
		byotMachine.Status.ResolvedPublicIP = host.Spec.PublicIP

		err = patchHelper.Patch(ctx, byotMachine)
		if err != nil {
			return false, fmt.Errorf("failed to patch ByotMachine resolved IP: %w", err)
		}
	}

	return true, nil
}

// clearResolvedHost clears the resolved host/IP and patches the ByotMachine.
// Used when a claim is confirmed lost (host gone or re-claimed elsewhere), so
// the caller re-claims on the next reconcile.
func (r *ByotMachineReconciler) clearResolvedHost(
	ctx context.Context,
	byotMachine *infrav1.ByotMachine,
	patchHelper *patch.Helper,
) error {
	byotMachine.Status.ResolvedHost = ""
	byotMachine.Status.ResolvedPublicIP = ""
	byotMachine.Status.ResolvedInternalIP = ""

	err := patchHelper.Patch(ctx, byotMachine)
	if err != nil {
		return fmt.Errorf("failed to patch ByotMachine after lost claim: %w", err)
	}

	return nil
}

// hostInternalIP returns the discovered internal IP from the host's hardware
// status, or empty when discovery hasn't run or found no private IPv4.
func hostInternalIP(host *infrav1.ByotHost) string {
	if host.Status.Hardware == nil {
		return ""
	}

	return host.Status.Hardware.InternalIP
}

// resolveClaimCandidate picks the ByotHost to claim: the host named by
// hostRef, or the first Available host matching hostSelector (+ failureDomain).
func (r *ByotMachineReconciler) resolveClaimCandidate(
	ctx context.Context,
	byotMachine *infrav1.ByotMachine,
) (*infrav1.ByotHost, error) {
	if byotMachine.Spec.HostRef != nil {
		return r.resolveHostRef(ctx, byotMachine)
	}

	return r.selectClaimCandidate(ctx, byotMachine)
}

// resolveHostRef fetches the explicitly named ByotHost and admits it only when
// it is Available with maintenance liveness confirmed and unclaimed (or
// self-claimed).
func (r *ByotMachineReconciler) resolveHostRef(
	ctx context.Context,
	byotMachine *infrav1.ByotMachine,
) (*infrav1.ByotHost, error) {
	host := &infrav1.ByotHost{}

	err := r.Client.Get(ctx, ctrlclient.ObjectKey{
		Namespace: byotMachine.Namespace,
		Name:      byotMachine.Spec.HostRef.Name,
	}, host)
	if apierrors.IsNotFound(err) {
		return nil, ErrNoHostAvailable
	}

	if err != nil {
		return nil, fmt.Errorf("failed to get ByotHost %s: %w", byotMachine.Spec.HostRef.Name, err)
	}

	if host.Status.Phase != infrav1.HostPhaseAvailable || !hostClaimable(host) {
		return nil, ErrNoHostAvailable
	}

	if host.Status.ClaimRef != nil && host.Status.ClaimRef.UID != string(byotMachine.UID) {
		return nil, ErrNoHostAvailable
	}

	return host, nil
}

// selectClaimCandidate lists Available ByotHosts matching the label selector
// and failureDomain, and returns the first by name.
func (r *ByotMachineReconciler) selectClaimCandidate(
	ctx context.Context,
	byotMachine *infrav1.ByotMachine,
) (*infrav1.ByotHost, error) {
	selector, err := metav1.LabelSelectorAsSelector(byotMachine.Spec.HostSelector)
	if err != nil {
		return nil, fmt.Errorf("invalid hostSelector: %w", err)
	}

	hostList := &infrav1.ByotHostList{}

	err = r.Client.List(ctx, hostList,
		ctrlclient.InNamespace(byotMachine.Namespace),
		ctrlclient.MatchingLabelsSelector{Selector: selector},
	)
	if err != nil {
		return nil, fmt.Errorf("failed to list ByotHosts: %w", err)
	}

	candidates := filterClaimCandidates(hostList.Items, byotMachine)
	if len(candidates) == 0 {
		return nil, ErrNoHostAvailable
	}

	sort.Slice(candidates, func(i, j int) bool { return candidates[i].Name < candidates[j].Name })

	return &candidates[0], nil
}

// hostClaimable reports whether a ByotHost is claimable: it must be in the
// Available phase with maintenance liveness confirmed at the last probe. A
// host whose last probe failed (even once, before the failure threshold flips
// its phase to Unavailable) is not claimable, so a transient liveness flap does
// not let a claim grab a host mid-failure (Decision 5: Available requires
// liveness confirmed).
func hostClaimable(host *infrav1.ByotHost) bool {
	return conditions.IsTrue(host, infrav1.HostMaintenanceProbeCondition)
}

// hostMatchesFailureDomain reports whether a host satisfies a ByotMachine's
// failure-domain constraint. A ByotMachine without a failureDomain accepts any
// host. A host with no failureDomain is domain-agnostic and accepted by any
// ByotMachine (spread is only enforced for tagged hosts; failureDomain on
// ByotHost is optional).
func hostMatchesFailureDomain(host *infrav1.ByotHost, want *string) bool {
	if want == nil || *want == "" {
		return true
	}

	if host.Spec.FailureDomain == nil || *host.Spec.FailureDomain == "" {
		return true
	}

	return *host.Spec.FailureDomain == *want
}

// filterClaimCandidates keeps only Available, unclaimed (or self-claimed)
// hosts matching the failureDomain, when set.
func filterClaimCandidates(hosts []infrav1.ByotHost, byotMachine *infrav1.ByotMachine) []infrav1.ByotHost {
	out := make([]infrav1.ByotHost, 0, len(hosts))

	for i := range hosts {
		host := &hosts[i]

		if host.Status.Phase != infrav1.HostPhaseAvailable {
			continue
		}

		if !hostClaimable(host) {
			continue
		}

		if host.Status.ClaimRef != nil && host.Status.ClaimRef.UID != string(byotMachine.UID) {
			continue
		}

		if !hostMatchesFailureDomain(host, byotMachine.Spec.FailureDomain) {
			continue
		}

		out = append(out, *host)
	}

	return out
}

// claimCAS optimistically sets the host's claimRef to this ByotMachine and
// moves it to Claimed, using a status update for compare-and-swap. A
// concurrent writer that claimed first causes a conflict (first writer wins).
func (r *ByotMachineReconciler) claimCAS(
	ctx context.Context,
	host *infrav1.ByotHost,
	byotMachine *infrav1.ByotMachine,
) error {
	// Re-fetch the latest state right before claiming to tighten the race.
	latest := &infrav1.ByotHost{}

	err := r.Client.Get(ctx, ctrlclient.ObjectKeyFromObject(host), latest)
	if err != nil {
		return err
	}

	if latest.Status.ClaimRef != nil && latest.Status.ClaimRef.UID != string(byotMachine.UID) {
		return ErrNoHostAvailable
	}

	latest.Status.ClaimRef = &infrav1.HostClaimRef{
		Kind:      "ByotMachine",
		Name:      byotMachine.Name,
		Namespace: byotMachine.Namespace,
		UID:       string(byotMachine.UID),
	}
	latest.Status.Phase = infrav1.HostPhaseClaimed

	err = r.Client.Status().Update(ctx, latest)
	if err != nil {
		return err
	}

	// Ensure the protection finalizer so a claimed host cannot be deleted
	// out from under the ByotMachine.
	if controllerutil.AddFinalizer(latest, byotHostFinalizer) {
		err = r.Client.Update(ctx, latest)
		if err != nil {
			return fmt.Errorf("failed to add finalizer to ByotHost %s: %w", latest.Name, err)
		}
	}

	return nil
}

// releaseHost resets the claimed host to maintenance and moves it to Releasing
// so the ByotHost liveness loop returns it to Available. It is a no-op when
// no host is claimed or the host is already gone.
//
// The reset always wipes STATE and EPHEMERAL; a non-empty wipeDevicesOnRelease
// adds those devices, fails closed (reset error blocks the machine deletion
// and surfaces a WipeFailed condition), and survives the maintenance bypass
// as a user-disks-only reset. See releaseReset.
func (r *ByotMachineReconciler) releaseHost(
	ctx context.Context,
	byotMachine *infrav1.ByotMachine,
) error {
	if byotMachine.Status.ResolvedHost == "" {
		return nil
	}

	host := &infrav1.ByotHost{}

	err := r.Client.Get(ctx, ctrlclient.ObjectKey{
		Namespace: byotMachine.Namespace,
		Name:      byotMachine.Status.ResolvedHost,
	}, host)
	if apierrors.IsNotFound(err) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("failed to get ByotHost %s: %w", byotMachine.Status.ResolvedHost, err)
	}

	wipeDevices := wipeDevicePaths(host)

	err = r.releaseReset(ctx, byotMachine, host, wipeDevices)
	if err != nil {
		if len(wipeDevices) > 0 {
			markWipeFailed(ctx, r.Client, host, err)
		}

		return err
	}

	// Clear even when the list was emptied while the deletion was blocked,
	// so a retry's success never leaves a stale condition behind.
	if conditions.Get(host, infrav1.HostWipeFailedCondition) != nil {
		conditions.Delete(host, infrav1.HostWipeFailedCondition)
	}

	host.Status.ClaimRef = nil

	err = r.Client.Status().Update(ctx, host)
	if err != nil {
		return fmt.Errorf("failed to update ByotHost %s status on release: %w", host.Name, err)
	}

	return nil
}

// releaseReset issues the release reset and sets the host phase in place:
// Releasing when a reset was issued (the liveness loop flips Releasing →
// Available once maintenance answers), Available when the bypass short-circuited.
// The bypass skips the system reset for a node already in maintenance — unless
// the host lists devices to wipe; the policy must survive the bypass, so a
// user-disks-only reset is issued instead. An adopted node gets the full reset:
// STATE + EPHEMERAL plus the host's wipe list.
func (r *ByotMachineReconciler) releaseReset(
	ctx context.Context,
	byotMachine *infrav1.ByotMachine,
	host *infrav1.ByotHost,
	wipeDevices []string,
) error {
	// Probe the node's actual state instead of the ByotMachine status.
	// Ready and LastAppliedConfigSHA are set in the same atomic patch
	// after the apply RPC; a crash or patch conflict between apply and
	// patch leaves them false with config persisted on the node. A node
	// in maintenance mode has no config on STATE. A node not in
	// maintenance mode has config applied and must be reset.
	inMaintenance := r.probeMaintenance(ctx, hostEndpoints(host))

	if inMaintenance && len(wipeDevices) == 0 {
		host.Status.Phase = infrav1.HostPhaseAvailable

		return nil
	}

	err := r.issueReset(ctx, byotMachine, wipeDevices, !inMaintenance)
	if err != nil {
		return fmt.Errorf("failed to reset host %s (%s): %w", host.Name, machineEndpoints(byotMachine), err)
	}

	host.Status.Phase = infrav1.HostPhaseReleasing

	return nil
}

// wipeDevicePaths extracts the host's wipe list as plain device paths.
func wipeDevicePaths(host *infrav1.ByotHost) []string {
	if len(host.Spec.WipeDevicesOnRelease) == 0 {
		return nil
	}

	paths := make([]string, 0, len(host.Spec.WipeDevicesOnRelease))
	for _, device := range host.Spec.WipeDevicesOnRelease {
		paths = append(paths, device.Path)
	}

	return paths
}

// markWipeFailed surfaces a release reset failure on the host. Best-effort:
// the reset error is returned to the caller regardless, and the machine
// deletion stays blocked, so the condition is reporting, not gating.
func markWipeFailed(ctx context.Context, client ctrlclient.Client, host *infrav1.ByotHost, resetErr error) {
	latest := host.DeepCopy()

	conditions.MarkFalse(latest, infrav1.HostWipeFailedCondition, "ResetFailed",
		clusterv1.ConditionSeverityError, "release reset failed: %s", resetErr.Error())

	err := client.Status().Update(ctx, latest)
	if err != nil {
		log.FromContext(ctx).Error(err, "failed to set WipeFailed condition on ByotHost",
			"byotHost", host.Name)
	}
}
