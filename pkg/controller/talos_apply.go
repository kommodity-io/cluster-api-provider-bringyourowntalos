package controller

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"

	"strings"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/api/common"
	machineapi "github.com/siderolabs/talos/pkg/machinery/api/machine"
	storageapi "github.com/siderolabs/talos/pkg/machinery/api/storage"
	talosclient "github.com/siderolabs/talos/pkg/machinery/client"
	clientconfig "github.com/siderolabs/talos/pkg/machinery/client/config"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	yamlv3 "gopkg.in/yaml.v3"

	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	// applyTimeout bounds a single ApplyConfiguration attempt.
	applyTimeout = 2 * time.Minute

	// resetTimeout bounds a single Reset attempt.
	resetTimeout = 30 * time.Second

	// upgradeTimeout bounds a single LifecycleClient.Upgrade stream drain
	// (the install-to-disk phase). Reboot after is bounded by rebootTimeout;
	// the image pull before it by imagePullTimeout.
	upgradeTimeout = 10 * time.Minute

	// imagePullTimeout bounds the pre-upgrade ImageClient.Pull stream. The
	// installer image is pulled into the CRI containerd store before the
	// LifecycleClient.Upgrade server reads it.
	imagePullTimeout = 5 * time.Minute

	// rebootTimeout bounds the post-install Reboot RPC (unary, returns
	// immediately; the machine reboots after). A failure here is non-fatal to
	// the upgrade state machine (install already succeeded).
	rebootTimeout = 30 * time.Second

	// probeTimeout bounds a maintenance-mode probe attempt.
	probeTimeout = 10 * time.Second

	// talosServiceRunning is the Talos service state reported by ServiceInfo for
	// a service that is fully up and healthy.
	talosServiceRunning = "Running"

	// talosLabelState is the STATE system-volume label wiped on reset.
	talosLabelState = "STATE"

	// talosLabelEphemeral is the EPHEMERAL system-volume label wiped on reset.
	talosLabelEphemeral = "EPHEMERAL"
)

// Endpoints is a non-empty list of machine addresses passed as Talos client
// endpoints. The Talos gRPC client round-robins across endpoints, so a NAT'd
// host reachable via its internal IP connects even when the public IP is
// not directly reachable. The zero value is invalid; build it via
// machineEndpoints or hostEndpoints which guarantee at least one address.
type Endpoints []string

// String formats the endpoints for log/error messages.
func (e Endpoints) String() string {
	return fmt.Sprintf("%v", []string(e))
}

// applyMachineConfig applies the given Talos machine configuration to the
// machine at the given addresses. When talosConfig is nil, the machine is
// assumed to run in maintenance mode and an unverified TLS client is used;
// otherwise the talosconfig's client credentials authenticate the request.
// All machine addresses are passed as endpoints so the gRPC client can reach
// the node via any address, matching cabpt's talosconfigForMachines.
func applyMachineConfig(ctx context.Context, endpoints Endpoints, machineConfig []byte, talosConfig []byte) error {
	var (
		client *talosclient.Client
		err    error
	)

	if talosConfig != nil {
		client, err = authenticatedClient(ctx, endpoints, talosConfig)
	} else {
		client, err = maintenanceClient(ctx, endpoints)
	}

	if err != nil {
		return err
	}

	defer client.Close() //nolint:errcheck

	ctx, cancel := context.WithTimeout(ctx, applyTimeout)
	defer cancel()

	_, err = client.ApplyConfiguration(ctx, &machineapi.ApplyConfigurationRequest{
		Data: machineConfig,
		Mode: machineapi.ApplyConfigurationRequest_AUTO,
	})
	if err != nil {
		return fmt.Errorf("failed to apply machine configuration on %s: %w", endpoints, err)
	}

	return nil
}

// maintenanceClient builds a client for a machine in maintenance mode, which
// performs no client authentication. Intentional for adoption only.
func maintenanceClient(ctx context.Context, endpoints Endpoints) (*talosclient.Client, error) {
	//nolint:gosec // Maintenance mode has no PKI material; apply must skip verification.
	tlsConfig := &tls.Config{InsecureSkipVerify: true}

	client, err := talosclient.New(ctx, talosclient.WithTLSConfig(tlsConfig), talosclient.WithEndpoints(endpoints...))
	if err != nil {
		return nil, fmt.Errorf("failed to create Talos maintenance client for %s: %w", endpoints, err)
	}

	return client, nil
}

