package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/uuid"

	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/medik8s/storage-based-remediation/v5/api/v1alpha1"
	"github.com/medik8s/storage-based-remediation/v5/internal/agent"
	"github.com/medik8s/storage-based-remediation/v5/internal/blockpernode"
	"github.com/medik8s/storage-based-remediation/v5/internal/bootunit"
	"github.com/medik8s/storage-based-remediation/v5/internal/controller"
	"github.com/medik8s/storage-based-remediation/v5/internal/mocks"
	"github.com/medik8s/storage-based-remediation/v5/internal/noderestrictions"
	"github.com/medik8s/storage-based-remediation/v5/internal/sbdprotocol"
	"github.com/medik8s/storage-based-remediation/v5/internal/watchdog"
)

// Bounds for one Node restriction write. The Writer reads the Node, checks
// eligibility, and writes conditionally; a conflict costs another read, so the
// attempts stay few and each API call keeps its own deadline.
const (
	nodeWriteAttempts    = 3
	nodeWriteRetryDelay  = time.Second
	nodeWriteCallTimeout = 2 * time.Second
)

// startBlockPerNodePeerManager starts the API-side peer controller before the
// local probe is opened. Its lifetime is tied to ctx, not to probe I/O. This
// is the AGT-03 separation point; the full peer claim/cleanup policy remains
// SAF-02/06/07/08/09 work.
func startBlockPerNodePeerManager(
	ctx context.Context,
	restConfig *rest.Config,
	nodeID uint16,
	nodeName, configName, namespace string,
	log logr.Logger,
) error {
	if restConfig == nil {
		var err error
		restConfig, err = ctrl.GetConfig()
		if err != nil {
			return fmt.Errorf("get Kubernetes config: %w", err)
		}
	}
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		return fmt.Errorf("add SBR types to scheme: %w", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		return fmt.Errorf("add core types to scheme: %w", err)
	}
	if err := appsv1.AddToScheme(scheme); err != nil {
		return fmt.Errorf("add apps types to scheme: %w", err)
	}
	if err := storagev1.AddToScheme(scheme); err != nil {
		return fmt.Errorf("add storage types to scheme: %w", err)
	}
	if err := coordinationv1.AddToScheme(scheme); err != nil {
		return fmt.Errorf("add coordination types to scheme: %w", err)
	}
	ctrl.SetLogger(log)
	mgr, err := ctrl.NewManager(restConfig, ctrl.Options{Scheme: scheme})
	if err != nil {
		return fmt.Errorf("create peer manager: %w", err)
	}
	recorder := mgr.GetEventRecorderFor("sbr-agent-blockpernode-peer")
	reconciler := &controller.SBRRemediationReconciler{
		Client:   mgr.GetClient(),
		Scheme:   mgr.GetScheme(),
		Recorder: recorder,
	}

	// The shared SBD devices do not exist in BlockPerNode. The reconciler
	// guards fencing on nil devices; probe publication is handled separately.
	reconciler.SetSBRDevices(nil, nil)
	reconciler.SetOwnNodeInfo(nodeID, nodeName)
	reconciler.SetSBRConfigRef(configName, namespace)

	// BlockPerNode reads live objects before every write, so it gets the uncached
	// API reader. Node restrictions change only through the Writer, which needs the
	// typed client-go Node client.
	clientset, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return fmt.Errorf("create Kubernetes clientset: %w", err)
	}
	reconciler.SetBlockPerNode(mgr.GetAPIReader(), noderestrictions.Writer{
		Nodes: clientset.CoreV1().Nodes(),
		Retry: noderestrictions.Retry{
			Attempts:    nodeWriteAttempts,
			Delay:       nodeWriteRetryDelay,
			CallTimeout: nodeWriteCallTimeout,
		},
	})

	if err := reconciler.SetupWithManager(mgr, namespace); err != nil {
		return fmt.Errorf("setup peer controller: %w", err)
	}
	go func() {
		if err := mgr.Start(ctx); err != nil && ctx.Err() == nil {
			log.Error(err, "BlockPerNode peer manager stopped")
		}
	}()
	return nil
}

