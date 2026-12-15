package controller

import (
	"bytes"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	"github.com/medik8s/common/pkg/boundary"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	medik8sv1alpha1 "github.com/medik8s/storage-based-remediation/v5/api/v1alpha1"
	"github.com/medik8s/storage-based-remediation/v5/internal/mocks"
	"github.com/medik8s/storage-based-remediation/v5/internal/sbdprotocol"
)

type boundaryFenceDevice struct {
	*mocks.MockBlockDevice
	writes atomic.Int64
}

func (d *boundaryFenceDevice) WriteAt(p []byte, offset int64) (int, error) {
	d.writes.Add(1)
	return d.MockBlockDevice.WriteAt(p, offset)
}

func registerBoundaryRemediationController(mgr ctrl.Manager, trust *boundary.Trust, configNamespace, suffix string) *SBRRemediationReconciler {
	GinkgoHelper()
	gate, err := boundary.NewGate(trust, boundary.WithClient(mgr.GetClient()),
		boundary.WithRecorder(mgr.GetEventRecorderFor("boundary-remediation")),
		boundary.WithKind("StorageBasedRemediation"), boundary.WithOwnedFinalizers(SBRRemediationFinalizer))
	Expect(err).NotTo(HaveOccurred())
	r := &SBRRemediationReconciler{
		Client: mgr.GetClient(), Scheme: mgr.GetScheme(), Gate: gate,
		Recorder: mgr.GetEventRecorderFor("boundary-remediation"),
	}
	device := mocks.NewMockBlockDevice(filepath.Join(GinkgoT().TempDir(), "heartbeat"), 1024*1024)
	r.SetSBRDevices(device, &boundaryFenceDevice{MockBlockDevice: mocks.NewMockBlockDevice("/boundary-fence", 1024*1024)})
	nm, err := sbdprotocol.NewNodeManager(device, sbdprotocol.NodeManagerConfig{
		ClusterName: "boundary", SyncInterval: time.Second, StaleNodeTimeout: time.Minute,
		Logger: logr.Discard(), FileLockingEnabled: true,
	})
	Expect(err).NotTo(HaveOccurred())
	r.SetNodeManager(nm)
	ownName := "boundary-self-" + suffix
	ownID, err := nm.GetNodeIDForNode(ownName)
	Expect(err).NotTo(HaveOccurred())
	r.SetOwnNodeInfo(ownID, ownName)
	r.SetSBRConfigRef("boundary-config", configNamespace)
	Expect(r.SetupWithManager(mgr, suffix)).To(Succeed())
	return r
}

func createBoundaryRemediation(namespace, name string) (*medik8sv1alpha1.StorageBasedRemediation, *corev1.Node) {
	GinkgoHelper()
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}
	Expect(k8sClient.Create(ctx, node)).To(Succeed())
	DeferCleanup(func() { Expect(k8sClient.Delete(ctx, node)).To(Succeed()) })
	request := &medik8sv1alpha1.StorageBasedRemediation{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}}
	Expect(k8sClient.Create(ctx, request)).To(Succeed())
	return request, node
}

func assertForeignRemediationInactive(g Gomega, r *SBRRemediationReconciler,
	request *medik8sv1alpha1.StorageBasedRemediation, node *corev1.Node) {
	current := &medik8sv1alpha1.StorageBasedRemediation{}
	g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(request), current)).To(Succeed())
	g.Expect(current.Finalizers).To(BeEmpty())
	g.Expect(current.Status.Conditions).To(BeEmpty())
	currentNode := &corev1.Node{}
	g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), currentNode)).To(Succeed())
	g.Expect(currentNode.Spec.Unschedulable).To(BeFalse())
	g.Expect(currentNode.Spec.Taints).To(Equal(node.Spec.Taints))
	fence := r.fenceDevice.(*boundaryFenceDevice)
	g.Expect(fence.writes.Load()).To(BeZero())
	data := fence.GetData()
	g.Expect(bytes.Equal(data, make([]byte, len(data)))).To(BeTrue(), "foreign requests must not write a fence message")
}

func checkBoundaryFinalizerRelease(namespace, suffix string, r *SBRRemediationReconciler,
	configFixture *medik8sv1alpha1.StorageBasedRemediationConfig) {
	GinkgoHelper()
	for _, retainUnrelated := range []bool{true, false} {
		for _, configKind := range []bool{true, false} {
			name := "boundary-delete-" + suffix
			owned := StorageBasedRemediationConfigFinalizerName
			config := configFixture.DeepCopy()
			config.Name = name
			config.Namespace = namespace
			var obj client.Object = config
			if !configKind {
				// The Gate must precede the own-node shortcut as well as deletion handling.
				obj = &medik8sv1alpha1.StorageBasedRemediation{ObjectMeta: metav1.ObjectMeta{Name: r.ownNodeName, Namespace: namespace}}
				owned = SBRRemediationFinalizer
			}
			obj.SetFinalizers([]string{owned})
			if retainUnrelated {
				obj.SetFinalizers(append(obj.GetFinalizers(), "example.com/unrelated"))
			}
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			Expect(k8sClient.Delete(ctx, obj)).To(Succeed())
			key := client.ObjectKeyFromObject(obj)
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, key, obj)
				if !retainUnrelated {
					g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
					return
				}
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(obj.GetFinalizers()).To(ConsistOf("example.com/unrelated"))
			}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
			if retainUnrelated {
				obj.SetFinalizers(nil)
				Expect(k8sClient.Update(ctx, obj)).To(Succeed())
			}
		}
	}
}

func proveTrustedRemediationEffects(r *SBRRemediationReconciler, operatorNS, platformNS, suffix string) {
	GinkgoHelper()
	config := &medik8sv1alpha1.StorageBasedRemediationConfig{}
	Eventually(func() error {
		if err := k8sClient.Get(ctx, client.ObjectKey{Name: "boundary-config", Namespace: operatorNS}, config); err != nil {
			return err
		}
		config.Status.StorageValidation = &medik8sv1alpha1.StorageValidationStatus{ConcurrentWriteable: new(true)}
		return k8sClient.Status().Update(ctx, config)
	}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
	for index, namespace := range []string{operatorNS, platformNS} {
		name := fmt.Sprintf("boundary-trusted-%d-%s", index, suffix)
		_, err := r.nodeManager.GetNodeIDForNode(name)
		Expect(err).NotTo(HaveOccurred())
		previousWrites := r.fenceDevice.(*boundaryFenceDevice).writes.Load()
		request, node := createBoundaryRemediation(namespace, name)
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), node)).To(Succeed())
			g.Expect(node.Spec.Unschedulable).To(BeTrue())
			g.Expect(r.fenceDevice.(*boundaryFenceDevice).writes.Load()).To(BeNumerically(">", previousWrites))
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(request), request)).To(Succeed())
			g.Expect(request.IsFencingInProgress() || request.IsFencingSucceeded()).To(BeTrue())
		}, 15*time.Second, 100*time.Millisecond).Should(Succeed())
		Expect(k8sClient.Delete(ctx, request)).To(Succeed())
		Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(request),
				&medik8sv1alpha1.StorageBasedRemediation{}))
		}, 10*time.Second, 100*time.Millisecond).Should(BeTrue())
	}
}