// authenticatedClient builds an mTLS client for a machine already booted with
// a machine configuration, using credentials from the given talosconfig.
// All machine addresses are passed as endpoints so the gRPC client can reach
// the node via any address, matching cabpt's talosconfigForMachines.
func authenticatedClient(ctx context.Context, endpoints Endpoints, talosConfig []byte) (*talosclient.Client, error) {
	config, err := clientconfig.FromBytes(talosConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to parse talosconfig: %w", err)
	}

	client, err := talosclient.New(
		ctx,
		talosclient.WithConfig(config),
		talosclient.WithEndpoints(endpoints...),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create authenticated Talos client for %s: %w", endpoints, err)
	}

	return client, nil
}

// versionProbeAuthenticated returns the live Talos version tag of the machine
// at the given addresses, queried over the cluster talosconfig (mTLS). Used by
// the post-adoption upgrade path: after the bootstrap config is applied the
// host carries the cluster PKI bundle, so only the authenticated client is
// accepted.
func versionProbeAuthenticated(ctx context.Context, endpoints Endpoints, talosConfig []byte) (string, error) {
	return versionProbeWithClient(ctx, func(ctx context.Context) (*talosclient.Client, error) {
		return authenticatedClient(ctx, endpoints, talosConfig)
	})
}

// versionProbeWithClient runs the Version RPC against the machine using the
// given client builder and returns the reported tag.
func versionProbeWithClient(
	ctx context.Context,
	buildClient func(context.Context) (*talosclient.Client, error),
) (string, error) {
	client, err := buildClient(ctx)
	if err != nil {
		return "", err
	}

	defer client.Close() //nolint:errcheck

	probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()

	resp, err := client.Version(probeCtx)
	if err != nil {
		return "", fmt.Errorf("version probe failed: %w", err)
	}

	if len(resp.GetMessages()) == 0 {
		return "", fmt.Errorf("version probe returned no messages: %w", ErrVersionProbeEmpty)
	}

	info := resp.GetMessages()[0].GetVersion()
	if info == nil {
		return "", fmt.Errorf("version probe returned no version info: %w", ErrVersionProbeNoInfo)
	}

	return info.GetTag(), nil
}

// upgradeExitCodeError signals the LifecycleClient.Upgrade stream completed
// with a nonzero exit code. The server sends the exit code as a terminal
// stream message then closes the stream cleanly (no gRPC error), so the
// drain loop must surface it as an error for the state machine's failure
// accounting. Code < 0 (sentinel -1) means the stream ended without an
// exit-code message (unexpected EOF).
type upgradeExitCodeError struct {
	Code int32
	Msg  string
}

func (e *upgradeExitCodeError) Error() string {
	return fmt.Sprintf("upgrade stream exited with code %d: %s", e.Code, e.Msg)
}

// errNoSystemDisk indicates the host reported no system disk via the
// storage API. The lifecycle Upgrade RPC needs a system disk to pass to the
// installer; without one the upgrade cannot proceed.
var errNoSystemDisk = errors.New("no system disk found")

// errBootIDUnauthorized indicates the client credentials cannot read the
// host boot-id. The InFlight poll falls back to a reachability +
// version-change completion check when this is returned at capture time.
var errBootIDUnauthorized = errors.New("boot-id read permission denied")