// runBlockPerNodeMode starts the peer manager first, then the private probe.
// A probe open or I/O failure is reported but never cancels the peer manager;
// the probe is retried while the process remains alive.
func runBlockPerNodeMode(
	ctx context.Context,
	restConfig *rest.Config,
	devicePath, watchdogPath, nodeName, configName, namespace string,
	nodeID uint16,
	interval, timeout time.Duration,
	maxFailures int,
	detectOnly bool,
	journal *bootunit.Journal,
	log logr.Logger,
) error {
	if configName == "" {
		configName = strings.TrimSpace(os.Getenv("SBR_CONFIG_NAME"))
	}
	if err := startBlockPerNodePeerManager(ctx, restConfig, nodeID, nodeName, configName, namespace, log); err != nil {
		return err
	}
	if journal == nil {
		log.Info("BlockPerNode journal is unavailable; reboot history is Unknown until a later AGT-06/09 slice wires it")
	}
	var wd mocks.WatchdogInterface
	if detectOnly {
		wd = mocks.NewMockWatchdog(watchdogPath)
	} else {
		real, err := watchdog.NewWithSoftdogFallback(watchdogPath, log)
		if err != nil {
			return fmt.Errorf("open BlockPerNode watchdog: %w", err)
		}
		wd = real
	}
	defer func() {
		if err := wd.Close(); err != nil {
			log.Error(err, "Close BlockPerNode watchdog")
		}
	}()
	wdTimeout, err := wd.Timeout()
	if err != nil {
		return fmt.Errorf("read BlockPerNode watchdog timeout: %w", err)
	}
	petInterval, err := blockPerNodePetInterval(wdTimeout)
	if err != nil {
		return fmt.Errorf("BlockPerNode watchdog: %w", err)
	}
	wdCtx, wdCancel := context.WithCancel(ctx)
	wdDone := make(chan struct{})
	go func() {
		defer close(wdDone)
		ticker := time.NewTicker(petInterval)
		defer ticker.Stop()
		for {
			select {
			case <-wdCtx.Done():
				return
			case <-ticker.C:
				if err := wd.Pet(); err != nil {
					log.Error(err, "Pet BlockPerNode watchdog")
				}
			}
		}
	}()
	defer func() {
		wdCancel()
		<-wdDone
	}()

	producer := sbdprotocol.Producer{
		BootID:      readBootID(),
		Incarnation: uuid.New(),
	}

	retry := time.NewTicker(interval)
	defer retry.Stop()
	for {
		device, reason, err := blockpernode.OpenProbe(devicePath, true)
		if err != nil {
			log.Error(err, "BlockPerNode probe is unavailable; peer manager continues",
				"devicePath", devicePath, "reason", reason)
			select {
			case <-ctx.Done():
				return nil
			case <-retry.C:
				continue
			}
		}
		probe, err := blockpernode.NewProbe(device, interval, timeout, maxFailures, producer)
		if err != nil {
			_ = device.Close()
			return fmt.Errorf("create BlockPerNode probe: %w", err)
		}
		log.Info("Starting BlockPerNode private probe", "devicePath", devicePath,
			"interval", interval, "timeout", timeout, "maxFailures", maxFailures)
		probeDone := make(chan struct{})
		go func() {
			defer close(probeDone)
			probe.Run(ctx)
		}()
		go func() {
			sentinel := time.NewTicker(interval)
			defer sentinel.Stop()
			for {
				if status := probe.Status(); status.Healthy {
					if err := createPreflightSentinel(); err == nil {
						return
					} else {
						log.Error(err, "Create BlockPerNode readiness sentinel; retrying")
					}
				}
				select {
				case <-ctx.Done():
					return
				case <-sentinel.C:
				}
			}
		}()
		<-ctx.Done()
		<-probeDone
		// Do not close the device here. A kernel read/write may still be
		// blocked after Run returns; closing underneath it is unsafe. The
		// process exits after this function, which closes the descriptor.
		status := probe.Status()
		log.Info("BlockPerNode probe stopped", "healthy", status.Healthy,
			"failures", status.Failures, "reason", status.Reason)
		return nil
	}
}

// blockPerNodePetInterval derives the watchdog feed interval from the
// discovered timeout and enforces the shared startup safety margin: the
// timeout must be at least three minimum pet intervals.
func blockPerNodePetInterval(timeout time.Duration) (time.Duration, error) {
	if timeout < agent.MinWatchdogTimeout {
		return 0, fmt.Errorf("watchdog timeout %s is below the minimum %s", timeout, agent.MinWatchdogTimeout)
	}
	petInterval := timeout / agent.PetIntervalMultiple
	if petInterval < agent.MinPetInterval {
		petInterval = agent.MinPetInterval
	}
	return petInterval, nil
}

func readBootID() uuid.UUID {
	raw, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err == nil {
		if id, err := uuid.Parse(strings.TrimSpace(string(raw))); err == nil {
			return id
		}
	}
	return uuid.New()
}
