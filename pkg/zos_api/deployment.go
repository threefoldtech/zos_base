package zosapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/threefoldtech/zos_base/pkg/gridtypes"
	"github.com/threefoldtech/zos_base/pkg/gridtypes/zos"
	"github.com/threefoldtech/zos_base/pkg/storagetransfer"
	"github.com/threefoldtech/zos_sdk_go/rmb-sdk-go/peer"
)

// rootfsVolumePrefix is how the VM primitive names a container VM's writable
// rootfs subvolume (see pkg/primitives/vm/utils.go). We reuse it here to
// transfer/restore the user's rootfs changes.
const rootfsVolumePrefix = "rootfs:"

const (
	waitWorkloadTimeout  = 3 * time.Minute
	waitWorkloadInterval = 2 * time.Second
)

// transferItem maps a workload in the source deployment to a presigned URL.
type transferItem struct {
	WorkloadName gridtypes.Name `json:"workload_name"`
	URL          string         `json:"url"`
	// Size is the volume size to (re)create on the target for a rootfs volume
	// download; ignored for uploads and for zmount downloads.
	Size gridtypes.Unit `json:"size,omitempty"`
	// Compression encodes the bytes on the wire: empty (the default) sends them
	// as they are, "zstd" compresses them. A zmount disk is sent whole, unused
	// space included, so a mostly empty disk shrinks many times.
	Compression string `json:"compression,omitempty"`
}

func (g *ZosAPI) deploymentDeployHandler(ctx context.Context, payload []byte) (interface{}, error) {
	var deployment gridtypes.Deployment
	if err := json.Unmarshal(payload, &deployment); err != nil {
		return nil, err
	}
	err := g.provisionStub.CreateOrUpdate(ctx, peer.GetTwinID(ctx), deployment, false)
	return nil, err
}

func (g *ZosAPI) deploymentUpdateHandler(ctx context.Context, payload []byte) (interface{}, error) {
	var deployment gridtypes.Deployment
	if err := json.Unmarshal(payload, &deployment); err != nil {
		return nil, err
	}
	err := g.provisionStub.CreateOrUpdate(ctx, peer.GetTwinID(ctx), deployment, true)
	return nil, err
}

func (g *ZosAPI) deploymentDeleteHandler(ctx context.Context, payload []byte) (interface{}, error) {
	return nil, fmt.Errorf("deletion over the api is disabled, please cancel your contract instead")
}

func (g *ZosAPI) deploymentGetHandler(ctx context.Context, payload []byte) (interface{}, error) {
	var args struct {
		ContractID uint64 `json:"contract_id"`
	}
	err := json.Unmarshal(payload, &args)
	if err != nil {
		return nil, err
	}

	// Fast path (unchanged behavior): the caller reads its own deployment — no chain lookup.
	twin := peer.GetTwinID(ctx)
	if dl, err := g.provisionStub.Get(ctx, twin, args.ContractID); err == nil {
		return dl, nil
	}
	// Slow path: not the caller's own deployment. Allow an ops/council read of another owner's
	// deployment (needed to drive a keyless migration) — resolve the owner from the on-chain
	// contract and authorize the caller as the owner or a council member.
	owner, oerr := g.ownerOfContract(ctx, args.ContractID)
	if oerr != nil {
		return nil, oerr
	}
	if aerr := g.authorizeMigration(ctx, owner); aerr != nil {
		return nil, aerr
	}
	return g.provisionStub.Get(ctx, owner, args.ContractID)
}

func (g *ZosAPI) deploymentListHandler(ctx context.Context, payload []byte) (interface{}, error) {
	return g.provisionStub.List(ctx, peer.GetTwinID(ctx))
}

func (g *ZosAPI) deploymentChangesHandler(ctx context.Context, payload []byte) (interface{}, error) {
	var args struct {
		ContractID uint64 `json:"contract_id"`
	}
	err := json.Unmarshal(payload, &args)
	if err != nil {
		return nil, err
	}
	return g.provisionStub.Changes(ctx, peer.GetTwinID(ctx), args.ContractID)
}