// upgradeMachine performs a Talos lifecycle upgrade of the machine at the
// given addresses to the given installer image ref, over the cluster
// talosconfig (mTLS). It runs synchronously in one reconcile:
//
//  1. Pull the installer image into the CRI containerd store
//     (ImageClient.Pull stream, drained to completion).
//  2. Issue LifecycleClient.Upgrade and drain its stream to the terminal
//     exit-code message (install-to-disk; force=false, preserve is implicit).
//  3. Capture the pre-reboot boot-id (for the InFlight completion gate).
//  4. Issue Reboot (best-effort; install already succeeded at this point).
//
// Requires the host to already carry the cluster PKI bundle (i.e. be
// adopted): the lifecycle Upgrade RPC is Admin-only and the maintenance
// client is Reader-only. Returns the captured pre-reboot boot-id (empty when
// the read failed or was permission-denied) so the caller can stash it on
// status for the InFlight poll.
func upgradeMachine(ctx context.Context, endpoints Endpoints, talosConfig []byte, image string) (string, error) {
	client, err := authenticatedClient(ctx, endpoints, talosConfig)
	if err != nil {
		return "", err
	}

	defer client.Close() //nolint:errcheck

	// Containerd instance for the pull + upgrade: CRI driver, SYSTEM
	// namespace — matches talosctl's default so the pulled image lands where
	// the LifecycleClient.Upgrade server's GetImage lookup reads it.
	containerdInst := &common.ContainerdInstance{
		Driver:    common.ContainerDriver_CRI,
		Namespace: common.ContainerdNamespace_NS_SYSTEM,
	}

	pullErr := pullInstallerImage(ctx, client, containerdInst, image)
	if pullErr != nil {
		return "", fmt.Errorf("failed to pull installer image %s: %w", image, pullErr)
	}

	upgradeErr := runLifecycleUpgrade(ctx, client, containerdInst, image)
	if upgradeErr != nil {
		return "", fmt.Errorf("failed to upgrade machine to %s: %w", image, upgradeErr)
	}

	bootID, bootErr := readBootID(ctx, client)
	if bootErr != nil && !errors.Is(bootErr, errBootIDUnauthorized) {
		// Non-permission read failure: proceed with an empty boot-id (the
		// InFlight poll falls back to reachability + version-change). Install
		// already succeeded; never re-run it on a boot-id capture failure.
		bootID = ""
	}

	// Reboot is best-effort: install already succeeded (exit 0). A reboot
	// failure proceeds to InFlight anyway; the host may reboot on its own or
	// an operator nudges it, and the InFlight poll detects the new version.
	rebootErr := rebootMachine(ctx, client)
	if rebootErr != nil {
		log.FromContext(ctx).Info("Talos upgrade install succeeded but reboot RPC failed; proceeding to InFlight",
			"err", rebootErr)
	}

	return bootID, nil
}

// pullInstallerImage pulls the installer image into the CRI containerd store
// via the streaming ImageClient.Pull RPC, draining progress messages until
// the stream completes (the server sends a terminal Name message then EOF).
func pullInstallerImage(
	ctx context.Context,
	client *talosclient.Client,
	inst *common.ContainerdInstance,
	image string,
) error {
	pullCtx, cancel := context.WithTimeout(ctx, imagePullTimeout)
	defer cancel()

	stream, err := client.ImageClient.Pull(pullCtx, &machineapi.ImageServicePullRequest{
		Containerd: inst,
		ImageRef:   image,
	})
	if err != nil {
		return err
	}

	for {
		msg, recvErr := stream.Recv()
		if recvErr != nil {
			if errors.Is(recvErr, io.EOF) {
				return nil
			}

			return recvErr
		}

		// Progress messages are informational; the terminal signal is EOF
		// after the server sends a Name (pulled-image) message.
		_ = msg.GetPullProgress()
	}
}

// runLifecycleUpgrade issues LifecycleClient.Upgrade and drains the stream
// to the terminal exit-code message. The server runs /bin/installer install
// from the pre-pulled image; force=false (no same-version overwrite guard at
// this layer), preserve is implicit (the live machine config is carried).
// A nonzero exit code is surfaced as *errUpgradeExitCode.
func runLifecycleUpgrade(
	ctx context.Context,
	client *talosclient.Client,
	inst *common.ContainerdInstance,
	image string,
) error {
	upgradeCtx, cancel := context.WithTimeout(ctx, upgradeTimeout)
	defer cancel()

	stream, err := client.LifecycleClient.Upgrade(upgradeCtx, &machineapi.LifecycleServiceUpgradeRequest{
		Containerd: inst,
		Source: &machineapi.InstallArtifactsSource{
			ImageName: image,
		},
	})
	if err != nil {
		return err
	}

	var lastMsg string

	for {
		msg, recvErr := stream.Recv()
		if recvErr != nil {
			if errors.Is(recvErr, io.EOF) {
				return &upgradeExitCodeError{Code: -1, Msg: lastMsg}
			}

			return recvErr
		}

		prog := msg.GetProgress()
		if prog == nil {
			continue
		}

		switch resp := prog.GetResponse().(type) {
		case *machineapi.LifecycleServiceInstallProgress_Message:
			lastMsg = resp.Message
		case *machineapi.LifecycleServiceInstallProgress_ExitCode:
			if resp.ExitCode == 0 {
				return nil
			}

			return &upgradeExitCodeError{Code: resp.ExitCode, Msg: lastMsg}
		}
	}
}

