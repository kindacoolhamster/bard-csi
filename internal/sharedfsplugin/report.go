package sharedfsplugin

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/kindacoolhamster/bard-csi/pkg/bardplugin"
)

func (b *Backend) GetCapacity(_ context.Context, req *bardplugin.GetCapacityRequest) (*bardplugin.GetCapacityResponse, error) {
	if req.Instance != "" && req.Instance != b.instance {
		return nil, bardplugin.Errorf(bardplugin.CodeInvalidArg, "sharedfs: unknown instance %q", req.Instance)
	}
	if err := b.validate(); err != nil {
		return nil, err
	}
	available, err := availableBytes(b.dataRoot())
	if err != nil {
		return nil, fmt.Errorf("sharedfs: report capacity: %w", err)
	}
	return &bardplugin.GetCapacityResponse{AvailableBytes: available}, nil
}

func (b *Backend) GetVolumeHealth(_ context.Context, req *bardplugin.GetVolumeHealthRequest) (*bardplugin.GetVolumeHealthResponse, error) {
	if err := b.validate(); err != nil {
		return nil, err
	}
	if err := b.validateRef(req.Volume); err != nil {
		return nil, err
	}
	if _, err := b.readRecord(b.recordPath(req.Volume.Name), req.Volume.Name); err != nil {
		if os.IsNotExist(err) {
			return &bardplugin.GetVolumeHealthResponse{Abnormal: true, Message: "sharedfs volume metadata is missing"}, nil
		}
		return nil, err
	}
	path := filepath.Join(b.dataRoot(), req.Volume.Name)
	if err := b.validateVolumeDirectory(path); err != nil {
		if os.IsNotExist(err) {
			return &bardplugin.GetVolumeHealthResponse{Abnormal: true, Message: "sharedfs volume data is missing"}, nil
		}
		return &bardplugin.GetVolumeHealthResponse{Abnormal: true, Message: err.Error()}, nil
	}
	return &bardplugin.GetVolumeHealthResponse{Message: "sharedfs volume is accessible"}, nil
}

func (b *Backend) ListVolumes(context.Context, *bardplugin.ListVolumesRequest) (*bardplugin.ListVolumesResponse, error) {
	if err := b.validate(); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(b.metadataRoot())
	if err != nil {
		return nil, err
	}
	out := &bardplugin.ListVolumesResponse{}
	for _, entry := range entries {
		name := strings.TrimSuffix(entry.Name(), ".json")
		if name == entry.Name() || !volumeName.MatchString(name) {
			continue
		}
		r, err := b.readRecord(filepath.Join(b.metadataRoot(), entry.Name()), name)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, err
		}
		out.Entries = append(out.Entries, bardplugin.VolumeListEntry{
			Volume:        bardplugin.VolumeRef{Instance: b.instance, Name: name},
			CapacityBytes: r.CapacityBytes,
		})
	}
	return out, nil
}