// deploymentTransferHandler moves the persistent bytes of a deployment (zmount
// disks and/or the VM rootfs writable layer) to another node. It pauses the
// source deployment for a consistent copy, then uploads each requested workload
// to a caller-provided presigned S3 URL (HTTP PUT). Used on the OLD node during
// a contract move.
// authorizeMigration authorizes a council-driven (ops) migration op on a deployment owned by
// ownerTwin. The RMB caller must be either the owner itself or a current council member —
// council already governs the on-chain contract move (migrate_node_contract), so it may also
// drive the node-side data move. This is what lets ops migrate a VM without the owner's key.
// It returns nil if authorized.
func (g *ZosAPI) authorizeMigration(ctx context.Context, ownerTwin uint32) error {
	caller := peer.GetTwinID(ctx)
	if caller == ownerTwin {
		return nil
	}
	callerTwin, err := g.substrateGatewayStub.GetTwin(ctx, caller)
	if err != nil {
		return fmt.Errorf("failed to resolve caller twin %d: %w", caller, err)
	}
	members, serr := g.substrateGatewayStub.GetCouncilMembers(ctx)
	if serr.IsError() {
		return fmt.Errorf("failed to fetch council members: %w", serr.Err)
	}
	callerPk := callerTwin.Account.PublicKey()
	for _, m := range members {
		if bytes.Equal(m[:], callerPk) {
			return nil
		}
	}
	return fmt.Errorf("caller twin %d is neither the deployment owner (twin %d) nor a council member", caller, ownerTwin)
}

// ownerOfContract resolves the owner twin of a node contract from chain.
func (g *ZosAPI) ownerOfContract(ctx context.Context, contractID uint64) (uint32, error) {
	contract, serr := g.substrateGatewayStub.GetContract(ctx, contractID)
	if serr.IsError() {
		return 0, fmt.Errorf("failed to get contract %d: %w", contractID, serr.Err)
	}
	return uint32(contract.TwinID), nil
}

func (g *ZosAPI) deploymentTransferHandler(ctx context.Context, payload []byte) (interface{}, error) {
	var args struct {
		ContractID uint64         `json:"contract_id"`
		Uploads    []transferItem `json:"uploads"`
		// Live: copy the zmount disks while the VM keeps running, from an instant
		// snapshot of each; transfer_delta then sends what changed since, with
		// the VM paused. Disks only: a VM's rootfs goes with transfer_delta.
		Live bool `json:"live,omitempty"`
	}
	if err := json.Unmarshal(payload, &args); err != nil {
		return nil, err
	}

	// Owner-agnostic: resolve the owner from the contract and authorize the caller as the
	// owner or a council member. All storage ops below use the OWNER twin (deployments are
	// stored per-owner), so an ops/council caller can transfer a VM it does not own.
	twin, err := g.ownerOfContract(ctx, args.ContractID)
	if err != nil {
		return nil, err
	}
	if err := g.authorizeMigration(ctx, twin); err != nil {
		return nil, err
	}
	deployment, err := g.provisionStub.Get(ctx, twin, args.ContractID)
	if err != nil {
		return nil, err
	}

	// resolve + validate the requested workloads up front so obvious errors are
	// returned synchronously, before we detach the long-running uploads
	jobs, err := resolveTransferJobs(&deployment, args.Uploads)
	if err != nil {
		return nil, err
	}

	mode := uploadFull
	if args.Live {
		// the VM keeps running: its disks are copied from snapshots
		for _, j := range jobs {
			if j.typ != zos.ZMountType {
				return nil, fmt.Errorf("live transfer: workload %q is not a zmount disk (a VM's rootfs goes with transfer_delta)", j.name)
			}
		}
		mode = uploadLive
	} else if err := g.provisionStub.PauseDeployment(ctx, twin, args.ContractID); err != nil {
		// freeze the source VM(s) so disks/rootfs are quiescent while copied
		return nil, fmt.Errorf("failed to pause deployment before transfer: %w", err)
	}

	// uploads take minutes — far longer than the RMB response window — so run them
	// in the background (detached from the request ctx) and report progress via
	// logs. Completion is observable by the objects appearing at the target URLs.
	go g.runUploads(args.ContractID, jobs, mode)

	return map[string]interface{}{"status": "started", "uploads": len(jobs)}, nil
}