// readBootID reads /proc/sys/kernel/random/boot_id from the host via the
// Read RPC. Returns errBootIDUnauthorized when the client credentials lack
// read permission, so the caller can distinguish a hard failure from a
// degraded-but-proceedable one.
func readBootID(ctx context.Context, client *talosclient.Client) (string, error) {
	readCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()

	reader, err := client.Read(readCtx, "/proc/sys/kernel/random/boot_id")
	if err != nil {
		if status.Code(err) == codes.PermissionDenied {
			return "", errBootIDUnauthorized
		}

		return "", err
	}

	defer reader.Close() //nolint:errcheck

	body, err := io.ReadAll(reader)
	if err != nil {
		if status.Code(err) == codes.PermissionDenied {
			return "", errBootIDUnauthorized
		}

		return "", err
	}

	return strings.TrimSpace(string(body)), reader.Close()
}

// rebootMachine issues a Reboot RPC (unary). It returns immediately; the
// machine reboots after. Default reboot mode. Best-effort in the upgrade
// sequence — install already succeeded by the time this is called.
func rebootMachine(ctx context.Context, client *talosclient.Client) error {
	rebootCtx, cancel := context.WithTimeout(ctx, rebootTimeout)
	defer cancel()

	return client.Reboot(rebootCtx)
}

// bootIDAuthenticated returns the live boot-id of the machine at the given
// addresses, queried over the cluster talosconfig (mTLS). Used by the
// InFlight upgrade poll to detect a reboot-and-back (completion gate).
// Returns errBootIDUnauthorized when the credentials cannot read boot-id;
// the caller falls back to a reachability + version-change completion check.
func bootIDAuthenticated(ctx context.Context, endpoints Endpoints, talosConfig []byte) (string, error) {
	client, err := authenticatedClient(ctx, endpoints, talosConfig)
	if err != nil {
		return "", err
	}

	defer client.Close() //nolint:errcheck

	return readBootID(ctx, client)
}

// probeMaintenance reports whether the machine at the given addresses
// answers the Talos machine API in maintenance mode (unverified TLS, no
// client authentication).
func probeMaintenance(ctx context.Context, endpoints Endpoints) bool {
	client, err := maintenanceClient(ctx, endpoints)
	if err != nil {
		return false
	}

	defer client.Close() //nolint:errcheck

	probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()

	_, err = client.Version(probeCtx)

	return err == nil
}

// probeAuthenticated reports whether the machine at the given addresses
// answers the Talos machine API using the credentials from the given
// talosconfig. Used by the join preflight to determine which PKI bundle a
// configured machine carries.
func probeAuthenticated(ctx context.Context, endpoints Endpoints, talosConfig []byte) bool {
	client, err := authenticatedClient(ctx, endpoints, talosConfig)
	if err != nil {
		return false
	}

	defer client.Close() //nolint:errcheck

	probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()

	_, err = client.Version(probeCtx)

	return err == nil
}

// restartService restarts the given Talos service on the machine, using the
// given talosconfig credentials. Used after bundle-match re-adoption: when a
// node was split with splitPolicy=None, Cluster API deletes its Node object
// in the workload cluster, and a restarted kubelet is what re-registers it.
func restartService(ctx context.Context, endpoints Endpoints, talosConfig []byte, serviceID string) error {
	client, err := authenticatedClient(ctx, endpoints, talosConfig)
	if err != nil {
		return err
	}

	defer client.Close() //nolint:errcheck

	restartCtx, cancel := context.WithTimeout(ctx, resetTimeout)
	defer cancel()

	_, err = client.ServiceRestart(restartCtx, serviceID)
	if err != nil {
		return fmt.Errorf("failed to restart service %s: %w", serviceID, err)
	}

	return nil
}

// serviceRunning reports whether the given Talos service is currently in the
// Running state on the machine.
func serviceRunning(ctx context.Context, endpoints Endpoints, talosConfig []byte, serviceID string) (bool, error) {
	client, err := authenticatedClient(ctx, endpoints, talosConfig)
	if err != nil {
		return false, err
	}

	defer client.Close() //nolint:errcheck

	probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()

	services, err := client.ServiceInfo(probeCtx, serviceID)
	if err != nil {
		return false, fmt.Errorf("failed to inspect service %s: %w", serviceID, err)
	}

	for _, svc := range services {
		if svc.Service != nil && svc.Service.GetState() == talosServiceRunning {
			return true, nil
		}
	}

	return false, nil
}

