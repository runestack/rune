package server

import (
	"context"
	"strings"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// diskUse says what a method needs the disk for.
type diskUse int

const (
	diskAdds   diskUse = iota // adds something, refused first
	diskWrites                // removes something or has to work until the end, such as a login
	diskReads                 // never refused
)

// methodDiskUse covers every unary method; one that is missing counts as
// diskAdds. TestMethodDiskUse_Complete fails for a new method until it is
// listed here.
var methodDiskUse = map[string]diskUse{
	"AdminService/AdminBootstrap":          diskWrites,
	"AdminService/PolicyCreate":            diskAdds,
	"AdminService/PolicyUpdate":            diskAdds,
	"AdminService/PolicyDelete":            diskWrites,
	"AdminService/PolicyGet":               diskReads,
	"AdminService/PolicyList":              diskReads,
	"AdminService/PolicyAttachToSubject":   diskAdds,
	"AdminService/PolicyDetachFromSubject": diskWrites,
	"AdminService/UserCreate":              diskAdds,
	"AdminService/UserList":                diskReads,
	"AdminService/TokenList":               diskReads,
	"AdminService/ListRegistries":          diskReads,
	"AdminService/GetRegistry":             diskReads,
	"AdminService/AddRegistry":             diskAdds,
	"AdminService/UpdateRegistry":          diskAdds,
	"AdminService/RemoveRegistry":          diskWrites,
	"AdminService/BootstrapAuth":           diskAdds,
	"AdminService/TestRegistry":            diskReads,
	"AdminService/RegistriesStatus":        diskReads,
	"AdminService/NetworkStatus":           diskReads,
	"AdminService/UpgradeServer":           diskAdds, // downloads a release

	"AuditService/ListAuditEvents": diskReads,

	"AuthService/WhoAmI":           diskReads,
	"AuthService/CreateToken":      diskWrites,
	"AuthService/RevokeToken":      diskWrites,
	"AuthService/Refresh":          diskReads, // writes, but less than others may; see session.Manager
	"AuthService/Enroll":           diskWrites,
	"AuthService/RedeemEnrollment": diskWrites,

	"ConfigmapService/CreateConfigmap":       diskAdds,
	"ConfigmapService/GetConfigmap":          diskReads,
	"ConfigmapService/UpdateConfigmap":       diskAdds,
	"ConfigmapService/PatchConfigmap":        diskAdds,
	"ConfigmapService/DeleteConfigmap":       diskWrites,
	"ConfigmapService/ListConfigmaps":        diskReads,
	"ConfigmapService/ListConfigmapVersions": diskReads,
	"ConfigmapService/RollbackConfigmap":     diskAdds,

	"DescribeService/Describe":          diskReads,
	"EventService/ListEvents":           diskReads,
	"EventService/ListInstanceFailures": diskReads,

	"HealthService/GetHealth":        diskReads,
	"HealthService/GetServerVersion": diskReads,

	"InstanceService/GetInstance":     diskReads,
	"InstanceService/ListInstances":   diskReads,
	"InstanceService/StartInstance":   diskWrites,
	"InstanceService/StopInstance":    diskWrites,
	"InstanceService/RestartInstance": diskWrites,

	"NamespaceService/CreateNamespace": diskAdds,
	"NamespaceService/GetNamespace":    diskReads,
	"NamespaceService/ListNamespaces":  diskReads,
	"NamespaceService/DeleteNamespace": diskWrites,

	"ObserveService/GetCapabilities": diskReads,
	"ObserveService/PushLogs":        diskAdds,
	"ObserveService/ListSavedViews":  diskReads,
	"ObserveService/SaveView":        diskAdds,
	"ObserveService/DeleteSavedView": diskWrites,
	"ObserveService/ListAlertRules":  diskReads,
	"ObserveService/SaveAlertRule":   diskAdds,
	"ObserveService/DeleteAlertRule": diskWrites,
	"ObserveService/ListChannels":    diskReads,
	"ObserveService/SaveChannel":     diskAdds,
	"ObserveService/DeleteChannel":   diskWrites,
	"ObserveService/GetObserveStats": diskReads,

	"ReleaseService/Cast":                diskAdds,
	"ReleaseService/CancelRelease":       diskReads, // a cast that waits for space can be stopped
	"ReleaseService/Plan":                diskReads,
	"ReleaseService/ListReleases":        diskReads,
	"ReleaseService/GetRelease":          diskReads,
	"ReleaseService/History":             diskReads,
	"ReleaseService/DeleteRelease":       diskWrites,
	"ReleaseService/Rollback":            diskAdds,
	"ReleaseService/RevealReleaseValues": diskReads,

	"SecretService/CreateSecret":        diskAdds,
	"SecretService/GetSecret":           diskReads,
	"SecretService/UpdateSecret":        diskAdds,
	"SecretService/PatchSecret":         diskAdds,
	"SecretService/DeleteSecret":        diskWrites,
	"SecretService/ListSecrets":         diskReads,
	"SecretService/RevealSecret":        diskReads,
	"SecretService/ListSecretVersions":  diskReads,
	"SecretService/RevealSecretVersion": diskReads,
	"SecretService/RollbackSecret":      diskAdds,

	"ServiceService/CreateService":          diskAdds,
	"ServiceService/GetService":             diskReads,
	"ServiceService/ListServices":           diskReads,
	"ServiceService/UpdateService":          diskAdds,
	"ServiceService/DeleteService":          diskWrites,
	"ServiceService/GetDeletionStatus":      diskReads,
	"ServiceService/ListDeletionOperations": diskReads,
	"ServiceService/ScaleService":           diskAdds, // up; see diskUseOf
	"ServiceService/RestartService":         diskWrites,
	"ServiceService/ListInstances":          diskReads,

	"StorageClassService/CreateStorageClass": diskAdds,
	"StorageClassService/GetStorageClass":    diskReads,
	"StorageClassService/UpdateStorageClass": diskAdds,
	"StorageClassService/DeleteStorageClass": diskWrites,
	"StorageClassService/ListStorageClasses": diskReads,

	"VolumeService/CreateVolume":         diskAdds,
	"VolumeService/GetVolume":            diskReads,
	"VolumeService/UpdateVolume":         diskAdds,
	"VolumeService/DeleteVolume":         diskWrites,
	"VolumeService/ListVolumes":          diskReads,
	"VolumeService/RetryProvisionVolume": diskAdds,
	"VolumeService/DetachVolume":         diskWrites,

	"SnapshotService/CreateSnapshot": diskAdds,
	"SnapshotService/GetSnapshot":    diskReads,
	"SnapshotService/DeleteSnapshot": diskWrites,
	"SnapshotService/ListSnapshots":  diskReads,
	"SnapshotService/RestoreVolume":  diskAdds,
}

// diskUnaryInterceptor refuses requests while the store's disk is nearly full.
// Checking here refuses a request as a whole. The store alone would refuse it
// somewhere in the middle, after part of it has been done.
func (s *APIServer) diskUnaryInterceptor() grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req interface{}, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (interface{}, error) {
		guard := store.DiskGuardOf(s.store)
		var err error
		switch s.diskUseOf(ctx, info.FullMethod, req) {
		case diskAdds:
			err = guard.CheckAdd()
		case diskWrites:
			err = guard.CheckWrite()
		case diskReads:
		}
		if err != nil {
			return nil, status.Error(codes.ResourceExhausted, err.Error())
		}
		return handler(ctx, req)
	}
}

func (s *APIServer) diskUseOf(ctx context.Context, fullMethod string, req interface{}) diskUse {
	use := methodDiskUse[diskMethodKey(fullMethod)]
	if scale, ok := req.(*generated.ScaleServiceRequest); ok {
		ns := scale.Namespace
		if ns == "" {
			ns = types.DefaultNamespace
		}
		var svc types.Service
		if err := s.store.Get(ctx, types.ResourceTypeService, ns, scale.Name, &svc); err == nil && int(scale.Scale) <= svc.Scale {
			return diskWrites
		}
	}
	return use
}

// diskMethodKey turns /rune.api.FooService/Bar into FooService/Bar.
func diskMethodKey(fullMethod string) string {
	return fullMethod[strings.LastIndexByte(fullMethod, '.')+1:]
}