// deploymentTransferDeltaHandler ends a live transfer: it pauses the VM(s), then
// uploads, for each zmount disk, only what changed since its live snapshot (a
// delta; the snapshot is dropped after), and for a zmachine its whole rootfs.
// Like transfer, the uploads run detached and show by their objects appearing.
func (g *ZosAPI) deploymentTransferDeltaHandler(ctx context.Context, payload []byte) (interface{}, error) {
	var args struct {
		ContractID uint64         `json:"contract_id"`
		Uploads    []transferItem `json:"uploads"`
	}
	if err := json.Unmarshal(payload, &args); err != nil {
		return nil, err
	}
	twin, err := g.ownerOfContract(ctx, args.ContractID)
	if err != nil {
		return nil, err
	}
	if err := g.authorizeMigration(ctx, twin); err != nil {
		return nil, err
	}
	deployment, err := g.provisionStub.Get(ctx, twin, args.ContractID)
	if err != nil {
		return nil, err
	}
	jobs, err := resolveTransferJobs(&deployment, args.Uploads)
	if err != nil {
		return nil, err
	}
	if err := g.provisionStub.PauseDeployment(ctx, twin, args.ContractID); err != nil {
		return nil, fmt.Errorf("failed to pause deployment before the delta: %w", err)
	}
	go g.runUploads(args.ContractID, jobs, uploadDelta)
	return map[string]interface{}{"status": "started", "uploads": len(jobs)}, nil
}

// deploymentTransferCancelHandler drops the live snapshots of a deployment's
// zmount disks (all of them, or the named ones): for a live transfer that is not
// going on. The VM is not touched.
func (g *ZosAPI) deploymentTransferCancelHandler(ctx context.Context, payload []byte) (interface{}, error) {
	var args struct {
		ContractID uint64           `json:"contract_id"`
		Workloads  []gridtypes.Name `json:"workloads,omitempty"`
	}
	if err := json.Unmarshal(payload, &args); err != nil {
		return nil, err
	}
	twin, err := g.ownerOfContract(ctx, args.ContractID)
	if err != nil {
		return nil, err
	}
	if err := g.authorizeMigration(ctx, twin); err != nil {
		return nil, err
	}
	deployment, err := g.provisionStub.Get(ctx, twin, args.ContractID)
	if err != nil {
		return nil, err
	}
	named := map[gridtypes.Name]bool{}
	for _, n := range args.Workloads {
		named[n] = true
	}
	dropped := 0
	for _, wl := range deployment.Workloads {
		if wl.Type != zos.ZMountType || (len(named) > 0 && !named[wl.Name]) {
			continue
		}
		id, err := deployment.Get(wl.Name)
		if err != nil {
			return nil, err
		}
		if err := g.storageStub.DiskLiveDrop(ctx, id.ID.String()); err != nil {
			return nil, fmt.Errorf("drop the live snapshot of %q: %w", wl.Name, err)
		}
		dropped++
	}
	return map[string]interface{}{"dropped": dropped}, nil
}

// how runUploads sends a zmount disk
type uploadMode int

const (
	uploadFull  uploadMode = iota // the whole disk (the VM is paused)
	uploadLive                    // a snapshot of it, the VM running
	uploadDelta                   // what changed since the snapshot (the VM is paused)
)