// resetMachine resets the machine over the Talos API: STATE + EPHEMERAL in
// wipe mode ALL with wipeSystem, otherwise a user-disks-only reset (mode
// USER_DISKS). The node validates userDisks (unknown, readonly, or
// system-disk devices are rejected) and block-wipes them before rebooting
// into maintenance mode. A nil talosConfig selects the unverified TLS
// maintenance client.
func resetMachine(ctx context.Context, endpoints Endpoints, talosConfig []byte,
	userDisks []string, wipeSystem bool,
) error {
	var (
		client *talosclient.Client
		err    error
	)

	if talosConfig != nil {
		client, err = authenticatedClient(ctx, endpoints, talosConfig)
	} else {
		client, err = maintenanceClient(ctx, endpoints)
	}

	if err != nil {
		return err
	}

	defer client.Close() //nolint:errcheck

	resetCtx, cancel := context.WithTimeout(ctx, resetTimeout)
	defer cancel()

	request := &machineapi.ResetRequest{
		Graceful:        false,
		Reboot:          true,
		UserDisksToWipe: userDisks,
	}

	if wipeSystem {
		request.Mode = machineapi.ResetRequest_ALL
		request.SystemPartitionsToWipe = []*machineapi.ResetPartitionSpec{
			{Label: talosLabelState, Wipe: true},
			{Label: talosLabelEphemeral, Wipe: true},
		}
	} else {
		request.Mode = machineapi.ResetRequest_USER_DISKS
	}

	err = client.ResetGeneric(resetCtx, request)
	if err != nil {
		return fmt.Errorf("failed to reset machine: %w", err)
	}

	return nil
}

// detectSystemDisk queries the Talos storage API for the host's system disk
// and returns its device path (e.g. /dev/sda). The Talos lifecycle Upgrade RPC
// passes the system disk to the installer via --disk, but the installer also
// validates the machine config piped on stdin, which requires machine.install
// .disk or diskSelector. cabpt does not set one, so BYOT detects it here and
// injects it into the config before apply.
func detectSystemDisk(ctx context.Context, endpoints Endpoints, talosConfig []byte) (string, error) {
	var (
		client *talosclient.Client
		err    error
	)

	if talosConfig != nil {
		client, err = authenticatedClient(ctx, endpoints, talosConfig)
	} else {
		client, err = maintenanceClient(ctx, endpoints)
	}

	if err != nil {
		return "", err
	}

	defer client.Close() //nolint:errcheck

	diskCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()

	resp, err := client.Disks(diskCtx)
	if err != nil {
		return "", fmt.Errorf("failed to query disks: %w", err)
	}

	for _, msg := range resp.GetMessages() {
		if selected, ok := selectSystemDisk(msg.GetDisks()); ok {
			return selected, nil
		}
	}

	return "", errNoSystemDisk
}

// selectSystemDisk picks the install disk from a Talos Disks response, preferring
// md (RAID) devices over raw block devices to avoid installing onto a RAID member.
func selectSystemDisk(disks []*storageapi.Disk) (string, bool) {
	var fallback string

	for _, disk := range disks {
		if !disk.GetSystemDisk() {
			continue
		}

		name := disk.GetDeviceName()

		// Talos may return either a bare name ("sda") or a full path
		// ("/dev/sda"); normalise without doubling the prefix.
		if !strings.HasPrefix(name, "/dev/") {
			name = "/dev/" + name
		}

		if isRAIDDevice(name) {
			return name, true
		}

		if fallback == "" {
			fallback = name
		}
	}

	if fallback != "" {
		return fallback, true
	}

	return "", false
}

// injectInstallDisk sets machine.install.disk in the v1alpha1 machine-config
// document, preserving every other document in the stream (e.g. the CABPT
// HostnameConfig doc). yaml.v3 Unmarshal/Marshal only round-trip the first
// document of a multi-doc stream; a single-doc round-trip silently drops the
// HostnameConfig doc, leaving the host on its SMBIOS hostname.
func injectInstallDisk(machineConfig []byte, disk string) ([]byte, error) {
	docs, err := decodeMachineConfigDocs(machineConfig)
	if err != nil {
		return nil, err
	}

	setInstallDisk(docs, disk)

	return encodeMachineConfigDocs(docs)
}

// injectCertSANs idempotently adds each IP to machine.certSANs in the
// v1alpha1 machine-config document, preserving every other document in the
// stream. Existing operator-provided SANs are preserved. Uses the same
// multi-doc decode/encode helpers as injectInstallDisk to avoid dropping the
// CABPT HostnameConfig doc.
func injectCertSANs(machineConfig []byte, ipAddresses Endpoints) ([]byte, error) {
	docs, err := decodeMachineConfigDocs(machineConfig)
	if err != nil {
		return nil, err
	}

	for _, ip := range ipAddresses {
		setCertSANs(docs, ip)
	}

	return encodeMachineConfigDocs(docs)
}

