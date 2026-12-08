package controller

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/medik8s/storage-based-remediation/v5/internal/blockpernode"
)

// ConfigureOperatorCache restricts cached Pods to the configuration UID label.
// Discovery and cleanup must use the direct API reader to include unlabeled Pods.
func ConfigureOperatorCache(options *ctrl.Options) {
	requirement, _ := labels.NewRequirement(blockpernode.ConfigurationUIDLabel, selection.Exists, nil)
	if options.Cache.ByObject == nil {
		options.Cache.ByObject = make(map[client.Object]cache.ByObject)
	}
	options.Cache.ByObject[&corev1.Pod{}] = cache.ByObject{Label: labels.NewSelector().Add(*requirement)}
}