// deploymentPrepareHandler stages a deployment on this node without starting the
// zmachine: it provisions the network + zmount(s) (and skips the VM), then pulls
// each requested workload's bytes from a caller-provided presigned S3 URL (HTTP
// GET) into the freshly created zmount disk / rootfs volume. Used on the NEW node
// during a contract move; the VM is started by a follow-up call.
func (g *ZosAPI) deploymentPrepareHandler(ctx context.Context, payload []byte) (interface{}, error) {
	var args struct {
		Deployment gridtypes.Deployment `json:"deployment"`
		Downloads  []transferItem       `json:"downloads"`
		// Start boots the zmachine automatically once all downloads finish.
		Start bool `json:"start"`
	}
	if err := json.Unmarshal(payload, &args); err != nil {
		return nil, err
	}

	// The deployment carries its owner twin; authorize the caller as the owner or a council
	// member (the on-chain contract hash, set by the council move, is the real authority — see
	// engine.validate). The owner twin is used for the (per-owner) provisioning.
	twin := args.Deployment.TwinID
	if err := g.authorizeMigration(ctx, twin); err != nil {
		return nil, err
	}

	// resolve + validate the requested workloads up front (synchronous errors)
	jobs, err := resolveTransferJobs(&args.Deployment, args.Downloads)
	if err != nil {
		return nil, err
	}

	// provision network + zmount(s), skip the zmachine (async)
	if err := g.provisionStub.PrepareDeployment(ctx, twin, args.Deployment); err != nil {
		return nil, err
	}

	// downloads take minutes — run them in the background. If Start is set, the VM
	// is booted automatically once "all downloads complete"; the caller can then
	// wait for the zmachine workload to reach the Ok state.
	go g.runDownloads(twin, args.Deployment.ContractID, jobs, args.Start)

	return map[string]interface{}{"status": "started", "downloads": len(jobs)}, nil
}

// deploymentStartHandler boots the zmachine(s) of a deployment previously staged
// via prepare. Used on the NEW node to finish a contract move once the migrated
// data (zmount disks, rootfs) is in place.
func (g *ZosAPI) deploymentStartHandler(ctx context.Context, payload []byte) (interface{}, error) {
	var args struct {
		ContractID uint64 `json:"contract_id"`
	}
	if err := json.Unmarshal(payload, &args); err != nil {
		return nil, err
	}
	twin, err := g.ownerOfContract(ctx, args.ContractID)
	if err != nil {
		return nil, err
	}
	if err := g.authorizeMigration(ctx, twin); err != nil {
		return nil, err
	}
	return nil, g.provisionStub.StartDeployment(ctx, twin, args.ContractID)
}

// waitWorkloadProvisioned blocks until the workload with the given global id
// reaches an OK state, or returns an error on failure/timeout.
func (g *ZosAPI) waitWorkloadProvisioned(ctx context.Context, id string) error {
	ctx, cancel := context.WithTimeout(ctx, waitWorkloadTimeout)
	defer cancel()

	ticker := time.NewTicker(waitWorkloadInterval)
	defer ticker.Stop()

	for {
		state, exists, err := g.provisionStub.GetWorkloadStatus(ctx, id)
		if err == nil && exists {
			if state.IsOkay() {
				return nil
			}
			if state == gridtypes.StateError {
				return fmt.Errorf("workload %q failed to provision", id)
			}
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("timeout waiting for workload %q to be provisioned", id)
		case <-ticker.C:
		}
	}
}

// transferJob is a resolved upload/download unit: a workload's global id + target URL.
type transferJob struct {
	name gridtypes.Name
	typ  gridtypes.WorkloadType
	id   string
	url  string
	size gridtypes.Unit
	// compression is the item's Compression, checked by resolveTransferJobs
	compression string
}