// setCertSANs appends ip to machine.certSANs in each v1alpha1 doc when not
// already present. Existing operator-provided SANs are preserved.
func setCertSANs(docs []map[string]any, ipAddress string) {
	for _, doc := range docs {
		machine, _ := doc["machine"].(map[string]any)
		if machine == nil {
			continue
		}

		sans, _ := machine["certSANs"].([]any)
		if containsStringAny(sans, ipAddress) {
			continue
		}

		machine["certSANs"] = append(sans, ipAddress)
		doc["machine"] = machine
	}
}

// injectClusterAPIServerCertSANs idempotently adds each IP to
// certExtraSANs in the KubeAPIServerConfig document, preserving every
// other document in the stream. Uses the same multi-doc decode/encode
// helpers as injectInstallDisk to avoid dropping the CABPT HostnameConfig doc.
// Talos v1.14 rejects the deprecated v1alpha1 cluster.apiServer block when a
// KubeAPIServerConfig document is present, so it is never created here.
func injectClusterAPIServerCertSANs(machineConfig []byte, ipAddresses Endpoints) ([]byte, error) {
	docs, err := decodeMachineConfigDocs(machineConfig)
	if err != nil {
		return nil, err
	}

	for _, ip := range ipAddresses {
		setKubeAPIServerCertExtraSANs(docs, ip)
	}

	return encodeMachineConfigDocs(docs)
}

// setKubeAPIServerCertExtraSANs appends ip to certExtraSANs in each
// KubeAPIServerConfig document when not already present. Worker-style
// configs without such a document are left untouched.
func setKubeAPIServerCertExtraSANs(docs []map[string]any, ipAddress string) {
	for _, doc := range docs {
		if doc["kind"] != "KubeAPIServerConfig" {
			continue
		}

		sans, _ := doc["certExtraSANs"].([]any)
		if containsStringAny(sans, ipAddress) {
			continue
		}

		doc["certExtraSANs"] = append(sans, ipAddress)
	}
}

// decodeMachineConfigDocs reads every YAML document in the stream, preserving
// multi-doc streams (e.g. the CABPT HostnameConfig doc) that a single-doc
// yaml.v3 round-trip would silently drop.
func decodeMachineConfigDocs(machineConfig []byte) ([]map[string]any, error) {
	dec := yamlv3.NewDecoder(bytes.NewReader(machineConfig))

	var docs []map[string]any

	for {
		var doc map[string]any

		err := dec.Decode(&doc)
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}

			return nil, fmt.Errorf("failed to parse machine config: %w", err)
		}

		docs = append(docs, doc)
	}

	return docs, nil
}

// setInstallDisk injects machine.install.disk into each v1alpha1 doc when
// neither disk nor diskSelector is operator-set; an explicit value wins.
func setInstallDisk(docs []map[string]any, disk string) {
	for _, doc := range docs {
		machine, _ := doc["machine"].(map[string]any)
		if machine == nil {
			continue
		}

		install, _ := machine["install"].(map[string]any)
		if install == nil {
			install = map[string]any{}
		}

		// Only inject when unset; an operator-provided disk/diskSelector wins.
		if _, ok := install["disk"]; !ok {
			if _, ok := install["diskSelector"]; !ok {
				install["disk"] = disk
			}
		}

		machine["install"] = install
		doc["machine"] = machine
	}
}

// encodeMachineConfigDocs writes the docs back as a multi-doc YAML stream.
func encodeMachineConfigDocs(docs []map[string]any) ([]byte, error) {
	var buf bytes.Buffer

	enc := yamlv3.NewEncoder(&buf)

	for _, doc := range docs {
		err := enc.Encode(doc)
		if err != nil {
			return nil, fmt.Errorf("failed to serialize machine config: %w", err)
		}
	}

	err := enc.Close()
	if err != nil {
		return nil, fmt.Errorf("failed to flush machine config: %w", err)
	}

	return buf.Bytes(), nil
}

// containsStringAny reports whether values contains ipAddress as a string.
func containsStringAny(values []any, ipAddress string) bool {
	for _, v := range values {
		if s, ok := v.(string); ok && s == ipAddress {
			return true
		}
	}

	return false
}
