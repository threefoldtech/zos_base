package storage

import (
	"github.com/pkg/errors"
	log "github.com/rs/zerolog/log"
	"github.com/threefoldtech/zos_base/pkg/gridtypes"
	"github.com/threefoldtech/zos_base/pkg/storagetransfer"
)

// DiskUpload streams the raw vdisk file identified by id to the given presigned
// URL using an HTTP PUT. Used to move a zmount (or a full-VM boot disk) to another
// node during a deployment transfer.
func (s *Module) DiskUpload(id string, url string) error {
	disk, err := s.DiskLookup(id)
	if err != nil {
		return errors.Wrapf(err, "failed to lookup disk '%s'", id)
	}
	log.Info().Str("id", id).Str("path", disk.Path).Msg("uploading disk")
	return storagetransfer.UploadFile(disk.Path, url)
}

// DiskDownload downloads bytes from the given presigned URL and writes them into
// the existing vdisk file identified by id. The disk must already exist (it is
// created when the zmount workload is provisioned during prepare).
func (s *Module) DiskDownload(id string, url string) error {
	disk, err := s.DiskLookup(id)
	if err != nil {
		return errors.Wrapf(err, "failed to lookup disk '%s'", id)
	}
	// moved data is never a new disk: clear the tag before writing, so a
	// format racing with the download can't wipe it
	if err := clearNewDisk(disk.Path); err != nil {
		return err
	}
	log.Info().Str("id", id).Str("path", disk.Path).Msg("downloading disk")
	return storagetransfer.DownloadToFile(disk.Path, url)
}

// VolumeUpload tars the subvolume named `name` and streams it to the given
// presigned URL using an HTTP PUT. Used to move a VM's writable rootfs layer
// (subvolume "rootfs:<workloadID>") to another node.
func (s *Module) VolumeUpload(name string, url string) error {
	vol, err := s.VolumeLookup(name)
	if err != nil {
		return errors.Wrapf(err, "failed to lookup volume '%s'", name)
	}
	log.Info().Str("name", name).Str("path", vol.Path).Msg("uploading volume")
	return storagetransfer.UploadDir(vol.Path, url)
}

// VolumeDownload makes sure a subvolume `name` of the given size exists, then
// downloads a tar from the presigned URL and extracts it into the subvolume.
func (s *Module) VolumeDownload(name string, size gridtypes.Unit, url string) error {
	vol, err := s.VolumeCreate(name, size)
	if err != nil {
		return errors.Wrapf(err, "failed to create volume '%s'", name)
	}
	log.Info().Str("name", name).Str("path", vol.Path).Msg("downloading volume")
	return storagetransfer.DownloadDir(vol.Path, url)
}

// DiskUploadCompressed is DiskUpload with the bytes encoded as `compression`
// names ("" sends them as they are, "zstd" compresses them).
func (s *Module) DiskUploadCompressed(id string, url string, compression string) error {
	c, err := storagetransfer.ParseCompression(compression)
	if err != nil {
		return err
	}
	disk, err := s.DiskLookup(id)
	if err != nil {
		return errors.Wrapf(err, "failed to lookup disk '%s'", id)
	}
	log.Info().Str("id", id).Str("path", disk.Path).Str("compression", compression).Msg("uploading disk")
	return storagetransfer.UploadFileCompressed(disk.Path, url, c)
}

// DiskDownloadCompressed is DiskDownload of bytes encoded as `compression` names.
func (s *Module) DiskDownloadCompressed(id string, url string, compression string) error {
	c, err := storagetransfer.ParseCompression(compression)
	if err != nil {
		return err
	}
	disk, err := s.DiskLookup(id)
	if err != nil {
		return errors.Wrapf(err, "failed to lookup disk '%s'", id)
	}
	log.Info().Str("id", id).Str("path", disk.Path).Str("compression", compression).Msg("downloading disk")
	return storagetransfer.DownloadToFileCompressed(disk.Path, url, c)
}

// VolumeUploadCompressed is VolumeUpload with the tar encoded as `compression` names.
func (s *Module) VolumeUploadCompressed(name string, url string, compression string) error {
	c, err := storagetransfer.ParseCompression(compression)
	if err != nil {
		return err
	}
	vol, err := s.VolumeLookup(name)
	if err != nil {
		return errors.Wrapf(err, "failed to lookup volume '%s'", name)
	}
	log.Info().Str("name", name).Str("path", vol.Path).Str("compression", compression).Msg("uploading volume")
	return storagetransfer.UploadDirCompressed(vol.Path, url, c)
}

// VolumeDownloadCompressed is VolumeDownload of a tar encoded as `compression` names.
func (s *Module) VolumeDownloadCompressed(name string, size gridtypes.Unit, url string, compression string) error {
	c, err := storagetransfer.ParseCompression(compression)
	if err != nil {
		return err
	}
	vol, err := s.VolumeCreate(name, size)
	if err != nil {
		return errors.Wrapf(err, "failed to create volume '%s'", name)
	}
	log.Info().Str("name", name).Str("path", vol.Path).Str("compression", compression).Msg("downloading volume")
	return storagetransfer.DownloadDirCompressed(vol.Path, url, c)
}

// DiskLiveUpload takes a live snapshot of vdisk `id` (an instant reflink copy)
// and uploads it to url, encoded as `compression` names, while the VM keeps
// running. The snapshot stays for DiskDeltaUpload or DiskLiveDrop.
func (s *Module) DiskLiveUpload(id string, url string, compression string) error {
	c, err := storagetransfer.ParseCompression(compression)
	if err != nil {
		return err
	}
	disk, err := s.DiskLookup(id)
	if err != nil {
		return errors.Wrapf(err, "failed to lookup disk '%s'", id)
	}
	log.Info().Str("id", id).Str("path", disk.Path).Str("compression", compression).Msg("live upload of disk")
	return storagetransfer.UploadLive(disk.Path, url, c)
}

// DiskDeltaUpload uploads what changed in vdisk `id` since its live snapshot,
// then drops the snapshot. The VM must be paused.
func (s *Module) DiskDeltaUpload(id string, url string, compression string) error {
	c, err := storagetransfer.ParseCompression(compression)
	if err != nil {
		return err
	}
	disk, err := s.DiskLookup(id)
	if err != nil {
		return errors.Wrapf(err, "failed to lookup disk '%s'", id)
	}
	log.Info().Str("id", id).Str("path", disk.Path).Str("compression", compression).Msg("delta upload of disk")
	return storagetransfer.UploadDelta(disk.Path, url, c)
}

// DiskLiveDrop removes the live snapshot of vdisk `id`, if there is one.
func (s *Module) DiskLiveDrop(id string) error {
	disk, err := s.DiskLookup(id)
	if err != nil {
		return errors.Wrapf(err, "failed to lookup disk '%s'", id)
	}
	return storagetransfer.DropSnapshot(disk.Path)
}
