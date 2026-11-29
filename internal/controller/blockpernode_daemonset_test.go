package controller

import (
	"reflect"
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/medik8s/storage-based-remediation/v5/api/v1alpha1"
	"github.com/medik8s/storage-based-remediation/v5/internal/agent"
	"github.com/medik8s/storage-based-remediation/v5/internal/blockpernode"
)

func TestSharedDaemonSetKeepsStorageAttachments(t *testing.T) {
	filesystem, block := api.SharedStorageVolumeModeFilesystem, api.SharedStorageVolumeModeBlock
	for name, mode := range map[string]*api.SharedStorageVolumeModeType{"default filesystem": nil, "filesystem": &filesystem, "block": &block} {
		t.Run(name, func(t *testing.T) {
			config := watcherConfig()
			config.Spec.SharedStorageVolumeMode = mode
			config.Spec.WatchdogPath = "/custom/dev/watchdog4"
			config.Spec.IOTimeout = &metav1.Duration{Duration: 45 * time.Second}
			daemon := (&StorageBasedRemediationConfigReconciler{}).buildDaemonSet(config, "example.test/sbr:shared")
			container := daemon.Spec.Template.Spec.Containers[0]
			volumes := map[string]corev1.Volume{}
			for _, volume := range daemon.Spec.Template.Spec.Volumes {
				volumes[volume.Name] = volume
			}
			shared := volumes["shared-storage"]
			if shared.PersistentVolumeClaim == nil || shared.PersistentVolumeClaim.ClaimName != "config-shared-storage" {
				t.Errorf("shared storage volume = %+v", shared)
			}
			for _, name := range []string{"host-state", "host-systemd", "host-usr-local", "host-etc-kubernetes", blockpernode.ProbeVolume} {
				if _, exists := volumes[name]; exists {
					t.Errorf("shared agent received per-node volume %q", name)
				}
			}
			if !slices.Contains(container.Args, "--io-timeout=2s") || slices.Contains(container.Args, "--block-per-node=true") {
				t.Errorf("shared agent arguments = %v", container.Args)
			}
			if !daemon.Spec.Template.Spec.HostPID || container.ReadinessProbe == nil {
				t.Error("shared agent lost watchdog process settings")
			}
			if mode != nil && *mode == block {
				if !reflect.DeepEqual(container.VolumeDevices, []corev1.VolumeDevice{{Name: "shared-storage", DevicePath: agent.SharedStorageBlockDevicePath}}) ||
					!slices.Contains(container.VolumeMounts, corev1.VolumeMount{Name: "host-dev", MountPath: BlockModeHostDevMountPath}) {
					t.Errorf("shared Block attachments = %+v, mounts = %+v", container.VolumeDevices, container.VolumeMounts)
				}
				host := volumes["host-dev"].HostPath
				if host == nil || host.Path != "/custom/dev" {
					t.Errorf("shared Block watchdog directory = %+v", host)
				}
				for _, mount := range container.VolumeMounts {
					if mount.Name == "shared-storage" || mount.MountPath == "/dev" {
						t.Errorf("shared Block received incompatible mount %+v", mount)
					}
				}
			} else if len(container.VolumeDevices) != 0 ||
				!slices.Contains(container.VolumeMounts, corev1.VolumeMount{Name: "dev", MountPath: "/dev"}) ||
				!slices.Contains(container.VolumeMounts, corev1.VolumeMount{Name: "shared-storage", MountPath: agent.SharedStorageSBRDeviceDirectory}) {
				t.Errorf("shared Filesystem attachments = %+v, mounts = %+v", container.VolumeDevices, container.VolumeMounts)
			}
		})
	}
}