// resolveTransferJobs maps requested items to workloads in the deployment and
// rejects anything that isn't a zmount or a zmachine.
func resolveTransferJobs(dl *gridtypes.Deployment, items []transferItem) ([]transferJob, error) {
	jobs := make([]transferJob, 0, len(items))
	for _, it := range items {
		wl, err := dl.Get(it.WorkloadName)
		if err != nil {
			return nil, err
		}
		switch wl.Type {
		case zos.ZMountType, zos.ZMachineType, zos.ZMachineLightType:
		default:
			return nil, fmt.Errorf("workload %q of type %q is not transferable", it.WorkloadName, wl.Type)
		}
		if _, err := storagetransfer.ParseCompression(it.Compression); err != nil {
			return nil, fmt.Errorf("workload %q: %w", it.WorkloadName, err)
		}
		jobs = append(jobs, transferJob{
			name:        it.WorkloadName,
			typ:         wl.Type,
			id:          wl.ID.String(),
			url:         it.URL,
			size:        it.Size,
			compression: it.Compression,
		})
	}
	return jobs, nil
}

// runUploads streams each job's bytes to its URL (zmount raw disk, or zmachine
// rootfs). Runs detached from any request context; progress is logged.
func (g *ZosAPI) runUploads(contractID uint64, jobs []transferJob, mode uploadMode) {
	ctx := context.Background()
	for _, j := range jobs {
		var err error
		switch j.typ {
		case zos.ZMountType:
			switch mode {
			case uploadLive:
				err = g.storageStub.DiskLiveUpload(ctx, j.id, j.url, j.compression)
			case uploadDelta:
				err = g.storageStub.DiskDeltaUpload(ctx, j.id, j.url, j.compression)
			default:
				err = g.storageStub.DiskUploadCompressed(ctx, j.id, j.url, j.compression)
			}
		default: // zmachine rootfs
			err = g.storageStub.VolumeUploadCompressed(ctx, rootfsVolumePrefix+j.id, j.url, j.compression)
		}
		if err != nil {
			log.Error().Err(err).Uint64("contract", contractID).Str("workload", string(j.name)).
				Msg("deployment transfer: upload failed")
			return
		}
		log.Info().Uint64("contract", contractID).Str("workload", string(j.name)).
			Msg("deployment transfer: upload complete")
	}
	log.Info().Uint64("contract", contractID).Msg("deployment transfer: all uploads complete")
}

// runDownloads pulls each job's bytes from its URL into the freshly staged
// zmount disk / rootfs volume. Runs detached; progress is logged. The VM must be
// started only after "all downloads complete".
func (g *ZosAPI) runDownloads(twin uint32, contractID uint64, jobs []transferJob, start bool) {
	ctx := context.Background()
	for _, j := range jobs {
		var err error
		switch j.typ {
		case zos.ZMountType:
			// the disk is created by the async prepare; wait for it before writing
			if err = g.waitWorkloadProvisioned(ctx, j.id); err == nil {
				err = g.storageStub.DiskDownloadCompressed(ctx, j.id, j.url, j.compression)
			}
		default: // zmachine rootfs; VolumeDownload creates the volume
			err = g.storageStub.VolumeDownloadCompressed(ctx, rootfsVolumePrefix+j.id, j.size, j.url, j.compression)
		}
		if err != nil {
			log.Error().Err(err).Uint64("contract", contractID).Str("workload", string(j.name)).
				Msg("deployment prepare: download failed")
			return
		}
		log.Info().Uint64("contract", contractID).Str("workload", string(j.name)).
			Msg("deployment prepare: download complete")
	}
	log.Info().Uint64("contract", contractID).Msg("deployment prepare: all downloads complete")

	// boot the VM now that its data is in place (the caller waits for the zmachine
	// workload to reach Ok)
	if start {
		if err := g.provisionStub.StartDeployment(ctx, twin, contractID); err != nil {
			log.Error().Err(err).Uint64("contract", contractID).Msg("deployment prepare: auto-start failed")
		} else {
			log.Info().Uint64("contract", contractID).Msg("deployment prepare: auto-start scheduled")
		}
	}
}
