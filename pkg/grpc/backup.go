package grpc

import (
	"context"
	"errors"

	"github.com/miru-project/miru-core/pkg/backup"
	"github.com/miru-project/miru-core/proto/generate/proto"
	"google.golang.org/grpc/codes"
)

func (s *MiruCoreServer) CreateBackup(ctx context.Context, req *proto.CreateBackupRequest) (*proto.CreateBackupResponse, error) {
	path, info, err := backup.Create(ctx, req.SettingKeys, req.IncludeLogins)
	if err != nil {
		return nil, backupError("CreateBackup", err)
	}
	return &proto.CreateBackupResponse{Path: path, Info: toProtoBackupInfo(info)}, nil
}

func (s *MiruCoreServer) InspectBackup(ctx context.Context, req *proto.InspectBackupRequest) (*proto.InspectBackupResponse, error) {
	info, err := backup.Inspect(ctx, req.Path)
	if err != nil {
		return nil, backupError("InspectBackup", err)
	}
	return &proto.InspectBackupResponse{Info: toProtoBackupInfo(info)}, nil
}

func (s *MiruCoreServer) RestoreBackup(ctx context.Context, req *proto.RestoreBackupRequest) (*proto.RestoreBackupResponse, error) {
	err := backup.Restore(ctx, req.Path, backup.Options{
		Replace:  req.Replace,
		Library:  req.Library,
		History:  req.History,
		Sources:  req.Sources,
		Settings: req.Settings,
		Keys:     req.SettingKeys,
	})
	if err != nil {
		return nil, backupError("RestoreBackup", err)
	}
	invalidateHelloCache()
	return &proto.RestoreBackupResponse{}, nil
}

// The client picks its message by these codes.
func backupError(op string, err error) error {
	code := codes.Internal
	switch {
	case errors.Is(err, backup.ErrNewer):
		code = codes.FailedPrecondition
	case errors.Is(err, backup.ErrNotBackup):
		code = codes.InvalidArgument
	case errors.Is(err, backup.ErrNoUndo):
		code = codes.NotFound
	}
	return newAppError(err, code, op)
}

func toProtoBackupInfo(i *backup.Info) *proto.BackupInfo {
	return &proto.BackupInfo{
		CreatedAt: i.CreatedAt.Unix(),
		Favorites: int32(i.Favorites),
		Groups:    int32(i.Groups),
		History:   int32(i.History),
		Trackers:  int32(i.Trackers),
		Repos:     int32(i.Repos),
		Settings:  int32(i.Settings),
		HasLogins: i.HasLogins,
		Packages:  i.Packages,
	}
}
